// Package taskhunter связывает паркер-инфраструктуру с бизнес-логикой task-hunter.
package taskhunter

import (
	"context"
	"fmt"
	"os"
	"time"

	"github.com/overmindv/parker"
	"github.com/prometheus/client_golang/prometheus"
	"github.com/prometheus/client_golang/prometheus/promhttp"

	"github.com/overmindv/task-hunter/config"
	"github.com/overmindv/task-hunter/internal/collection"
)

// Build регистрирует зависимости task-hunter на каркас parker.
// PostgreSQL, HTTP/health/metrics/logging предоставляет parker; здесь остаётся
// только очередь сбора: HTTP admin API, worker и cron-планировщик.
func Build(app *parker.App) error {
	cfg, err := config.Load()
	if err != nil {
		return fmt.Errorf("load task-hunter config: %w", err)
	}
	if cfg.Telegram.Enabled && (!collection.TelegramAvailable || cfg.ValidateTelegram() != nil) {
		app.Logger().Warn("Telegram не настроен для этой сборки; сбор с сайтов доступен")
		cfg.Telegram.Enabled = false
	}
	if validateErr := cfg.ValidateRuntime(); validateErr != nil {
		return fmt.Errorf("validate task-hunter runtime config: %w", validateErr)
	}

	pool, err := app.Postgres()
	if err != nil {
		return fmt.Errorf("task-hunter postgres: %w", err)
	}

	store := collection.NewStore(pool)

	var telegramReader collection.TelegramReader
	var channels []string
	if cfg.Telegram.Enabled {
		telegramReader = collection.NewMTProtoReader(cfg.Telegram.APIID, cfg.Telegram.APIHash, cfg.Telegram.SessionPath)
		channels = cfg.Telegram.Channels
	}
	websiteReader := collection.NewDirectWebsiteReader(30 * time.Second).WithCodeforcesReaderURL(cfg.Website.CodeforcesReaderURL)

	sink := collection.NewTasksClient(cfg.Tasks.URL, cfg.Tasks.Token, cfg.Tasks.Timeout, cfg.Tasks.MaxRetries)
	hostname, err := os.Hostname()
	if err != nil {
		return fmt.Errorf("read worker hostname: %w", err)
	}

	registry := prometheus.NewRegistry()
	quality, err := collection.NewParserQuality(registry.Register, app.Logger())
	if err != nil {
		return fmt.Errorf("register parser quality metrics: %w", err)
	}
	app.HTTP().Handle("GET /metrics/parser", promhttp.HandlerFor(registry, promhttp.HandlerOpts{}))
	worker := collection.NewWorker(store, telegramReader, websiteReader, sink, hostname, cfg.Worker.PollInterval, cfg.Worker.Lease).
		WithParserQuality(quality)
	scheduler := collection.NewScheduler(store, channels, cfg.Worker.DefaultLimit, cfg.Worker.Bootstrap, cfg.Schedule.CollectCron)
	collection.Register(app.HTTP(), store, app.Logger(), cfg.Security.GatewayToken, channels, cfg.Worker.DefaultLimit)

	app.AddRunnable("collection-worker", func(ctx context.Context) error {
		worker.Run(ctx)
		websiteReader.Close()

		return nil
	})
	app.AddRunnable("collection-scheduler", schedulerRunnable(scheduler))

	return nil
}

// schedulerRunnable запускает cron и ожидает отмены контекста перед выключением.
func schedulerRunnable(scheduler *collection.Scheduler) func(context.Context) error {
	return func(ctx context.Context) error {
		if err := scheduler.Start(ctx); err != nil {
			return err
		}
		<-ctx.Done()

		stopCtx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()

		return scheduler.Stop(stopCtx)
	}
}

package collection

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/google/uuid"
	"github.com/overmindv/task-hunter/internal/parser/classifier"
	"github.com/overmindv/task-hunter/internal/parser/domain"
	"github.com/overmindv/task-hunter/internal/parser/pipeline"
)

// Worker последовательно исполняет задания персистентной очереди.
type Worker struct {
	store        *Store
	telegram     TelegramReader
	websites     WebsiteReader
	quality      *ParserQuality
	sink         CandidateSink
	pipeline     *pipeline.Pipeline
	owner        string
	pollInterval time.Duration
	lease        time.Duration
	wg           sync.WaitGroup
}

// NewWorker создаёт worker с полноценным конвейером нормализации.
func NewWorker(store *Store, telegram TelegramReader, websites WebsiteReader, sink CandidateSink, owner string, pollInterval, lease time.Duration) *Worker {
	processor := pipeline.NewPipeline()
	processor.AddProcessor("extractor", pipeline.NewExtractor())
	processor.AddProcessor("parser", pipeline.NewParser())
	processor.AddProcessor("classifier", classifier.NewRuleBasedClassifier())
	processor.AddProcessor("normalizer", pipeline.NewNormalizer())
	processor.AddProcessor("validator", pipeline.NewValidator())

	return &Worker{
		store:        store,
		telegram:     telegram,
		websites:     websites,
		sink:         sink,
		pipeline:     processor,
		owner:        owner,
		pollInterval: pollInterval,
		lease:        lease,
	}
}

// WithParserQuality подключает метрики парсинга перед запуском worker.
func (w *Worker) WithParserQuality(quality *ParserQuality) *Worker {
	w.quality = quality

	return w
}

// Run опрашивает очередь до отмены контекста и ожидает текущую job при shutdown.
func (w *Worker) Run(ctx context.Context) {
	ticker := time.NewTicker(w.pollInterval)
	defer ticker.Stop()
	for {
		if err := w.runNext(ctx); err != nil && ctx.Err() == nil {
			slog.Error("collection worker iteration failed", "error", err)
		}
		select {
		case <-ctx.Done():
			w.wg.Wait()

			return
		case <-ticker.C:
		}
	}
}

// runNext арендует и выполняет не более одного задания.
func (w *Worker) runNext(ctx context.Context) error {
	job, err := w.store.Claim(ctx, w.owner, w.lease)
	if err != nil {
		return fmt.Errorf("claim job: %w", err)
	}
	if job == nil {
		return nil
	}
	w.wg.Add(1)
	defer w.wg.Done()
	leaseCtx, cancelLease := context.WithCancelCause(ctx)
	leaseDone := make(chan struct{})
	go func() {
		defer close(leaseDone)
		w.renewLease(leaseCtx, *job, cancelLease)
	}()
	defer func() { cancelLease(nil); <-leaseDone }()

	retry := false
	for _, source := range job.Sources {
		if source.Status == SourceSucceeded || source.Status == SourceTruncated || source.Status == SourceFailed {
			continue
		}
		if err := w.store.StartSource(leaseCtx, *job, source.ID); err != nil {
			return fmt.Errorf("start source: %w", err)
		}
		result, err := w.processSource(leaseCtx, *job, source)
		if leaseCtx.Err() != nil {
			return context.Cause(leaseCtx)
		}
		if err != nil {
			return err
		}
		if err := w.store.FinishSource(leaseCtx, *job, result); err != nil {
			return fmt.Errorf("finish source: %w", err)
		}
		retry = retry || result.Status == SourceQueued
	}
	if retry {
		return w.store.requeueDelivery(leaseCtx, *job, time.Minute)
	}
	if err := w.store.FinishJob(leaseCtx, *job); err != nil {
		return fmt.Errorf("finish job: %w", err)
	}

	return nil
}

// renewLease не позволяет второй реплике забрать долгую активную job.
func (w *Worker) renewLease(ctx context.Context, job Job, cancel context.CancelCauseFunc) {
	interval := w.lease / 3
	if interval <= 0 {
		cancel(fmt.Errorf("collection lease must be positive"))

		return
	}
	ticker := time.NewTicker(interval)
	defer ticker.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-ticker.C:
			renewCtx, stop := context.WithTimeout(ctx, interval)
			err := w.store.RenewLease(renewCtx, job.ID, job.LeaseToken, w.lease)
			stop()
			if err != nil {
				if ctx.Err() == nil {
					slog.Error("renew collection job lease", "job_id", job.ID, "error", err)
				}
				cancel(err)

				return
			}
		}
	}
}

// processSource продолжает доставку сохранённого снимка источника после перезапуска.
func (w *Worker) processSource(ctx context.Context, job Job, source JobSource) (JobSource, error) {
	result := source
	result.Status, result.ErrorMessage = SourceFailed, ""
	delivery, err := w.store.loadDelivery(ctx, job, source.ID)
	if err != nil {
		return result, err
	}
	if delivery == nil {
		if source.Kind == sourceTelegram && job.Trigger != triggerManual {
			waiting, pendingErr := w.store.hasPendingTelegramDelivery(ctx, job, source)
			if pendingErr != nil {
				return result, pendingErr
			}
			if waiting {
				result.Status = SourceQueued
				result.ErrorMessage = "Ожидает завершения предыдущего импорта из этого канала."

				return result, nil
			}
		}
		candidates, truncated, collectErr := w.collectCandidates(ctx, job, source)
		if collectErr != nil {
			result.ErrorMessage = safeError(collectErr)

			return result, nil
		}
		snapshot := makeDelivery(candidates, truncated || len(candidates) == job.MaxItemsPerSource)
		if err = w.store.saveDelivery(ctx, job, source.ID, snapshot); err != nil {
			return result, err
		}
		delivery = &snapshot
	}

	outcome, err := w.sendDelivery(ctx, job, source.ID, *delivery)
	if err != nil || ctx.Err() != nil {
		return result, err
	}
	result.ErrorMessage = outcome.message
	result.CollectedTotal = len(delivery.Entries)
	result.ImportedTotal, result.DuplicatesTotal, result.InvalidTotal = 0, 0, 0
	for _, entry := range delivery.Entries {
		switch entry.Status {
		case statusImported:
			result.ImportedTotal++
		case statusDuplicate:
			result.DuplicatesTotal++
		case statusInvalid:
			result.InvalidTotal++
		}
	}
	if source.Kind == sourceTelegram && job.Trigger != triggerManual {
		checkpoint := delivery.checkpoint(source.SourceID)
		if !checkpoint.LastPublishedAt.IsZero() {
			if err = w.store.UpsertCheckpoint(ctx, job, checkpoint); err != nil {
				return result, err
			}
		}
	}
	switch {
	case outcome.retry:
		result.Status = SourceQueued
	case result.ErrorMessage != "":
		result.Status = SourceFailed
	case result.CollectedTotal > 0 && result.InvalidTotal == result.CollectedTotal:
		result.ErrorMessage = "tasks не принял ни одного кандидата"
	case delivery.Truncated:
		result.Status = SourceTruncated
	default:
		result.Status = SourceSucceeded
	}

	return result, nil
}

func (w *Worker) collectCandidates(ctx context.Context, job Job, source JobSource) ([]Candidate, bool, error) {
	switch source.Kind {
	case sourceTelegram:
		candidates, err := w.collectTelegram(ctx, job, source)
		sort.Slice(candidates, func(i, j int) bool { return candidates[i].MessageID < candidates[j].MessageID })

		return candidates, false, err
	case websiteSourceType:
		return w.collectWebsite(ctx, job, source)
	default:
		return nil, false, fmt.Errorf("unsupported source kind %q", source.Kind)
	}
}

// collectTelegram учитывает checkpoint только для планового и bootstrap-сбора.
func (w *Worker) collectTelegram(ctx context.Context, job Job, source JobSource) ([]Candidate, error) {
	if w.telegram == nil {
		return nil, fmt.Errorf("сбор из Telegram выключен")
	}
	if job.PublishedFrom == nil || job.PublishedTo == nil {
		return nil, fmt.Errorf("telegram job has no publication range")
	}
	afterID := int64(0)
	publishedFrom := *job.PublishedFrom
	if job.Trigger != triggerManual {
		checkpoint, err := w.store.GetCheckpoint(ctx, source.SourceID)
		if err != nil {
			return nil, err
		}
		if checkpoint != nil {
			afterID = checkpoint.LastMessageID
			if checkpoint.LastPublishedAt.Before(publishedFrom) {
				publishedFrom = checkpoint.LastPublishedAt
			}
		}
	}
	messages, err := w.telegram.ReadRange(ctx, source.SourceID, publishedFrom, *job.PublishedTo, afterID, job.MaxItemsPerSource)
	if err != nil {
		return nil, err
	}
	items := make([]Candidate, 0, len(messages))
	for _, message := range messages {
		raw := domain.RawTask{
			Source: domain.Source{
				ID:   domain.SourceManual,
				Name: source.SourceID,
				Type: domain.SourceTypeTelegram,
			},
			RawContent:  []byte(message.Text),
			SourceURL:   message.URL,
			RetrievedAt: time.Now().UTC(),
		}
		candidate, err := w.normalize(ctx, job.ID, "telegram:"+source.SourceID, fmt.Sprintf("%s:%d", source.SourceID, message.ID), raw, &message.PublishedAt, message.ID)
		if err != nil {
			return nil, fmt.Errorf("normalize Telegram message %d: %w", message.ID, err)
		}
		items = append(items, candidate)
	}

	return items, nil
}

// collectWebsite загружает и нормализует одну ссылку.
// Problem-list разворачивается в набор кандидатов, каждый со своим SourceURL
// (external ID), а ссылка на список передаётся tasks через ProblemList.
// Второе значение — источник отдал не весь набор: парсер пометил ответ
// неполным или сработал лимит job'а.
func (w *Worker) collectWebsite(ctx context.Context, job Job, source JobSource) ([]Candidate, bool, error) {
	batch, err := w.websites.ReadURL(ctx, source.SourceID, source.URL)
	w.quality.record(ctx, source.SourceID, batch, err)
	if err != nil {
		return nil, false, err
	}

	truncated := batch.Partial
	items := make([]Candidate, 0, len(batch.RawTasks))
	for position, raw := range batch.RawTasks {
		if len(items) >= job.MaxItemsPerSource {
			truncated = true

			break // лимит job'а ограничивает охват крупного problem-list
		}
		candidate, err := w.normalize(ctx, job.ID, source.SourceID, raw.SourceURL, raw, nil, 0)
		if err != nil {
			return nil, false, fmt.Errorf("normalize website task %q: %w", raw.SourceURL, err)
		}
		candidate.ProblemList = batch.ProblemList
		if batch.ProblemList != nil {
			candidate.ProblemListPosition = &position
		}
		items = append(items, candidate)
	}
	// Признак неполного списка передаётся tasks вместе со ссылкой на список:
	// кандидаты держат указатель на тот же объект, поэтому достаточно одного update.
	if batch.ProblemList != nil {
		batch.ProblemList.Truncated = truncated
	}

	return items, truncated, nil
}

// normalize переводит parser domain в стабильный контракт tasks.
func (w *Worker) normalize(ctx context.Context, jobID uuid.UUID, sourceID, externalID string, raw domain.RawTask, publishedAt *time.Time, messageID int64) (Candidate, error) {
	result, err := w.pipeline.Run(ctx, raw)
	if err != nil {
		return Candidate{}, err
	}
	tags := make([]string, 0, len(result.Task.Tags))
	for _, tag := range result.Task.Tags {
		tags = append(tags, string(tag))
	}
	examples := make([]Example, 0, len(result.Task.Examples))
	for _, example := range result.Task.Examples {
		examples = append(examples, Example{
			Input:       example.Input,
			Output:      example.Output,
			Explanation: example.Explanation,
		})
	}

	return Candidate{
		ExternalID:        externalID,
		SourceID:          sourceID,
		SourceName:        result.Task.Source.Name,
		SourceURL:         result.Task.SourceURL,
		SourceHash:        result.Task.SourceHash,
		SourcePublishedAt: publishedAt,
		RetrievedAt:       time.Now().UTC(),
		CollectionJobID:   jobID,
		Title:             result.Task.Title,
		Statement:         result.Task.Description,
		Difficulty:        result.Task.Difficulty.String(),
		Tags:              tags,
		Examples:          examples,
		Constraints:       result.Task.Constraints,
		MessageID:         messageID,
	}, nil
}

// importCandidates отправляет батчи и возвращает кандидатов, подтверждённых tasks.
type deliveryOutcome struct {
	message string
	retry   bool
}

func (w *Worker) sendDelivery(ctx context.Context, job Job, sourceID uuid.UUID, delivery deliverySnapshot) (deliveryOutcome, error) {
	for start := 0; start < len(delivery.Entries); {
		end := delivery.batchEnd(start)
		for range deliveryAttempts {
			candidates, indexes := delivery.pending(start, end)
			if len(candidates) == 0 {
				break
			}
			results, err := w.sink.Import(ctx, candidates)
			if err != nil {
				return deliveryOutcome{
					message: safeError(err),
					retry:   !errors.Is(err, errPermanentImport),
				}, nil
			}
			if err = delivery.record(indexes, results); err != nil {
				return deliveryOutcome{
					message: safeError(err),
				}, nil
			}
			if err = w.store.saveDelivery(ctx, job, sourceID, delivery); err != nil {
				return deliveryOutcome{}, err
			}
		}
		start = end
	}
	for _, entry := range delivery.Entries {
		if entry.Status == "" {
			return deliveryOutcome{
				message: "Часть кандидатов ожидает повторной доставки.",
				retry:   true,
			}, nil
		}
	}

	return deliveryOutcome{}, nil
}

// safeError обрезает безопасное техническое описание без входного содержимого.
func safeError(err error) string {
	message := strings.TrimSpace(err.Error())
	if len(message) > 500 {
		message = message[:500]
	}

	return message
}

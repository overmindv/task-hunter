package collection

import (
	"context"
	"log/slog"
	"strings"

	"github.com/prometheus/client_golang/prometheus"
)

const (
	parserComplete     = "complete"
	parserFieldMissing = "missing"
)

// ParserQuality считает покрытие полей без содержимого задач или URL в метках и логах.
type ParserQuality struct {
	batches *prometheus.CounterVec
	fields  *prometheus.CounterVec
	log     *slog.Logger
}

func NewParserQuality(register func(prometheus.Collector) error, log *slog.Logger) (*ParserQuality, error) {
	batches := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "task_hunter_parser_batches_total",
		Help: "Результаты загрузки задач по источнику.",
	}, []string{sourceLabel, "result"})
	fields := prometheus.NewCounterVec(prometheus.CounterOpts{
		Name: "task_hunter_parser_fields_total",
		Help: "Наличие полей в задачах, извлечённых из источника.",
	}, []string{sourceLabel, "field", "state"})
	for _, metric := range []prometheus.Collector{batches, fields} {
		if err := register(metric); err != nil {
			return nil, err
		}
	}

	return &ParserQuality{
		batches: batches,
		fields:  fields,
		log:     log,
	}, nil
}

func (q *ParserQuality) record(ctx context.Context, source string, batch WebsiteBatch, err error) {
	if q == nil {
		return
	}
	switch source {
	case sourceCodeforces, sourceLeetCode, sourceCodeRun:
	default:
		return
	}
	result := parserComplete
	switch {
	case err != nil:
		result = "failed"
	case len(batch.RawTasks) == 0:
		result = "empty"
	case batch.Partial:
		result = "partial"
	}
	q.batches.WithLabelValues(source, result).Inc()

	missingRequired := 0
	for _, task := range batch.RawTasks {
		fields := []struct {
			name     string
			present  bool
			required bool
		}{
			{
				name:     "title",
				present:  strings.TrimSpace(task.Title) != "",
				required: true,
			},
			{
				name:     "statement",
				present:  strings.TrimSpace(task.Statement) != "",
				required: true,
			},
			{
				name:    "examples",
				present: len(task.Examples) > 0,
			},
			{
				name:    "constraints",
				present: len(task.Constraints) > 0,
			},
		}
		for _, field := range fields {
			state := "present"
			if !field.present {
				state = parserFieldMissing
				if field.required {
					missingRequired++
				}
			}
			q.fields.WithLabelValues(source, field.name, state).Inc()
		}
	}
	if missingRequired != 0 || result != parserComplete {
		q.log.WarnContext(ctx, "парсер источника вернул неполные данные",
			sourceLabel, source, "result", result, "candidates", len(batch.RawTasks), "missing_required", missingRequired)
	}
}

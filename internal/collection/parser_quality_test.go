package collection

import (
	"bytes"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/overmindv/task-hunter/internal/parser/domain"
	"github.com/prometheus/client_golang/prometheus"
)

func TestParserQualityReportsMissingFieldsWithoutRawContent(t *testing.T) {
	t.Parallel()
	registry := prometheus.NewRegistry()
	var logs bytes.Buffer
	quality, err := NewParserQuality(registry.Register, slog.New(slog.NewTextHandler(&logs, nil)))
	if err != nil {
		t.Fatal(err)
	}
	quality.record(t.Context(), sourceLeetCode, WebsiteBatch{
		RawTasks: []domain.RawTask{
			{
				Title:     "fixture-private-title",
				Statement: "example",
			},
			{
				Title:     "Second task",
				Statement: " ",
			},
		},
	}, nil)
	quality.record(t.Context(), sourceCodeRun, WebsiteBatch{}, errors.New("fixture-private-upstream-message"))
	quality.record(t.Context(), sourceCodeforces, WebsiteBatch{
		Partial: true,
		RawTasks: []domain.RawTask{{
			Title:     "Example",
			Statement: "Exists",
		}},
	}, nil)
	families, err := registry.Gather()
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, family := range families {
		if family.GetName() != "task_hunter_parser_fields_total" {
			continue
		}
		for _, metric := range family.Metric {
			labels := map[string]string{}
			for _, label := range metric.Label {
				labels[label.GetName()] = label.GetValue()
			}
			if labels["source"] == sourceLeetCode && labels["field"] == "statement" &&
				labels["state"] == parserFieldMissing && metric.Counter.GetValue() == 1 {
				found = true
			}
		}
	}
	if !found || !strings.Contains(logs.String(), "missing_required") || !strings.Contains(logs.String(), "result=partial") ||
		strings.Contains(logs.String(), "fixture-private") {
		t.Fatalf("missing warning or private input exposed: %s", logs.String())
	}
}

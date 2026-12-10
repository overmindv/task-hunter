package collection

import (
	"context"
	"os"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"
)

// TestLiveWebsiteExamples проверяет реальные ссылки поддерживаемых сайтов по явному флагу.
//
//nolint:paralleltest // Запрашиваем каждую контрольную страницу по очереди.
func TestLiveWebsiteExamples(t *testing.T) {
	t.Parallel()

	if os.Getenv("RUN_LIVE_WEBSITE_TESTS") != "1" {
		t.Skip("set RUN_LIVE_WEBSITE_TESTS=1")
	}
	reader := NewDirectWebsiteReader(12 * time.Second)
	defer reader.Close()
	worker := NewWorker(nil, nil, nil, nil, "live-test", time.Second, time.Minute)
	tests := []struct {
		source      string
		url         string
		title       string
		firstOutput string
	}{
		{
			source: sourceCodeRun,
			url:    "https://coderun.yandex.ru/problem/knight-move",
			title:  "ход конем",
		},
		{
			source:      sourceLeetCode,
			url:         "https://leetcode.com/problems/two-sum",
			title:       "two sum",
			firstOutput: "[0,1]",
		},
		{
			source: sourceCodeforces,
			url:    "https://codeforces.com/problemset/problem/1/A",
			title:  "theater square",
		},
	}
	for _, test := range tests {
		t.Run(test.source, func(t *testing.T) {
			ctx, cancel := context.WithTimeout(t.Context(), 12*time.Second)
			defer cancel()
			batch, err := reader.ReadURL(ctx, test.source, test.url)
			if err != nil {
				t.Fatal("failed to fetch control task")
			}
			if len(batch.RawTasks) != 1 {
				t.Fatalf("expected a single task from %q, got %d", test.url, len(batch.RawTasks))
			}
			raw := batch.RawTasks[0]
			//nolint:misspell // Принимаем британское написание заголовка источника.
			title := strings.NewReplacer("ё", "е", "theatre", "theater").Replace(strings.ToLower(strings.TrimSpace(raw.Title)))
			missing, changed := 0, 0
			for _, absent := range []bool{title == "", strings.TrimSpace(raw.Statement) == "", len(raw.Examples) == 0} {
				if absent {
					missing++
				}
			}
			if title != "" && !strings.Contains(title, test.title) {
				changed++
			}
			compared := 1
			if test.firstOutput != "" {
				compared++
				if len(raw.Examples) != 0 && strings.Join(strings.Fields(raw.Examples[0].Output), "") != test.firstOutput {
					changed++
				}
			}
			t.Logf("missing fields: %d/3, changed fields: %d/%d", missing, changed, compared)
			if missing != 0 || changed != 0 {
				t.Fatal("parser output differs from the checked source example")
			}
			candidate, err := worker.normalize(ctx, uuid.New(), test.source, raw.SourceURL, raw, nil, 0)
			if err != nil {
				t.Fatalf("normalize tasks candidate: %v", err)
			}
			if candidate.Difficulty != "easy" && candidate.Difficulty != "medium" && candidate.Difficulty != "hard" {
				t.Fatalf("tasks would reject difficulty %q", candidate.Difficulty)
			}
		})
	}
}

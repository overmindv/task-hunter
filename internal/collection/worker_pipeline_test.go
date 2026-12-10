package collection

import (
	"context"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/overmindv/task-hunter/internal/parser/domain"
)

// TestWorkerNormalizeClassifiesDifficulty проверяет допустимую сложность для tasks.
func TestWorkerNormalizeClassifiesDifficulty(t *testing.T) {
	t.Parallel()

	worker := NewWorker(nil, nil, nil, nil, "test", time.Second, time.Minute)
	raw := domain.RawTask{
		Source: domain.Source{
			ID:   domain.SourceLeetCode,
			Name: "LeetCode",
			Type: domain.SourceTypeWebsite,
		},
		RawContent:  []byte("<p>Find two numbers in the array.</p>"),
		SourceURL:   "https://leetcode.com/problems/two-sum",
		RetrievedAt: time.Now().UTC(),
		Title:       "Two Sum",
		Statement:   "Find two numbers in the array.",
	}
	candidate, err := worker.normalize(context.Background(), uuid.New(), sourceLeetCode, raw.SourceURL, raw, nil, 0)
	if err != nil {
		t.Fatal(err)
	}
	if candidate.Difficulty == "unknown" {
		t.Fatalf("tasks would reject candidate: %#v", candidate)
	}
}

// stubWebsiteReader возвращает предзаданный батч, как DirectWebsiteReader.
type stubWebsiteReader struct {
	batch WebsiteBatch
}

func (s *stubWebsiteReader) ReadURL(_ context.Context, _, _ string) (WebsiteBatch, error) {
	return s.batch, nil
}

func (s *stubWebsiteReader) Close() {}

// TestCollectWebsiteProblemList проверяет разворачивание problem-list в кандидатов:
// каждый кандидат получает свой SourceURL и ссылку на список, лимит ограничивает охват.
func TestCollectWebsiteProblemList(t *testing.T) {
	t.Parallel()

	worker := NewWorker(nil, nil, &stubWebsiteReader{
		batch: WebsiteBatch{
			RawTasks: []domain.RawTask{
				{
					Source: domain.Source{
						ID:   domain.SourceLeetCode,
						Name: "LeetCode",
						Type: domain.SourceTypeWebsite,
					},
					SourceURL: "https://leetcode.com/problems/two-sum",
					Statement: "Find two numbers in the array.",
				},
				{
					Source: domain.Source{
						ID:   domain.SourceLeetCode,
						Name: "LeetCode",
						Type: domain.SourceTypeWebsite,
					},
					SourceURL: "https://leetcode.com/problems/add-two-numbers",
					Statement: "Add two numbers.",
				},
				{
					Source: domain.Source{
						ID:   domain.SourceLeetCode,
						Name: "LeetCode",
						Type: domain.SourceTypeWebsite,
					},
					SourceURL: "https://leetcode.com/problems/valid-parentheses",
					Statement: "Validate parentheses.",
				},
			},
			ProblemList: &ProblemListRef{
				Name:      "oy4y273c",
				SourceID:  sourceLeetCode,
				SourceURL: "https://leetcode.com/problem-list/oy4y273c",
			},
		},
	}, nil, "test", time.Second, time.Minute)

	job := Job{
		ID:                uuid.New(),
		MaxItemsPerSource: 2,
	}
	candidates, truncated, err := worker.collectWebsite(context.Background(), job, JobSource{})
	if err != nil {
		t.Fatal(err)
	}
	if !truncated {
		t.Fatal("лимит job'а не пометил источник неполным")
	}
	if len(candidates) != 2 {
		t.Fatalf("expected 2 candidates (limit), got %d", len(candidates))
	}
	if candidates[0].SourceURL != "https://leetcode.com/problems/two-sum" {
		t.Fatalf("unexpected first source url %q", candidates[0].SourceURL)
	}
	for _, candidate := range candidates {
		if candidate.ProblemList == nil || candidate.ProblemList.SourceURL != "https://leetcode.com/problem-list/oy4y273c" {
			t.Fatalf("problem list not propagated: %#v", candidate.ProblemList)
		}
	}
}

// TestCollectWebsitePartialBatch проверяет, что неполный ответ парсера
// отмечает источник truncated даже без срабатывания лимита job'а.
func TestCollectWebsitePartialBatch(t *testing.T) {
	t.Parallel()

	worker := NewWorker(nil, nil, &stubWebsiteReader{
		batch: WebsiteBatch{
			RawTasks: []domain.RawTask{
				{
					Source: domain.Source{
						ID:   domain.SourceLeetCode,
						Name: "LeetCode",
						Type: domain.SourceTypeWebsite,
					},
					SourceURL: "https://leetcode.com/problems/two-sum",
					Statement: "Find two numbers in the array.",
				},
			},
			Partial: true,
			ProblemList: &ProblemListRef{
				Name:      "oy4y273c",
				SourceID:  sourceLeetCode,
				SourceURL: "https://leetcode.com/problem-list/oy4y273c",
			},
		},
	}, nil, "test", time.Second, time.Minute)

	job := Job{
		ID:                uuid.New(),
		MaxItemsPerSource: 10,
	}
	candidates, truncated, err := worker.collectWebsite(context.Background(), job, JobSource{})
	if err != nil {
		t.Fatal(err)
	}
	if len(candidates) != 1 {
		t.Fatalf("expected 1 candidate, got %d", len(candidates))
	}
	if !truncated {
		t.Fatal("неполный батч не пометил источник truncated")
	}
	if candidates[0].ProblemList == nil || !candidates[0].ProblemList.Truncated {
		t.Fatal("кандидат не передал признак неполного списка в tasks")
	}
}

func TestWebsiteDeliveryKeepsOriginalProblemListPosition(t *testing.T) {
	t.Parallel()
	work := NewWorker(nil, nil, &stubWebsiteReader{
		batch: WebsiteBatch{
			ProblemList: &ProblemListRef{
				Name: "Очереди",
			},
			RawTasks: []domain.RawTask{
				{
					Source: domain.Source{
						ID:   domain.SourceLeetCode,
						Name: "LeetCode",
						Type: domain.SourceTypeWebsite,
					},
					SourceURL: "https://leetcode.com/problems/first/",
					Title:     "First task",
					Statement: "Find the first element.",
				},
				{
					Source: domain.Source{
						ID:   domain.SourceLeetCode,
						Name: "LeetCode",
						Type: domain.SourceTypeWebsite,
					},
					SourceURL: "https://leetcode.com/problems/second/",
					Title:     "Second task",
					Statement: "Find the second element.",
				},
			},
		},
	}, nil, "", time.Second, time.Minute)
	items, _, err := work.collectWebsite(t.Context(), Job{
		ID:                uuid.New(),
		MaxItemsPerSource: 10,
	}, JobSource{})
	if err != nil || len(items) != 2 {
		t.Fatalf("collect problem list: %v, %v", items, err)
	}
	delivery := makeDelivery(items, false)
	if err = delivery.record(map[string]int{items[0].ExternalID: 0}, []ImportResult{{
		ExternalID: items[0].ExternalID,
		Status:     statusImported,
	}}); err != nil {
		t.Fatal(err)
	}
	retry, _ := delivery.pending(0, len(items))
	if len(retry) != 1 || retry[0].ProblemListPosition == nil || *retry[0].ProblemListPosition != 1 {
		t.Fatalf("retry changed the original position: %v", retry)
	}
}

func TestQueuedTelegramSourceDoesNotReadWhenDisabled(t *testing.T) {
	t.Parallel()
	work := NewWorker(nil, nil, nil, nil, "test", time.Second, time.Minute)
	if _, err := work.collectTelegram(t.Context(), Job{}, JobSource{
		Kind: sourceTelegram,
	}); err == nil {
		t.Fatal("a disabled Telegram source attempted to read a queued channel")
	}
}

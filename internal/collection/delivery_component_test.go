//go:build component

package collection

import (
	"context"
	"errors"
	"slices"
	"testing"
	"time"

	"github.com/google/uuid"
)

type importFunc func(context.Context, []Candidate) ([]ImportResult, error)

func (f importFunc) Import(ctx context.Context, items []Candidate) ([]ImportResult, error) {
	return f(ctx, items)
}

type fixtureTelegram []TelegramMessage

func (r fixtureTelegram) ReadRange(context.Context, string, time.Time, time.Time, int64, int) ([]TelegramMessage, error) {
	return r, nil
}

func scheduledDelivery(t *testing.T, store *Store) (Job, fixtureTelegram) {
	t.Helper()
	from := time.Unix(100, 0).UTC()
	job, err := store.CreateScheduled(t.Context(), "scheduled", uuid.New(), []string{"test-channel"},
		from, from.Add(time.Hour), 10)
	if err != nil {
		t.Fatal(err)
	}
	return job, fixtureTelegram{
		{
			ID:          21,
			PublishedAt: from.Add(3 * time.Minute),
			Text:        "Find the smallest queue element.",
			URL:         "https://t.me/test-channel/21",
		},
		{
			ID:          10,
			PublishedAt: from.Add(time.Minute),
			Text:        "Find the first queue element.",
			URL:         "https://t.me/test-channel/10",
		},
		{
			ID:          15,
			PublishedAt: from.Add(2 * time.Minute),
			Text:        "Find the last queue element.",
			URL:         "https://t.me/test-channel/15",
		},
	}
}

func TestDeliveryResumesAfterWorkerStops(t *testing.T) {
	t.Parallel()
	store := leaseTestStore(t)
	job, messages := scheduledDelivery(t, store)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()

	calls := 0
	first := importFunc(func(_ context.Context, items []Candidate) ([]ImportResult, error) {
		calls++
		if calls == 1 {
			if len(items) != 3 || items[0].MessageID != 10 || items[1].MessageID != 15 || items[2].MessageID != 21 {
				t.Fatalf("unexpected first delivery: %v", items)
			}
			return []ImportResult{
				{
					ExternalID: items[2].ExternalID,
					Status:     statusDuplicate,
				},
				{
					ExternalID: items[1].ExternalID,
					Status:     statusImportError,
				},
				{
					ExternalID: items[0].ExternalID,
					Status:     statusImported,
				},
			}, nil
		}
		cancel()

		return nil, ctx.Err()
	})
	if err := NewWorker(store, messages, nil, first, "first", time.Second, time.Minute).runNext(ctx); !errors.Is(err, context.Canceled) {
		t.Fatalf("first worker should stop: %v", err)
	}
	if _, err := store.db.Exec(t.Context(), "UPDATE collection_jobs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1", job.ID); err != nil {
		t.Fatal(err)
	}
	second := importFunc(func(_ context.Context, items []Candidate) ([]ImportResult, error) {
		if len(items) != 1 || items[0].ExternalID != "test-channel:15" || items[0].Statement == "" {
			t.Fatalf("only the unacknowledged candidate should be replayed: %v", items)
		}
		return []ImportResult{{
			ExternalID: items[0].ExternalID,
			Status:     statusImported,
		}}, nil
	})
	// После перезапуска источник уже можно не читать. Нужный payload хранится в PostgreSQL.
	if err := NewWorker(store, nil, nil, second, "second", time.Second, time.Minute).runNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	finished, err := store.Get(t.Context(), job.ID)
	if err != nil || finished.Status != JobSucceeded || finished.CollectedTotal != 3 ||
		finished.ImportedTotal != 2 || finished.DuplicatesTotal != 1 {
		t.Fatalf("resumed results not preserved: %+v %v", finished, err)
	}
	cp, err := store.GetCheckpoint(t.Context(), "test-channel")
	if err != nil || cp == nil || cp.LastMessageID != 21 {
		t.Fatalf("checkpoint did not advance after restart: %+v %v", cp, err)
	}
	snapshot, err := store.loadDelivery(t.Context(), finished, finished.Sources[0].ID)
	if err != nil || snapshot != nil {
		t.Fatalf("terminal job still holds candidate payloads: %v %v", snapshot, err)
	}
}

func TestDeliveryLeavesCheckpointBeforePersistentGap(t *testing.T) {
	t.Parallel()
	store := leaseTestStore(t)
	job, messages := scheduledDelivery(t, store)
	var calls [][]string
	sink := importFunc(func(_ context.Context, items []Candidate) ([]ImportResult, error) {
		ids := make([]string, 0, len(items))
		results := make([]ImportResult, 0, len(items))
		for _, item := range items {
			ids = append(ids, item.ExternalID)
			status := statusImportError
			switch item.ExternalID {
			case "test-channel:10":
				status = statusInvalid
			case "test-channel:21":
				status = statusImported
			}
			results = append(results, ImportResult{
				ExternalID: item.ExternalID,
				Status:     status,
			})
		}
		calls = append(calls, ids)

		return results, nil
	})
	if err := NewWorker(store, messages, nil, sink, "worker", time.Second, time.Minute).runNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	if len(calls) != deliveryAttempts || !slices.Equal(calls[0], []string{"test-channel:10", "test-channel:15", "test-channel:21"}) {
		t.Fatalf("unexpected attempts: %v", calls)
	}
	for _, retry := range calls[1:] {
		if !slices.Equal(retry, []string{"test-channel:15"}) {
			t.Fatalf("terminal results were retried: %v", retry)
		}
	}
	finished, err := store.Get(t.Context(), job.ID)
	if err != nil || finished.Status != JobQueued || finished.Sources[0].Status != SourceQueued ||
		finished.Sources[0].InvalidTotal != 1 || finished.Sources[0].ImportedTotal != 1 {
		t.Fatalf("partial results not preserved: %+v %v", finished, err)
	}
	cp, err := store.GetCheckpoint(t.Context(), "test-channel")
	if err != nil || cp == nil || cp.LastMessageID != 10 {
		t.Fatalf("checkpoint crossed the unresolved message: %+v %v", cp, err)
	}

	newer, _ := scheduledDelivery(t, store)
	// Другие задания можно брать сразу, но новый сбор этого канала ждёт сохранённый снимок.
	if err = NewWorker(store, nil, nil, nil, "later", time.Second, time.Minute).runNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	waiting, err := store.Get(t.Context(), newer.ID)
	if err != nil || waiting.Status != JobQueued || waiting.Sources[0].ErrorMessage == "" {
		t.Fatalf("newer collection should wait without reading the channel: %+v %v", waiting, err)
	}
	if _, err = store.db.Exec(t.Context(), "UPDATE collection_jobs SET lease_expires_at = clock_timestamp() - interval '1 second' WHERE id = $1", job.ID); err != nil {
		t.Fatal(err)
	}
	recovered := importFunc(func(_ context.Context, items []Candidate) ([]ImportResult, error) {
		if len(items) != 1 || items[0].ExternalID != "test-channel:15" {
			t.Fatalf("rescheduled job should retry the unresolved candidate: %v", items)
		}

		return []ImportResult{{
			ExternalID: items[0].ExternalID,
			Status:     statusImported,
		}}, nil
	})
	if err = NewWorker(store, nil, nil, recovered, "recovered", time.Second, time.Minute).runNext(t.Context()); err != nil {
		t.Fatal(err)
	}
	cp, err = store.GetCheckpoint(t.Context(), "test-channel")
	if err != nil || cp == nil || cp.LastMessageID != 21 {
		t.Fatalf("checkpoint did not advance after recovery: %+v %v", cp, err)
	}
}

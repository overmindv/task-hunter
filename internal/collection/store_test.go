//go:build component

package collection

import (
	"context"
	"errors"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
)

// TestCreateManualIsAtomicAndIdempotent проверяет откат при дублировании источника и повтор по ключу.
func TestCreateManualIsAtomicAndIdempotent(t *testing.T) {
	t.Parallel()
	store := leaseTestStore(t)
	ctx := context.Background()
	actor := uuid.New()
	input := CreateInput{
		IdempotencyKey:    uuid.New(),
		MaxItemsPerSource: 10,
		TelegramChannels:  []string{"first", "first"},
	}
	if _, err := store.CreateManual(ctx, actor, input); err == nil {
		t.Fatal("duplicate source was accepted")
	}
	if _, err := store.GetByIdempotency(ctx, input.IdempotencyKey); !errors.Is(err, pgx.ErrNoRows) {
		t.Fatalf("failed creation persisted a job: %v", err)
	}

	input.TelegramChannels = input.TelegramChannels[:1]
	created, err := store.CreateManual(ctx, actor, input)
	if err != nil {
		t.Fatal(err)
	}
	input.TelegramChannels = []string{"ignored"}
	repeated, err := store.CreateManual(ctx, uuid.New(), input)
	if err != nil {
		t.Fatal(err)
	}
	if repeated.ID != created.ID || repeated.RequestedBy == nil || *repeated.RequestedBy != actor ||
		repeated.PublishedFrom != nil || repeated.PublishedTo != nil ||
		len(repeated.Sources) != 1 || repeated.Sources[0].SourceID != "first" {
		t.Fatalf("idempotent create returned different data: %+v", repeated)
	}
}

// TestClaimLocksAndOrdering проверяет advisory lock, SKIP LOCKED и единственную активную аренду.
func TestClaimLocksAndOrdering(t *testing.T) {
	t.Parallel()
	store := leaseTestStore(t)
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	first := newLeaseTestJob(t, store)
	second := newLeaseTestJob(t, store)
	if _, err := store.db.Exec(ctx, "UPDATE collection_jobs SET created_at=created_at - interval '1 day' WHERE id=$1", first.ID); err != nil {
		t.Fatal(err)
	}

	lock, err := store.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer lock.Rollback(ctx) //nolint:errcheck
	if _, lockErr := lock.Exec(ctx, "SELECT pg_advisory_xact_lock(hashtext('task-hunter/collection-claim'))"); lockErr != nil {
		t.Fatal(lockErr)
	}
	if job, claimErr := store.Claim(ctx, "another", time.Minute); claimErr != nil || job != nil {
		t.Fatalf("claim while advisory lock held: %+v, %v", job, claimErr)
	}
	if unlockErr := lock.Rollback(ctx); unlockErr != nil {
		t.Fatal(unlockErr)
	}

	rowLock, err := store.db.Begin(ctx)
	if err != nil {
		t.Fatal(err)
	}
	defer rowLock.Rollback(ctx) //nolint:errcheck
	if _, lockErr := rowLock.Exec(ctx, "SELECT id FROM collection_jobs WHERE id=$1 FOR UPDATE", first.ID); lockErr != nil {
		t.Fatal(lockErr)
	}
	claimed, err := store.Claim(ctx, "worker", time.Minute)
	if err != nil || claimed == nil || claimed.ID != second.ID {
		t.Fatalf("claim must skip locked oldest job: %+v, %v", claimed, err)
	}
	if unlockErr := rowLock.Rollback(ctx); unlockErr != nil {
		t.Fatal(unlockErr)
	}
	if job, claimErr := store.Claim(ctx, "waiting", time.Minute); claimErr != nil || job != nil {
		t.Fatalf("claim while another job active: %+v, %v", job, claimErr)
	}
	if finishErr := store.FinishJob(ctx, *claimed); finishErr != nil {
		t.Fatal(finishErr)
	}
	newLeaseTestJob(t, store)
	type claimResult struct {
		job *Job
		err error
	}
	results := make(chan claimResult, 2)
	for _, owner := range []string{"worker-a", "worker-b"} {
		go func() {
			job, claimErr := store.Claim(ctx, owner, time.Minute)
			results <- claimResult{job, claimErr}
		}()
	}
	count := 0
	for range 2 {
		result := <-results
		if result.err != nil {
			t.Error(result.err)
		}
		if result.job != nil {
			count++
			if result.job.ID != first.ID {
				t.Errorf("claim did not pick the oldest job: %s", result.job.ID)
			}
		}
	}
	if count != 1 {
		t.Fatalf("concurrent claims returned %d jobs, want 1", count)
	}
}

// TestFinishJobAndNotifications проверяет частичный успех и подтверждение уведомления владельцем.
func TestFinishJobAndNotifications(t *testing.T) {
	t.Parallel()
	store := leaseTestStore(t)
	ctx := context.Background()
	actor := uuid.New()
	input := CreateInput{
		IdempotencyKey:    uuid.New(),
		MaxItemsPerSource: 10,
		TelegramChannels:  []string{"done", "unavailable"},
	}
	created, err := store.CreateManual(ctx, actor, input)
	if err != nil {
		t.Fatal(err)
	}
	claimed, err := store.Claim(ctx, "worker", time.Minute)
	if err != nil || claimed == nil || claimed.ID != created.ID {
		t.Fatalf("claim: %+v, %v", claimed, err)
	}
	source := claimed.Sources[0]
	source.Status = SourceTruncated
	source.CollectedTotal, source.ImportedTotal = 7, 4
	source.DuplicatesTotal, source.InvalidTotal = 2, 1
	if finishErr := store.FinishSource(ctx, *claimed, source); finishErr != nil {
		t.Fatal(finishErr)
	}
	failed := claimed.Sources[1]
	failed.Status = SourceFailed
	failed.ErrorMessage = "fetch failed"
	if finishErr := store.FinishSource(ctx, *claimed, failed); finishErr != nil {
		t.Fatal(finishErr)
	}
	if finishErr := store.FinishJob(ctx, *claimed); finishErr != nil {
		t.Fatal(finishErr)
	}

	if requeueErr := store.RequeueFailed(ctx, claimed.ID); requeueErr == nil {
		t.Fatal("partial job was requeued")
	}
	finished, err := store.Get(ctx, claimed.ID)
	if err != nil {
		t.Fatal(err)
	}
	if finished.Status != JobPartial || finished.ErrorCount != 1 || finished.ErrorMessage == "" ||
		finished.CollectedTotal != 7 || finished.ImportedTotal != 4 ||
		finished.DuplicatesTotal != 2 || finished.InvalidTotal != 1 || finished.FinishedAt == nil ||
		finished.Sources[1].Status != SourceFailed || finished.Sources[1].ErrorMessage != failed.ErrorMessage {
		t.Fatalf("unexpected aggregate or failed requeue rollback: %+v", finished)
	}
	unread, err := store.List(ctx, actor, true, 10, 0)
	if err != nil || len(unread) != 1 || unread[0].ID != claimed.ID || unread[0].NotificationAcknowledged {
		t.Fatalf("list unread: %+v, %v", unread, err)
	}
	if ackErr := store.Acknowledge(ctx, claimed.ID, uuid.New()); ackErr == nil {
		t.Fatal("another actor acknowledged the job")
	}
	if ackErr := store.Acknowledge(ctx, claimed.ID, actor); ackErr != nil {
		t.Fatal(ackErr)
	}
	unread, err = store.List(ctx, actor, true, 10, 0)
	if err != nil || len(unread) != 0 {
		t.Fatalf("acknowledged job is unread: %+v, %v", unread, err)
	}
	finished, err = store.Get(ctx, claimed.ID)
	if err != nil || !finished.NotificationAcknowledged {
		t.Fatalf("acknowledgement missing: %+v, %v", finished, err)
	}
}

// TestListRejectsNegativePagination проверяет ошибки PostgreSQL на отрицательной пагинации.
func TestListRejectsNegativePagination(t *testing.T) {
	t.Parallel()
	store := leaseTestStore(t)
	ctx := context.Background()
	for _, page := range []struct {
		limit    int
		offset   int
		sqlState string
	}{
		{
			limit:    -1,
			offset:   0,
			sqlState: "2201W",
		},
		{
			limit:    10,
			offset:   -1,
			sqlState: "2201X",
		},
	} {
		_, err := store.List(ctx, uuid.Nil, false, page.limit, page.offset)
		var pgErr *pgconn.PgError
		if !errors.As(err, &pgErr) || pgErr.Code != page.sqlState {
			t.Fatalf("list(%d, %d): expected SQLSTATE %s, got %v", page.limit, page.offset, page.sqlState, err)
		}
	}
}

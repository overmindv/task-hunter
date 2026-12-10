package collection

import (
	"context"
	"errors"
	"fmt"
	"time"

	jet "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
)

// ErrLeaseLost означает, что попытка больше не имеет права изменять задание.
var ErrLeaseLost = errors.New("collection job lease is no longer owned")

// Store сохраняет задания, источники и checkpoint в PostgreSQL.
type Store struct {
	db *pgxpool.Pool
}

// NewStore создаёт repository очереди заданий.
func NewStore(db *pgxpool.Pool) *Store {
	return &Store{
		db: db,
	}
}

// Ping проверяет готовность PostgreSQL.
func (s *Store) Ping(ctx context.Context) error {
	if err := s.db.Ping(ctx); err != nil {
		return fmt.Errorf("ping collection db: %w", err)
	}

	return nil
}

// CreateManual создаёт ручное задание или возвращает ранее созданное по idempotency key.
func (s *Store) CreateManual(ctx context.Context, actorID uuid.UUID, input CreateInput) (Job, error) {
	job := Job{
		ID:                uuid.New(),
		Trigger:           triggerManual,
		RequestedBy:       &actorID,
		IdempotencyKey:    input.IdempotencyKey,
		PublishedFrom:     input.PublishedFrom,
		PublishedTo:       input.PublishedTo,
		MaxItemsPerSource: input.MaxItemsPerSource,
		Status:            JobQueued,
	}

	sources := make([]JobSource, 0, len(input.TelegramChannels)+len(input.WebsiteURLs))
	for _, channel := range input.TelegramChannels {
		sources = append(sources, JobSource{
			ID:       uuid.New(),
			JobID:    job.ID,
			Kind:     sourceTelegram,
			SourceID: channel,
			Status:   SourceQueued,
		})
	}

	seenURLs := make(map[string]struct{}, len(input.WebsiteURLs))
	for _, rawURL := range input.WebsiteURLs {
		sourceID, normalized, err := NormalizeWebsiteURL(rawURL)
		if err != nil {
			return Job{}, err
		}
		if _, exists := seenURLs[normalized]; exists {
			continue
		}
		seenURLs[normalized] = struct{}{}
		sources = append(sources, JobSource{
			ID:       uuid.New(),
			JobID:    job.ID,
			Kind:     websiteSourceType,
			SourceID: sourceID,
			URL:      normalized,
			Status:   SourceQueued,
		})
	}

	created, err := s.create(ctx, job, sources)
	if err != nil {
		return Job{}, err
	}
	if !created {
		return s.GetByIdempotency(ctx, input.IdempotencyKey)
	}

	return s.Get(ctx, job.ID)
}

// CreateScheduled создаёт идемпотентное scheduled или bootstrap задание.
func (s *Store) CreateScheduled(ctx context.Context, trigger string, key uuid.UUID, channels []string, from, to time.Time, limit int) (Job, error) {
	job := Job{
		ID:                uuid.New(),
		Trigger:           trigger,
		IdempotencyKey:    key,
		PublishedFrom:     &from,
		PublishedTo:       &to,
		MaxItemsPerSource: limit,
		Status:            JobQueued,
	}

	sources := make([]JobSource, 0, len(channels))
	for _, channel := range channels {
		sources = append(sources, JobSource{
			ID:       uuid.New(),
			JobID:    job.ID,
			Kind:     sourceTelegram,
			SourceID: channel,
			Status:   SourceQueued,
		})
	}

	created, err := s.create(ctx, job, sources)
	if err != nil {
		return Job{}, err
	}
	if !created {
		return s.GetByIdempotency(ctx, key)
	}

	return s.Get(ctx, job.ID)
}

// create сохраняет задание и его источники одной транзакцией.
func (s *Store) create(ctx context.Context, job Job, sources []JobSource) (bool, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return false, fmt.Errorf("begin create collection job: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	insertJob := jobs.INSERT(
		jobs.ID, jobs.TriggerType, jobs.RequestedBy, jobs.IdempotencyKey,
		jobs.PublishedFrom, jobs.PublishedTo, jobs.MaxItemsPerSource, jobs.Status,
	).VALUES(job.ID, job.Trigger, job.RequestedBy, job.IdempotencyKey,
		job.PublishedFrom, job.PublishedTo, job.MaxItemsPerSource, string(job.Status))
	_, err = execStmt(ctx, tx, insertJob)
	if err != nil {
		var pgErr *pgconn.PgError
		if errors.As(err, &pgErr) && pgErr.Code == "23505" {
			return false, nil
		}

		return false, fmt.Errorf("insert collection job: %w", err)
	}

	for _, source := range sources {
		insertSource := jobSources.INSERT(
			jobSources.ID, jobSources.JobID, jobSources.SourceKind, jobSources.SourceID, jobSources.SourceURL, jobSources.Status,
		).VALUES(source.ID, source.JobID, source.Kind, source.SourceID, source.URL, string(source.Status))
		if _, err := execStmt(ctx, tx, insertSource); err != nil {
			return false, fmt.Errorf("insert collection job source: %w", err)
		}
	}
	if err := tx.Commit(ctx); err != nil {
		return false, fmt.Errorf("commit collection job: %w", err)
	}

	return true, nil
}

// Claim атомарно арендует следующее задание worker'у.
func (s *Store) Claim(ctx context.Context, owner string, lease time.Duration) (*Job, error) {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return nil, fmt.Errorf("begin claim collection job: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	lock := jet.SELECT(jet.Func("pg_try_advisory_xact_lock",
		jet.Func("hashtext", jet.String("task-hunter/collection-claim"))))
	var claimLock bool
	if lockErr := queryRow(ctx, tx, lock).Scan(&claimLock); lockErr != nil {
		return nil, fmt.Errorf("lock collection job claim: %w", lockErr)
	}
	if !claimLock {
		return nil, nil
	}

	var id uuid.UUID
	if scanErr := queryRow(ctx, tx, claimableJob()).Scan(&id); scanErr != nil {
		if errors.Is(scanErr, pgx.ErrNoRows) {
			return nil, nil
		}

		return nil, fmt.Errorf("select collection job for claim: %w", scanErr)
	}
	token := owner + "/" + uuid.NewString()
	claim := jobs.UPDATE(jobs.Status, jobs.LeaseOwner, jobs.LeaseExpiresAt, jobs.StartedAt, jobs.UpdatedAt).
		SET(sqlRunning, token, leaseExpiration(lease), jet.COALESCE(jobs.StartedAt, jet.NOW()), jet.NOW()).
		WHERE(jobs.ID.EQ(jet.UUID(id)))
	if _, claimErr := execStmt(ctx, tx, claim); claimErr != nil {
		return nil, fmt.Errorf("claim collection job: %w", claimErr)
	}
	if commitErr := tx.Commit(ctx); commitErr != nil {
		return nil, fmt.Errorf("commit collection job claim: %w", commitErr)
	}
	job, err := s.Get(ctx, id)
	if err != nil {
		return nil, err
	}

	job.LeaseToken = token

	return &job, nil
}

// RenewLease продлевает аренду только текущему владельцу активного задания.
func (s *Store) RenewLease(ctx context.Context, id uuid.UUID, owner string, lease time.Duration) error {
	return s.withLease(ctx, Job{
		ID:         id,
		LeaseToken: owner,
	}, func(tx pgx.Tx) error {
		renew := jobs.UPDATE(jobs.LeaseExpiresAt, jobs.UpdatedAt).
			SET(leaseExpiration(lease), jet.NOW()).
			WHERE(jobs.ID.EQ(jet.UUID(id)))
		_, err := execStmt(ctx, tx, renew)
		if err != nil {
			return fmt.Errorf("renew collection job lease: %w", err)
		}

		return nil
	})
}

// RequeueFailed возвращает полностью неуспешный bootstrap в очередь после устранения причины.
func (s *Store) RequeueFailed(ctx context.Context, id uuid.UUID) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin requeue collection job: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck

	requeueSources := jobSources.UPDATE(jobSources.Status, jobSources.CollectedTotal, jobSources.ImportedTotal,
		jobSources.DuplicatesTotal, jobSources.InvalidTotal, jobSources.ErrorMessage, jobSources.UpdatedAt).
		SET(sqlQueued, 0, 0, 0, 0, "", jet.NOW()).
		WHERE(jobSources.JobID.EQ(jet.UUID(id)).AND(jobSources.Status.EQ(sqlFailed)))
	if _, sourceErr := execStmt(ctx, tx, requeueSources); sourceErr != nil {
		return fmt.Errorf("requeue failed collection sources: %w", sourceErr)
	}

	requeue := jobs.UPDATE(jobs.Status, jobs.CollectedTotal, jobs.ImportedTotal, jobs.DuplicatesTotal,
		jobs.InvalidTotal, jobs.ErrorCount, jobs.ErrorMessage, jobs.LeaseOwner, jobs.LeaseExpiresAt,
		jobs.StartedAt, jobs.FinishedAt, jobs.UpdatedAt).
		SET(sqlQueued, 0, 0, 0, 0, 0, "", jet.NULL, jet.NULL, jet.NULL, jet.NULL, jet.NOW()).
		WHERE(jobs.ID.EQ(jet.UUID(id)).AND(jobs.Status.EQ(sqlFailed)))
	tag, err := execStmt(ctx, tx, requeue)
	if err != nil {
		return fmt.Errorf("requeue failed collection job: %w", err)
	}

	if tag.RowsAffected() == 0 {
		return fmt.Errorf("collection job is not failed")
	}

	if err := tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit requeue collection job: %w", err)
	}

	return nil
}

// Get возвращает задание вместе с источниками.
func (s *Store) Get(ctx context.Context, id uuid.UUID) (Job, error) {
	stmt := selectJobs().WHERE(jobs.ID.EQ(jet.UUID(id)))
	job, err := scanJob(queryRow(ctx, s.db, stmt))
	if err != nil {
		return Job{}, fmt.Errorf("get collection job: %w", err)
	}

	sources, err := s.listSources(ctx, id)
	if err != nil {
		return Job{}, err
	}
	job.Sources = sources

	return job, nil
}

// GetByIdempotency возвращает ранее созданное задание.
func (s *Store) GetByIdempotency(ctx context.Context, key uuid.UUID) (Job, error) {
	var id uuid.UUID
	stmt := jobs.SELECT(jobs.ID).WHERE(jobs.IdempotencyKey.EQ(jet.UUID(key)))
	if err := queryRow(ctx, s.db, stmt).Scan(&id); err != nil {
		return Job{}, fmt.Errorf("get collection job by idempotency: %w", err)
	}

	return s.Get(ctx, id)
}

// List возвращает журнал заданий; unreadOnly ограничивает уведомления инициатора.
func (s *Store) List(ctx context.Context, actorID uuid.UUID, unreadOnly bool, limit, offset int) ([]Job, error) {
	// Jet убирает отрицательный LIMIT. Параметр FETCH сохраняет ошибку PostgreSQL.
	stmt := selectJobs().ORDER_BY(jobs.CreatedAt.DESC(), jobs.ID.DESC()).
		OFFSET(int64(offset)).FETCH_FIRST(jet.Int(int64(limit))).ROWS_ONLY()
	if unreadOnly {
		stmt = stmt.WHERE(jobs.RequestedBy.EQ(jet.UUID(actorID)).
			AND(jobs.TriggerType.EQ(sqlManual)).
			AND(jobs.Status.IN(sqlSucceeded, sqlPartial, sqlFailed)).
			AND(jobs.NotificationAcknowledgedAt.IS_NULL()))
	}

	rows, err := queryRows(ctx, s.db, stmt)
	if err != nil {
		return nil, fmt.Errorf("list collection jobs: %w", err)
	}
	defer rows.Close()

	items := make([]Job, 0)
	for rows.Next() {
		job, scanErr := scanJob(rows)
		if scanErr != nil {
			return nil, fmt.Errorf("scan collection job: %w", scanErr)
		}
		items = append(items, job)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate collection jobs: %w", err)
	}

	return items, nil
}

// withLease сериализует запись с повторным Claim на строке задания.
// Проверка внутри той же транзакции не позволяет старому worker пройти TOCTOU.
func (s *Store) withLease(ctx context.Context, job Job, write func(pgx.Tx) error) error {
	tx, err := s.db.Begin(ctx)
	if err != nil {
		return fmt.Errorf("begin leased write: %w", err)
	}
	defer tx.Rollback(ctx) //nolint:errcheck
	var id uuid.UUID
	lock := jobs.SELECT(jobs.ID).
		WHERE(jobs.ID.EQ(jet.UUID(job.ID)).AND(jobs.Status.EQ(sqlRunning)).
			AND(jobs.LeaseOwner.EQ(jet.String(job.LeaseToken)))).
		FOR(jet.UPDATE())
	err = queryRow(ctx, tx, lock).Scan(&id)
	if errors.Is(err, pgx.ErrNoRows) {
		return ErrLeaseLost
	}
	if err != nil {
		return fmt.Errorf("lock leased job: %w", err)
	}
	// Время проверяется после захвата блокировки: ожидание lock могло исчерпать lease.
	var live bool
	check := jobs.SELECT(jobs.LeaseExpiresAt.GT(clockTimestamp())).
		WHERE(jobs.ID.EQ(jet.UUID(job.ID)))
	if err = queryRow(ctx, tx, check).Scan(&live); err != nil {
		return fmt.Errorf("check lease expiry: %w", err)
	}
	if !live {
		return ErrLeaseLost
	}
	if err = write(tx); err != nil {
		return err
	}
	if err = tx.Commit(ctx); err != nil {
		return fmt.Errorf("commit leased write: %w", err)
	}

	return nil
}

// StartSource переводит источник в running только в текущей попытке задания.
func (s *Store) StartSource(ctx context.Context, job Job, id uuid.UUID) error {
	return s.withLease(ctx, job, func(tx pgx.Tx) error {
		start := jobSources.UPDATE(jobSources.Status, jobSources.UpdatedAt).
			SET(sqlRunning, jet.NOW()).
			WHERE(jobSources.ID.EQ(jet.UUID(id)).AND(jobSources.JobID.EQ(jet.UUID(job.ID))))
		tag, err := execStmt(ctx, tx, start)
		if err != nil {
			return fmt.Errorf("start collection source: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("collection source not found in job")
		}

		return nil
	})
}

// FinishSource сохраняет результат попытки. Снимок нужен только источнику, который ещё в очереди.
func (s *Store) FinishSource(ctx context.Context, job Job, source JobSource) error {
	return s.withLease(ctx, job, func(tx pgx.Tx) error {
		delivery := jet.NULL
		if source.Status == SourceQueued {
			delivery = jobSources.DeliverySnapshot
		}
		finish := jobSources.UPDATE(jobSources.Status, jobSources.CollectedTotal, jobSources.ImportedTotal,
			jobSources.DuplicatesTotal, jobSources.InvalidTotal, jobSources.ErrorMessage, jobSources.UpdatedAt, jobSources.DeliverySnapshot).
			SET(string(source.Status), source.CollectedTotal, source.ImportedTotal,
				source.DuplicatesTotal, source.InvalidTotal, source.ErrorMessage, jet.NOW(), delivery).
			WHERE(jobSources.ID.EQ(jet.UUID(source.ID)).AND(jobSources.JobID.EQ(jet.UUID(job.ID))))
		tag, err := execStmt(ctx, tx, finish)
		if err != nil {
			return fmt.Errorf("finish collection source: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("collection source not found in job")
		}

		return nil
	})
}

// FinishJob агрегирует результаты, не позволяя старой попытке завершить новую.
func (s *Store) FinishJob(ctx context.Context, job Job) error {
	return s.withLease(ctx, job, func(tx pgx.Tx) error {
		_, err := execStmt(ctx, tx, finishJobStmt(job.ID))
		if err != nil {
			return fmt.Errorf("finish collection job: %w", err)
		}

		return nil
	})
}

// Acknowledge помечает terminal notification прочитанным только владельцем.
func (s *Store) Acknowledge(ctx context.Context, id, actorID uuid.UUID) error {
	acknowledge := jobs.UPDATE(jobs.NotificationAcknowledgedAt, jobs.UpdatedAt).
		SET(jet.NOW(), jet.NOW()).
		WHERE(jobs.ID.EQ(jet.UUID(id)).AND(jobs.RequestedBy.EQ(jet.UUID(actorID))).
			AND(jobs.Status.IN(sqlSucceeded, sqlPartial, sqlFailed)))
	tag, err := execStmt(ctx, s.db, acknowledge)
	if err != nil {
		return fmt.Errorf("acknowledge collection job: %w", err)
	}

	if tag.RowsAffected() == 0 {
		return fmt.Errorf("collection job not found or is not terminal")
	}

	return nil
}

// GetCheckpoint возвращает persisted Telegram checkpoint.
func (s *Store) GetCheckpoint(ctx context.Context, sourceID string) (*Checkpoint, error) {
	var checkpoint Checkpoint
	stmt := checkpoints.SELECT(checkpoints.SourceID, checkpoints.LastMessageID, checkpoints.LastPublishedAt).
		WHERE(checkpoints.SourceID.EQ(jet.String(sourceID)))
	err := queryRow(ctx, s.db, stmt).Scan(&checkpoint.SourceID, &checkpoint.LastMessageID, &checkpoint.LastPublishedAt)

	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("get collection checkpoint: %w", err)
	}

	return &checkpoint, nil
}

// UpsertCheckpoint продвигает checkpoint только вперёд и только текущей попыткой.
func (s *Store) UpsertCheckpoint(ctx context.Context, job Job, checkpoint Checkpoint) error {
	return s.withLease(ctx, job, func(tx pgx.Tx) error {
		upsert := checkpoints.INSERT(checkpoints.SourceID, checkpoints.LastMessageID, checkpoints.LastPublishedAt).
			VALUES(checkpoint.SourceID, jet.Int64(checkpoint.LastMessageID), checkpoint.LastPublishedAt).
			ON_CONFLICT(checkpoints.SourceID).DO_UPDATE(jet.SET(
			checkpoints.LastMessageID.SET(checkpoints.EXCLUDED.LastMessageID),
			checkpoints.LastPublishedAt.SET(checkpoints.EXCLUDED.LastPublishedAt),
			checkpoints.UpdatedAt.SET(jet.NOW()),
		).WHERE(checkpoints.LastMessageID.LT(checkpoints.EXCLUDED.LastMessageID)))
		_, err := execStmt(ctx, tx, upsert)
		if err != nil {
			return fmt.Errorf("upsert collection checkpoint: %w", err)
		}

		return nil
	})
}

// listSources возвращает источники задания в стабильном порядке.
func (s *Store) listSources(ctx context.Context, jobID uuid.UUID) ([]JobSource, error) {
	stmt := jobSources.SELECT(
		jobSources.ID, jobSources.JobID, jobSources.SourceKind, jobSources.SourceID, jobSources.SourceURL,
		jobSources.Status, jobSources.CollectedTotal, jobSources.ImportedTotal, jobSources.DuplicatesTotal,
		jobSources.InvalidTotal, jobSources.ErrorMessage,
	).WHERE(jobSources.JobID.EQ(jet.UUID(jobID))).
		ORDER_BY(jobSources.CreatedAt.ASC(), jobSources.ID.ASC())
	rows, err := queryRows(ctx, s.db, stmt)
	if err != nil {
		return nil, fmt.Errorf("list collection job sources: %w", err)
	}
	defer rows.Close()

	items := make([]JobSource, 0)
	for rows.Next() {
		var item JobSource
		if err := rows.Scan(&item.ID, &item.JobID, &item.Kind, &item.SourceID, &item.URL, &item.Status, &item.CollectedTotal, &item.ImportedTotal, &item.DuplicatesTotal, &item.InvalidTotal, &item.ErrorMessage); err != nil {
			return nil, fmt.Errorf("scan collection job source: %w", err)
		}
		items = append(items, item)
	}

	if err := rows.Err(); err != nil {
		return nil, fmt.Errorf("iterate collection job sources: %w", err)
	}

	return items, nil
}

// scanJob считывает основную строку задания.
func scanJob(row interface{ Scan(...any) error }) (Job, error) {
	var job Job
	err := row.Scan(&job.ID, &job.Trigger, &job.RequestedBy, &job.IdempotencyKey, &job.PublishedFrom, &job.PublishedTo,
		&job.MaxItemsPerSource, &job.Status, &job.CollectedTotal, &job.ImportedTotal, &job.DuplicatesTotal,
		&job.InvalidTotal, &job.ErrorCount, &job.ErrorMessage, &job.NotificationAcknowledged,
		&job.StartedAt, &job.FinishedAt, &job.CreatedAt, &job.UpdatedAt)

	return job, err
}

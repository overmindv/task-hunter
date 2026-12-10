package collection

import (
	"context"
	"time"

	jet "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"

	"github.com/overmindv/task-hunter/internal/adapter/postgres/generated/table"
)

var (
	jobs        = table.CollectionJobs.FromSchema("")
	jobSources  = table.CollectionJobSources.FromSchema("")
	checkpoints = table.CollectionCheckpoints.FromSchema("")

	// Литералы позволяют PostgreSQL использовать частичные индексы и при generic plan.
	sqlManual    = jet.RawString("'manual'")
	sqlQueued    = jet.RawString("'queued'")
	sqlRunning   = jet.RawString("'running'")
	sqlSucceeded = jet.RawString("'succeeded'")
	sqlPartial   = jet.RawString("'partial'")
	sqlFailed    = jet.RawString("'failed'")
)

// collectionQuerier объединяет методы пула pgx и транзакции.
type collectionQuerier interface {
	Exec(context.Context, string, ...any) (pgconn.CommandTag, error)
	Query(context.Context, string, ...any) (pgx.Rows, error)
	QueryRow(context.Context, string, ...any) pgx.Row
}

func execStmt(ctx context.Context, db collectionQuerier, stmt jet.Statement) (pgconn.CommandTag, error) {
	query, args := stmt.Sql()

	return db.Exec(ctx, query, args...)
}

func queryRows(ctx context.Context, db collectionQuerier, stmt jet.Statement) (pgx.Rows, error) {
	query, args := stmt.Sql()

	return db.Query(ctx, query, args...)
}

func queryRow(ctx context.Context, db collectionQuerier, stmt jet.Statement) pgx.Row {
	query, args := stmt.Sql()

	return db.QueryRow(ctx, query, args...)
}

func selectJobs() jet.SelectStatement {
	return jobs.SELECT(
		jobs.ID, jobs.TriggerType, jobs.RequestedBy, jobs.IdempotencyKey,
		jobs.PublishedFrom, jobs.PublishedTo, jobs.MaxItemsPerSource, jobs.Status,
		jobs.CollectedTotal, jobs.ImportedTotal, jobs.DuplicatesTotal, jobs.InvalidTotal,
		jobs.ErrorCount, jobs.ErrorMessage, jobs.NotificationAcknowledgedAt.IS_NOT_NULL(),
		jobs.StartedAt, jobs.FinishedAt, jobs.CreatedAt, jobs.UpdatedAt,
	)
}

func claimableJob() jet.SelectStatement {
	active := jobs.AS("active")
	hasActive := jet.EXISTS(active.SELECT(jet.Int32(1)).
		WHERE(active.Status.EQ(sqlRunning).AND(active.LeaseExpiresAt.GT_EQ(jet.NOW()))))

	ready := jobs.LeaseExpiresAt.IS_NULL().OR(jobs.LeaseExpiresAt.LT(jet.NOW()))

	expired := jobs.Status.EQ(sqlRunning).AND(jobs.LeaseExpiresAt.LT(jet.NOW()))

	return jobs.SELECT(jobs.ID).
		WHERE(jet.NOT(hasActive).AND(expired.OR(jobs.Status.EQ(sqlQueued).AND(ready)))).
		ORDER_BY(jobs.CreatedAt.ASC(), jobs.ID.ASC()).
		LIMIT(1).FOR(jet.UPDATE().SKIP_LOCKED())
}

func clockTimestamp() jet.TimestampzExpression {
	return jet.TimestampzExp(jet.Func("clock_timestamp"))
}

func leaseExpiration(lease time.Duration) jet.TimestampzExpression {
	// Jet не поддерживает именованные аргументы make_interval.
	return jet.RawTimestampz(
		"clock_timestamp() + make_interval(secs => :seconds)",
		jet.RawArgs{":seconds": lease.Seconds()},
	)
}

func finishJobStmt(id uuid.UUID) jet.UpdateStatement {
	collected := jet.IntegerColumn("collected")
	imported := jet.IntegerColumn("imported")
	duplicates := jet.IntegerColumn("duplicates")
	invalid := jet.IntegerColumn("invalid")
	failures := jet.IntegerColumn("failures")
	successes := jet.IntegerColumn("successes")

	total := func(column jet.ColumnInteger) jet.Expression {
		return jet.COALESCE(jet.SUM(column), jet.Int(0))
	}
	summary := jobSources.SELECT(
		jobSources.JobID,
		total(jobSources.CollectedTotal).AS(collected.Name()),
		total(jobSources.ImportedTotal).AS(imported.Name()),
		total(jobSources.DuplicatesTotal).AS(duplicates.Name()),
		total(jobSources.InvalidTotal).AS(invalid.Name()),
		jet.COUNT(jet.CASE().WHEN(jobSources.Status.EQ(sqlFailed)).THEN(jet.Int32(1))).AS(failures.Name()),
		jet.COUNT(jet.CASE().WHEN(jobSources.Status.IN(sqlSucceeded, jet.String(string(SourceTruncated)))).
			THEN(jet.Int32(1))).AS(successes.Name()),
	).WHERE(jobSources.JobID.EQ(jet.UUID(id))).
		GROUP_BY(jobSources.JobID).
		AsTable("source_summary")

	errorCount := failures.From(summary)
	status := jet.CASE().
		WHEN(errorCount.EQ(jet.Int(0))).THEN(sqlSucceeded).
		WHEN(successes.From(summary).EQ(jet.Int(0))).THEN(sqlFailed).
		ELSE(sqlPartial)
	message := jet.CASE().WHEN(errorCount.GT(jet.Int(0))).
		THEN(jet.String("часть источников завершилась с ошибкой")).
		ELSE(jet.String(""))

	return jobs.UPDATE(jobs.CollectedTotal, jobs.ImportedTotal, jobs.DuplicatesTotal, jobs.InvalidTotal, jobs.ErrorCount,
		jobs.Status, jobs.ErrorMessage, jobs.LeaseOwner, jobs.LeaseExpiresAt, jobs.FinishedAt, jobs.UpdatedAt).
		SET(collected.From(summary), imported.From(summary), duplicates.From(summary), invalid.From(summary), errorCount,
			status, message, jet.NULL, jet.NULL, jet.NOW(), jet.NOW()).
		FROM(summary).
		WHERE(jobs.ID.EQ(jobSources.JobID.From(summary)))
}

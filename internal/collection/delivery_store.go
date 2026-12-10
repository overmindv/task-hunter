package collection

import (
	"context"
	"encoding/json"
	"fmt"
	"time"

	jet "github.com/go-jet/jet/v2/postgres"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
)

func (s *Store) loadDelivery(ctx context.Context, job Job, sourceID uuid.UUID) (*deliverySnapshot, error) {
	var raw []byte
	query := jobSources.SELECT(jobSources.DeliverySnapshot).
		WHERE(jobSources.ID.EQ(jet.UUID(sourceID)).AND(jobSources.JobID.EQ(jet.UUID(job.ID))))
	if err := queryRow(ctx, s.db, query).Scan(&raw); err != nil {
		return nil, fmt.Errorf("load collection delivery: %w", err)
	}
	if raw == nil {
		return nil, nil
	}

	var snapshot deliverySnapshot
	if err := json.Unmarshal(raw, &snapshot); err != nil {
		return nil, fmt.Errorf("decode collection delivery: %w", err)
	}

	return &snapshot, nil
}

func (s *Store) saveDelivery(ctx context.Context, job Job, sourceID uuid.UUID, snapshot deliverySnapshot) error {
	raw, err := json.Marshal(snapshot)
	if err != nil {
		return fmt.Errorf("encode collection delivery: %w", err)
	}

	return s.withLease(ctx, job, func(tx pgx.Tx) error {
		save := jobSources.UPDATE(jobSources.DeliverySnapshot).
			SET(jet.CAST(jet.String(string(raw))).AS("jsonb")).
			WHERE(jobSources.ID.EQ(jet.UUID(sourceID)).AND(jobSources.JobID.EQ(jet.UUID(job.ID))))
		tag, err := execStmt(ctx, tx, save)
		if err != nil {
			return fmt.Errorf("save collection delivery: %w", err)
		}
		if tag.RowsAffected() != 1 {
			return fmt.Errorf("collection source not found in job")
		}

		return nil
	})
}

// hasPendingTelegramDelivery не даёт следующему плановому сбору перескочить через сохранённый снимок.
func (s *Store) hasPendingTelegramDelivery(ctx context.Context, job Job, source JobSource) (bool, error) {
	pending := jet.SELECT(jobSources.ID).
		FROM(jobSources.INNER_JOIN(jobs, jobs.ID.EQ(jobSources.JobID))).
		WHERE(jobSources.JobID.NOT_EQ(jet.UUID(job.ID)).AND(jobs.TriggerType.NOT_EQ(jet.String(triggerManual))).
			AND(jobSources.SourceKind.EQ(jet.String(sourceTelegram))).AND(jobSources.SourceID.EQ(jet.String(source.SourceID))).
			AND(jobSources.DeliverySnapshot.IS_NOT_NULL()))
	var exists bool
	if err := queryRow(ctx, s.db, jet.SELECT(jet.EXISTS(pending))).Scan(&exists); err != nil {
		return false, fmt.Errorf("check outstanding Telegram delivery: %w", err)
	}

	return exists, nil
}

// requeueDelivery использует срок аренды queued-задания как время следующей попытки.
func (s *Store) requeueDelivery(ctx context.Context, job Job, delay time.Duration) error {
	return s.withLease(ctx, job, func(tx pgx.Tx) error {
		update := jobs.UPDATE(jobs.Status, jobs.LeaseOwner, jobs.LeaseExpiresAt, jobs.UpdatedAt).
			SET(sqlQueued, jet.NULL, leaseExpiration(delay), jet.NOW()).WHERE(jobs.ID.EQ(jet.UUID(job.ID)))
		if _, err := execStmt(ctx, tx, update); err != nil {
			return fmt.Errorf("reschedule collection delivery: %w", err)
		}

		return nil
	})
}

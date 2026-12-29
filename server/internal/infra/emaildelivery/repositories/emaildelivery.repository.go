package repositories

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/emaildelivery/models"
	emaildeliverydb "github.com/Rahmannugar/macro-terminal/server/internal/infra/emaildelivery/repositories/generated"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"
)

type Repository struct {
	pool    *pgxpool.Pool
	queries *emaildeliverydb.Queries
}

func NewRepository(pool *pgxpool.Pool) *Repository {
	return &Repository{pool: pool, queries: emaildeliverydb.New(pool)}
}

func (repository *Repository) ReclaimStaleJobs(ctx context.Context) (int64, error) {
	reclaimed, err := repository.queries.ReclaimStaleEmailJobs(ctx, joblease.RecoveryGrace.Seconds())
	if err != nil {
		return 0, fmt.Errorf("reclaim stale email jobs: %w", err)
	}
	if reclaimed > 0 {
		telemetry.Transition(ctx, "email_delivery", "reclaimed", reclaimed)
	}
	return reclaimed, nil
}

func (repository *Repository) ClaimBatch(ctx context.Context, limit int32, timeout time.Duration) ([]models.ClaimedJob, error) {
	attemptID := uuid.New()
	rows, err := repository.queries.ClaimEmailBatch(ctx, emaildeliverydb.ClaimEmailBatchParams{
		ClaimID: attemptID, BatchLimit: limit, LeaseSeconds: joblease.LeaseDuration.Seconds(), TimeoutSeconds: timeout.Seconds(),
	})
	if err != nil {
		return nil, fmt.Errorf("claim email batch: %w", err)
	}
	claimed := make([]models.ClaimedJob, 0, len(rows))
	for _, row := range rows {
		telemetry.Claimed(ctx, "email_delivery", row.WaitSeconds)
		claimed = append(claimed, models.ClaimedJob{
			ID:         row.ID,
			AttemptID:  attemptID,
			DeliveryID: row.DeliveryID,
			Attempts:   row.Attempts,
		})
	}
	return claimed, nil
}

func (repository *Repository) Heartbeat(ctx context.Context, work models.ClaimedJob) error {
	rows, err := repository.queries.HeartbeatEmailClaim(ctx, emaildeliverydb.HeartbeatEmailClaimParams{
		ID: work.ID, ClaimID: work.AttemptID, LeaseSeconds: joblease.LeaseDuration.Seconds(),
	})
	if err != nil {
		return fmt.Errorf("heartbeat email claim: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	return nil
}

func (repository *Repository) Delivery(ctx context.Context, id uuid.UUID) (models.Delivery, error) {
	row, err := repository.queries.GetEmailDelivery(ctx, id)
	if err != nil {
		if errors.Is(err, pgx.ErrNoRows) {
			return models.Delivery{}, err
		}
		return models.Delivery{}, fmt.Errorf("load email delivery: %w", err)
	}
	return models.Delivery{
		ID:         row.ID,
		Template:   row.Template,
		Nonce:      row.PayloadNonce,
		Ciphertext: row.EncryptedPayload,
		ExpiresAt:  row.ExpiresAt.Time,
		Status:     row.Status,
	}, nil
}

func (repository *Repository) Complete(ctx context.Context, work models.ClaimedJob) error {
	status, err := complete(ctx, repository.queries, work)
	return recordResult(ctx, work, status, err)
}

func complete(ctx context.Context, queries *emaildeliverydb.Queries, work models.ClaimedJob) (string, error) {
	return queries.CompleteEmailJob(ctx, emaildeliverydb.CompleteEmailJobParams{ID: work.ID, ClaimID: work.AttemptID})
}

func (repository *Repository) CommitDelivered(ctx context.Context, work models.ClaimedJob, providerID string) error {
	var messageID *string
	if providerID != "" {
		messageID = &providerID
	}
	return repository.finish(ctx, work, complete, func(queries *emaildeliverydb.Queries, _ string) error {
		_, err := queries.MarkEmailDeliveryDelivered(ctx, emaildeliverydb.MarkEmailDeliveryDeliveredParams{ID: work.DeliveryID, ProviderMessageID: messageID})
		return err
	})
}

func (repository *Repository) Fail(ctx context.Context, work models.ClaimedJob, maxAttempts int32, cause string, retryAfterSeconds float64) error {
	return repository.finish(ctx, work, func(ctx context.Context, queries *emaildeliverydb.Queries, work models.ClaimedJob) (string, error) {
		return queries.FailEmailJob(ctx, emaildeliverydb.FailEmailJobParams{
			ID: work.ID, ClaimID: work.AttemptID, MaxAttempts: maxAttempts, LastError: &cause, RetryAfterSecs: retryAfterSeconds,
		})
	}, func(queries *emaildeliverydb.Queries, status string) error {
		if status == "failed" {
			return markTerminal(ctx, queries, work.DeliveryID, "failed", cause)
		}
		return queries.NoteEmailDeliveryError(ctx, emaildeliverydb.NoteEmailDeliveryErrorParams{ID: work.DeliveryID, LastError: &cause})
	})
}

func (repository *Repository) FailPermanently(ctx context.Context, work models.ClaimedJob, deliveryStatus, cause string) error {
	return repository.finish(ctx, work, func(ctx context.Context, queries *emaildeliverydb.Queries, work models.ClaimedJob) (string, error) {
		return queries.FailEmailJobPermanently(ctx, emaildeliverydb.FailEmailJobPermanentlyParams{ID: work.ID, ClaimID: work.AttemptID, LastError: &cause})
	}, func(queries *emaildeliverydb.Queries, _ string) error {
		return markTerminal(ctx, queries, work.DeliveryID, deliveryStatus, cause)
	})
}

func markTerminal(ctx context.Context, queries *emaildeliverydb.Queries, id uuid.UUID, status, cause string) error {
	_, err := queries.MarkEmailDeliveryTerminal(ctx, emaildeliverydb.MarkEmailDeliveryTerminalParams{ID: id, Status: status, LastError: &cause})
	return err
}

func (repository *Repository) finish(
	ctx context.Context,
	work models.ClaimedJob,
	transition func(context.Context, *emaildeliverydb.Queries, models.ClaimedJob) (string, error),
	updateDelivery func(*emaildeliverydb.Queries, string) error,
) error {
	var status string
	err := pgx.BeginFunc(ctx, repository.pool, func(tx pgx.Tx) error {
		queries := repository.queries.WithTx(tx)
		var err error
		status, err = transition(ctx, queries, work)
		if err != nil {
			if errors.Is(err, pgx.ErrNoRows) {
				return joblease.ErrLost
			}
			return err
		}
		return updateDelivery(queries, status)
	})
	return recordResult(ctx, work, status, err)
}

func recordResult(ctx context.Context, work models.ClaimedJob, status string, err error) error {
	if errors.Is(err, pgx.ErrNoRows) {
		return joblease.ErrLost
	}
	if err != nil {
		return fmt.Errorf("checkpoint email delivery: %w", err)
	}
	telemetry.JobResult(ctx, "email_delivery", status, work.ID)
	return nil
}

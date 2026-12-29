package repositories

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/retention"
	retentiondb "github.com/Rahmannugar/macro-terminal/server/internal/retention/repositories/generated"
	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func (repository *Repository) ClaimRetentionStep(
	ctx context.Context, kind retention.Kind, now, cutoff, dueBefore time.Time, startNow bool, timeout time.Duration,
) (retention.Claim, bool, error) {
	attemptID := uuid.New()
	row, err := repository.queries.ClaimRetentionStep(ctx, retentiondb.ClaimRetentionStepParams{
		Kind: string(kind), AttemptID: attemptID, StartNow: startNow,
		StartedAt:        pgtype.Timestamptz{Time: now, Valid: true},
		Cutoff:           pgtype.Timestamptz{Time: cutoff, Valid: true},
		DueBefore:        pgtype.Timestamptz{Time: dueBefore, Valid: true},
		LeaseDuration:    retentionInterval(joblease.LeaseDuration),
		ExecutionTimeout: retentionInterval(timeout),
		GracePeriod:      retentionInterval(joblease.RecoveryGrace),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return retention.Claim{}, false, nil
	}
	if err != nil {
		return retention.Claim{}, false, fmt.Errorf("claim retention step: %w", err)
	}
	return retention.Claim{Kind: kind, AttemptID: attemptID, Cutoff: row.Cutoff.Time, Reclaimed: row.Reclaimed}, true, nil
}

func (repository *Repository) RenewRetentionStep(ctx context.Context, claim retention.Claim) error {
	rows, err := repository.queries.RenewRetentionStep(ctx, retentiondb.RenewRetentionStepParams{
		Kind: string(claim.Kind), AttemptID: claim.AttemptID, LeaseDuration: retentionInterval(joblease.LeaseDuration),
	})
	if err != nil {
		return fmt.Errorf("renew retention step: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	return nil
}

func (repository *Repository) CompleteRetentionStep(ctx context.Context, claim retention.Claim, ids []uuid.UUID) (int64, error) {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin retention step: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	queries := repository.queries.WithTx(tx)
	cutoff := pgtype.Timestamptz{Time: claim.Cutoff, Valid: true}
	var count int64
	switch claim.Kind {
	case retention.Articles:
		if len(ids) > 0 {
			var current []uuid.UUID
			current, err = queries.LockStillExpiredArticles(ctx, retentiondb.LockStillExpiredArticlesParams{
				Ids: ids, Cutoff: cutoff,
			})
			if err == nil {
				err = deleteArticles(ctx, queries, current)
				count = int64(len(current))
			}
		}
	case retention.DoneOutbox:
		count, err = queries.PurgeDoneOutboxRows(ctx, cutoff)
	case retention.FailedOutbox:
		count, err = queries.PurgeFailedOutboxRows(ctx, cutoff)
	case retention.ReadNotifications:
		count, err = queries.PurgeReadNotifications(ctx, cutoff)
	default:
		return 0, fmt.Errorf("unknown retention step %q", claim.Kind)
	}
	if err != nil {
		return 0, fmt.Errorf("apply retention step: %w", err)
	}
	rows, err := queries.CompleteRetentionStep(ctx, retentiondb.CompleteRetentionStepParams{
		Kind: string(claim.Kind), AttemptID: claim.AttemptID, Finished: len(ids) == 0,
	})
	if err != nil {
		return 0, fmt.Errorf("complete retention step: %w", err)
	}
	if rows == 0 {
		return 0, joblease.ErrLost
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit retention step: %w", err)
	}
	return count, nil
}

func retentionInterval(duration time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: duration.Microseconds(), Valid: true}
}

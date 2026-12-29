package market

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/market/models"
	marketdb "github.com/Rahmannugar/macro-terminal/server/internal/market/repositories/generated"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgtype"
)

func (repository *CandleRepository) ClaimBackfillWindow(ctx context.Context, claim models.BackfillClaim, timeout time.Duration) (bool, error) {
	rows, err := repository.queries.ClaimBackfillWindow(ctx, marketdb.ClaimBackfillWindowParams{
		ConfigurationID:  claim.ConfigurationID,
		EntityPairID:     claim.EntityPairID,
		Timeframe:        claim.Timeframe,
		WindowFrom:       pgtype.Timestamptz{Time: claim.Window.From, Valid: true},
		WindowTo:         pgtype.Timestamptz{Time: claim.Window.To, Valid: true},
		AttemptID:        claim.AttemptID,
		LeaseDuration:    backfillInterval(joblease.LeaseDuration),
		ExecutionTimeout: backfillInterval(timeout),
		GracePeriod:      backfillInterval(joblease.RecoveryGrace),
	})
	if err != nil {
		return false, fmt.Errorf("claim backfill window: %w", err)
	}
	return rows > 0, nil
}

func (repository *CandleRepository) RecoverBackfillWindow(ctx context.Context, claim models.BackfillClaim, timeout time.Duration) (models.TimeWindow, bool, error) {
	row, err := repository.queries.RecoverBackfillWindow(ctx, marketdb.RecoverBackfillWindowParams{
		ConfigurationID:  claim.ConfigurationID,
		EntityPairID:     claim.EntityPairID,
		Timeframe:        claim.Timeframe,
		AttemptID:        claim.AttemptID,
		LeaseDuration:    backfillInterval(joblease.LeaseDuration),
		ExecutionTimeout: backfillInterval(timeout),
		GracePeriod:      backfillInterval(joblease.RecoveryGrace),
	})
	if errors.Is(err, pgx.ErrNoRows) {
		return models.TimeWindow{}, false, nil
	}
	if err != nil {
		return models.TimeWindow{}, false, fmt.Errorf("recover backfill window: %w", err)
	}
	return models.TimeWindow{From: row.WindowFrom.Time, To: row.WindowTo.Time}, true, nil
}

func (repository *CandleRepository) RenewBackfillWindow(ctx context.Context, claim models.BackfillClaim) error {
	rows, err := repository.queries.RenewBackfillWindow(ctx, marketdb.RenewBackfillWindowParams{
		ConfigurationID: claim.ConfigurationID,
		AttemptID:       claim.AttemptID,
		LeaseDuration:   backfillInterval(joblease.LeaseDuration),
	})
	if err != nil {
		return fmt.Errorf("renew backfill window: %w", err)
	}
	if rows == 0 {
		return joblease.ErrLost
	}
	return nil
}

// CompleteBackfillWindow commits the result and removes the claim together.
// An empty result is recorded only when the provider successfully answered.
func (repository *CandleRepository) CompleteBackfillWindow(
	ctx context.Context, claim models.BackfillClaim, candles []models.PersistCandle, emptyWindow *models.TimeWindow,
) (int64, error) {
	tx, err := repository.pool.Begin(ctx)
	if err != nil {
		return 0, fmt.Errorf("begin backfill completion: %w", err)
	}
	defer func() { _ = tx.Rollback(context.WithoutCancel(ctx)) }()

	count, err := repository.UpsertCandlesInTx(ctx, tx, candles)
	if err != nil {
		return 0, err
	}
	queries := repository.queries.WithTx(tx)
	if emptyWindow != nil {
		if err := recordBackfillCheck(ctx, queries, claim.EntityPairID, claim.Timeframe, *emptyWindow); err != nil {
			return 0, err
		}
	}
	rows, err := queries.CompleteBackfillWindow(ctx, marketdb.CompleteBackfillWindowParams{
		ConfigurationID: claim.ConfigurationID,
		AttemptID:       claim.AttemptID,
	})
	if err != nil {
		return 0, fmt.Errorf("complete backfill window: %w", err)
	}
	if rows == 0 {
		return 0, joblease.ErrLost
	}
	if err := tx.Commit(ctx); err != nil {
		return 0, fmt.Errorf("commit backfill window: %w", err)
	}
	return count, nil
}

func backfillInterval(duration time.Duration) pgtype.Interval {
	return pgtype.Interval{Microseconds: duration.Microseconds(), Valid: true}
}

package market

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/market/models"
	marketdb "github.com/Rahmannugar/macro-terminal/server/internal/market/repositories/generated"
	"github.com/google/uuid"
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

	queries := repository.queries.WithTx(tx)
	var count int64
	if emptyWindow != nil || len(candles) > 0 {
		window := claim.Window
		if emptyWindow != nil {
			window = *emptyWindow
		}
		params := marketdb.CountWindowBarsParams{Pair: claim.EntityPairID, Frame: claim.Timeframe, StartAt: pgtype.Timestamptz{Time: window.From, Valid: true}, EndAt: pgtype.Timestamptz{Time: window.To, Valid: true}}
		before, err := queries.CountWindowBars(ctx, params)
		if err != nil {
			return 0, fmt.Errorf("count existing candles: %w", err)
		}
		if _, err = repository.UpsertCandlesInTx(ctx, tx, candles); err != nil {
			return 0, err
		}
		after, err := queries.CountWindowBars(ctx, params)
		if err != nil {
			return 0, fmt.Errorf("count recovered candles: %w", err)
		}
		count = after - before
		if count <= 0 {
			err = queries.DelayGap(ctx, marketdb.DelayGapParams(params))
		} else {
			err = queries.ForgetGap(ctx, marketdb.ForgetGapParams(params))
		}
		if err != nil {
			return 0, fmt.Errorf("record candle progress: %w", err)
		}
	}
	if !claim.SnapshotStart.IsZero() {
		if err := queries.SaveBiquoteFloor(ctx, marketdb.SaveBiquoteFloorParams{ConfigurationID: claim.ConfigurationID, FirstBar: pgtype.Timestamptz{Time: claim.SnapshotStart, Valid: true}}); err != nil {
			return 0, fmt.Errorf("save Biquote history start: %w", err)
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

func (repository *CandleRepository) BiquoteFloor(ctx context.Context, claim models.BackfillClaim, offset int32) (time.Time, error) {
	row, err := repository.queries.BiquoteFloor(ctx, marketdb.BiquoteFloorParams{Pair: claim.EntityPairID, Config: claim.ConfigurationID, Frame: claim.Timeframe, BarOffset: offset})
	if err != nil {
		return time.Time{}, fmt.Errorf("read Biquote history start: %w", err)
	}
	return row.Time, nil
}

func (repository *CandleRepository) ObserveBiquote(ctx context.Context, observed time.Time, closed map[uuid.UUID]time.Time, open []uuid.UUID) error {
	params := marketdb.ObserveBiquoteParams{Observed: pgtype.Timestamptz{Time: observed, Valid: true}, OpenPairs: open}
	for id, quote := range closed {
		params.Pairs = append(params.Pairs, id)
		params.Quotes = append(params.Quotes, pgtype.Timestamptz{Time: quote, Valid: true})
	}
	if err := repository.queries.ObserveBiquote(ctx, params); err != nil {
		return fmt.Errorf("record Biquote observations: %w", err)
	}
	return nil
}

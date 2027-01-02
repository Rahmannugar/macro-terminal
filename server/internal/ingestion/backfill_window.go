package ingestion

import (
	"context"
	"errors"
	"fmt"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/common/ids"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/joblease"
	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	marketmodels "github.com/Rahmannugar/macro-terminal/server/internal/market/models"
	"github.com/Rahmannugar/macro-terminal/server/internal/normalization"
	"github.com/Rahmannugar/macro-terminal/server/internal/sources/models"
)

func (job *BackfillJob) runWindow(
	ctx context.Context, configuration models.SourceConfigurationWithSource, metadata *candleMetadata,
	claim marketmodels.BackfillClaim, horizon marketmodels.TimeWindow, interval time.Duration, reclaimed bool, stats *backfillStats,
) bool {
	const stage = "market_backfill"
	started := time.Now()
	telemetry.Transition(ctx, stage, "claimed", 1)
	if reclaimed {
		telemetry.Transition(ctx, stage, "reclaimed", 1)
	}

	// A recovered window may straddle the start of today's configured lookback.
	bounds := marketmodels.TimeWindow{
		From: laterTime(claim.Window.From, horizon.From),
		To:   earlierTime(claim.Window.To, horizon.To),
	}
	var completed, reconciled bool
	withinHorizon := bounds.From.Before(bounds.To)
	var fetchErr error
	var filled int64
	var result backfillResult
	err := joblease.Run(ctx, job.timeout, func(ctx context.Context) error {
		return job.candles.RenewBackfillWindow(ctx, claim)
	}, func(ctx context.Context) error {
		var due bool
		if withinHorizon {
			var err error
			bounds, due, err = job.uncoveredWindow(ctx, claim, bounds, interval)
			if err != nil {
				return err
			}
		}
		if due {
			result, fetchErr = job.fetchBackfillWindow(ctx, configuration, metadata, claim, bounds)
		}
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var emptyWindow *marketmodels.TimeWindow
		claim.SnapshotStart = result.snapshotStart
		if due && fetchErr == nil && len(result.candles) == 0 {
			emptyWindow = &bounds
		}
		var err error
		if due {
			claim.Window = bounds
		}
		filled, err = job.candles.CompleteBackfillWindow(ctx, claim, result.candles, emptyWindow)
		completed = err == nil
		reconciled = completed && !due
		return err
	})
	telemetry.Processed(ctx, stage, started, 1)
	switch {
	case !completed:
		job.logWindowError(ctx, configuration, claim, "interrupted", err)
		telemetry.Transition(ctx, stage, "interrupted", 1)
		return false
	case fetchErr != nil:
		// Release an ordinary failure for the next gap scan.
		if errors.Is(fetchErr, ErrCircuitOpen) || errors.Is(fetchErr, ErrSecretMissing) {
			job.logger.WarnContext(ctx, "Backfill window skipped",
				"event", "ingestion.backfill.skipped",
				"operation", "ingestion.backfill",
				"source", configuration.SourceName,
				"pair_symbol", metadata.PairSymbol,
				"circuit_open", errors.Is(fetchErr, ErrCircuitOpen),
				"missing_secret", errors.Is(fetchErr, ErrSecretMissing),
			)
			telemetry.Transition(ctx, stage, "skipped", 1)
		} else {
			job.logWindowError(ctx, configuration, claim, "fetch_failed", fetchErr)
			telemetry.Transition(ctx, stage, "failed", 1)
		}
		return false
	case !withinHorizon:
		telemetry.Transition(ctx, stage, "obsolete", 1)
		return true
	case reconciled:
		telemetry.Transition(ctx, stage, "reconciled", 1)
		telemetry.Transition(ctx, stage, "done", 1)
		return true
	}
	telemetry.Transition(ctx, stage, "done", 1)
	stats.windows++
	stats.candles += filled
	if filled == 0 {
		telemetry.Transition(ctx, stage, "no_progress", 1)
		job.logger.InfoContext(ctx, "Candle window returned no new timestamps", "event", "ingestion.backfill.no_progress", "pair_symbol", metadata.PairSymbol, "timeframe", metadata.Timeframe, "returned", len(result.candles))
	} else {
		telemetry.Transition(ctx, stage, "recovered", filled)
	}
	if len(result.candles) == 0 {
		stats.empty++
		job.logger.InfoContext(ctx, "Backfill window empty",
			"event", "ingestion.backfill.empty",
			"operation", "ingestion.backfill",
			"source", configuration.SourceName,
			"pair_symbol", metadata.PairSymbol,
			"timeframe", metadata.Timeframe,
			"window_from", bounds.From,
			"window_to", bounds.To,
		)
	} else {
		job.logger.InfoContext(ctx, "Backfilled candles",
			"event", "ingestion.backfill.persisted",
			"operation", "ingestion.backfill",
			"source", configuration.SourceName,
			"pair_symbol", metadata.PairSymbol,
			"timeframe", metadata.Timeframe,
			"provider", metadata.Provider,
			"candles", filled,
			"malformed", result.malformed,
			"window_from", bounds.From,
			"window_to", bounds.To,
			"attempts", result.attempts,
			"status_code", result.status,
			"duration_ms", time.Since(started).Milliseconds(),
		)
	}
	return true
}

func (job *BackfillJob) logWindowError(ctx context.Context, configuration models.SourceConfigurationWithSource, claim marketmodels.BackfillClaim, reason string, err error) {
	if ctx.Err() != nil {
		return
	}
	job.logger.ErrorContext(ctx, "Backfill window failed",
		"event", "ingestion.backfill.failed",
		"operation", "ingestion.backfill",
		"reason", reason,
		"source", configuration.SourceName,
		"configuration_id", claim.ConfigurationID,
		"pair_id", claim.EntityPairID,
		"timeframe", claim.Timeframe,
		"window_from", claim.Window.From,
		"window_to", claim.Window.To,
		"error", err,
	)
}

type backfillResult struct {
	snapshotStart               time.Time
	candles                     []marketmodels.PersistCandle
	malformed, attempts, status int
}

func (job *BackfillJob) fetchBackfillWindow(
	ctx context.Context, configuration models.SourceConfigurationWithSource, metadata *candleMetadata,
	claim marketmodels.BackfillClaim, window marketmodels.TimeWindow,
) (backfillResult, error) {
	from := window.From
	if claim.Snapshot {
		from = time.Time{}
	}
	windowed, err := windowedConfiguration(configuration, metadata.Provider, from, window.To)
	if err != nil {
		return backfillResult{}, fmt.Errorf("configure backfill request: %w", err)
	}
	result, err := job.fetcher.Fetch(ctx, windowed)
	if err != nil {
		return backfillResult{}, fmt.Errorf("fetch backfill request: %w", err)
	}
	batch, err := normalization.Candles(metadata.Provider, result.Body)
	if err != nil {
		return backfillResult{}, fmt.Errorf("parse backfill response: %w", err)
	}

	if batch.Malformed > 0 {
		return backfillResult{}, ErrMalformed
	}
	now := job.now()
	var first time.Time
	entries := make([]marketmodels.PersistCandle, 0, len(batch.Candles))
	for _, candle := range batch.Candles {
		if claim.Snapshot && candle.Timestamp.Before(now) && (first.IsZero() || candle.Timestamp.Before(first)) {
			first = candle.Timestamp
		}
		if candle.Timestamp.Before(window.From) || !candle.Timestamp.Before(window.To) {
			continue
		}
		id, err := ids.New()
		if err != nil {
			return backfillResult{}, fmt.Errorf("generate backfill candle ID: %w", err)
		}
		entries = append(entries, marketmodels.PersistCandle{
			ID: id, SourceID: configuration.SourceID, EntityPairID: claim.EntityPairID,
			Timeframe: metadata.Timeframe, Timestamp: candle.Timestamp,
			Open: candle.Open, High: candle.High, Low: candle.Low, Close: candle.Close,
		})
	}
	return backfillResult{
		snapshotStart: first, candles: entries, malformed: batch.Malformed, attempts: result.Attempts, status: result.StatusCode,
	}, nil
}

func earlierTime(a, b time.Time) time.Time {
	if a.Before(b) {
		return a
	}
	return b
}

func laterTime(a, b time.Time) time.Time {
	if a.After(b) {
		return a
	}
	return b
}

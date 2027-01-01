package main

import (
	"context"
	_ "embed"
	"log/slog"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
	"github.com/jackc/pgx/v5/pgxpool"
)

//go:embed queues.sql
var queueSnapshot string

//go:embed unqueued.sql
var missingSnapshot string

type queuePressure struct {
	high int64
	slow bool
	set  func(bool)
}

func (p *queuePressure) update(ctx context.Context, logger *slog.Logger, peak int64) {
	slow := peak >= p.high || (p.slow && peak > p.high/2)
	if slow == p.slow {
		return
	}
	p.slow = slow
	p.set(slow)
	logger.InfoContext(ctx, "Article polling cadence changed", "event", "worker.backpressure", "slow", slow, "backlog", peak, "threshold", p.high)
}
func monitorQueues(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, pressure *queuePressure) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		sample, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := sampleQueues(sample, pool, logger, pressure)
		cancel()
		if err != nil && ctx.Err() == nil {
			logger.ErrorContext(ctx, "Queue measurement unavailable", "event", "worker.queue_unavailable", "error", err)
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func sampleQueues(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger, pressure *queuePressure) error {
	depths := map[string]int64{}
	rows, err := pool.Query(ctx, queueSnapshot)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var stage string
		var ready, busy, deferred, retrying, failed int64
		var wait, age float64
		if err := rows.Scan(&stage, &ready, &busy, &deferred, &retrying, &failed, &wait, &age); err != nil {
			return err
		}
		depths[stage] = ready + busy + retrying + deferred
		for state, n := range map[string]int64{"queued": ready, "processing": busy, "deferred": deferred, "retrying": retrying, "failed": failed} {
			telemetry.QueueDepth(ctx, stage, state, n)
		}
		telemetry.QueueAge(ctx, stage, "queued", wait)
		telemetry.QueueAge(ctx, stage, "unfinished", age)
		logger.InfoContext(ctx, "Article queue snapshot", "event", "worker.queue", "stage", stage, "queued", ready, "processing", busy, "deferred", deferred, "retrying", retrying, "failed", failed, "outstanding", ready+busy+deferred+retrying, "oldest_queued_seconds", wait, "oldest_unfinished_seconds", age)
	}
	if err := rows.Err(); err != nil {
		return err
	}
	missing, err := pool.Query(ctx, missingSnapshot)
	if err != nil {
		return err
	}
	defer missing.Close()
	for missing.Next() {
		var stage string
		var count int64
		if err := missing.Scan(&stage, &count); err != nil {
			return err
		}
		depths[stage] += count
		telemetry.QueueDepth(ctx, stage, "unqueued", count)
		logger.InfoContext(ctx, "Eligible articles awaiting discovery", "event", "worker.eligible", "stage", stage, "unqueued", count)
	}
	if err := missing.Err(); err != nil {
		return err
	}
	var peak int64
	for _, n := range depths {
		peak = max(peak, n)
	}
	if pressure != nil {
		pressure.update(ctx, logger, peak)
	}
	return nil
}

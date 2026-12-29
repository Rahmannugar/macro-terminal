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

func monitorQueues(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		sample, cancel := context.WithTimeout(ctx, 10*time.Second)
		err := sampleQueues(sample, pool, logger)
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

func sampleQueues(ctx context.Context, pool *pgxpool.Pool, logger *slog.Logger) error {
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
		telemetry.QueueDepth(ctx, stage, "unqueued", count)
		logger.InfoContext(ctx, "Eligible articles awaiting discovery", "event", "worker.eligible", "stage", stage, "unqueued", count)
	}
	return missing.Err()
}

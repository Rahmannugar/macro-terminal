package telemetry

import (
	"context"
	"log/slog"
	"time"

	"github.com/google/uuid"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

var (
	queueDepth, _  = jobMeter.Int64Gauge("macro_terminal.worker.queue.jobs")
	oldest, _      = jobMeter.Float64Gauge("macro_terminal.worker.queue.oldest", metric.WithUnit("s"))
	jobMeter       = otel.Meter(instrumentationName)
	transitions, _ = jobMeter.Int64Counter("macro_terminal.worker.jobs")
	queueWait, _   = jobMeter.Float64Histogram("macro_terminal.worker.wait", metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.001, 0.01, 0.05, 0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 3600, 21600, 86400))
	execution, _   = jobMeter.Float64Histogram("macro_terminal.worker.duration", metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.001, 0.01, 0.05, 0.1, 0.5, 1, 2, 5, 10, 30, 60, 120, 300, 600, 3600, 21600, 86400))
)

func Transition(ctx context.Context, stage, event string, count int64) {
	transitions.Add(ctx, count, metric.WithAttributes(attribute.String("stage", stage), attribute.String("outcome", event)))
}
func Claimed(ctx context.Context, stage string, wait float64) {
	Transition(ctx, stage, "claimed", 1)
	queueWait.Record(ctx, wait, metric.WithAttributes(attribute.String("stage", stage)))
}
func Processed(ctx context.Context, stage string, start time.Time, count int) {
	elapsed := time.Since(start).Seconds()
	for range count {
		execution.Record(ctx, elapsed, metric.WithAttributes(attribute.String("stage", stage)))
	}
}
func JobResult(ctx context.Context, stage, status string, id uuid.UUID) {
	if status == "failed" {
		slog.ErrorContext(ctx, "Worker job permanently failed", "event", "worker.job_failed", "stage", stage, "outbox_id", id.String())
	}
	if status == "pending" {
		status = "retrying"
	}
	Transition(ctx, stage, status, 1)
}

func QueueDepth(ctx context.Context, stage, state string, count int64) {
	queueDepth.Record(ctx, count, metric.WithAttributes(attribute.String("stage", stage), attribute.String("queue_state", state)))
}

func QueueAge(ctx context.Context, stage, state string, seconds float64) {
	oldest.Record(ctx, seconds, metric.WithAttributes(attribute.String("stage", stage), attribute.String("queue_state", state)))
}

var (
	vectorLatency, _ = jobMeter.Float64Histogram("macro_terminal.vector.duration", metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.01, 0.05, 0.1, 0.25, 0.5, 1, 2, 5, 10, 15, 20, 30, 45, 60, 90, 120))
	indexingLimit, _ = jobMeter.Int64Gauge("macro_terminal.indexing.concurrency.limit")
)

func VectorDuration(ctx context.Context, operation string, elapsed time.Duration, err error) {
	vectorLatency.Record(ctx, elapsed.Seconds(), metric.WithAttributes(attribute.String("operation", operation), attribute.Bool("failed", err != nil)))
}
func IndexingLimit(ctx context.Context, n int) {
	indexingLimit.Record(ctx, int64(n))
}

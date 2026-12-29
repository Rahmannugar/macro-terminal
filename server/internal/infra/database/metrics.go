package database

import (
	"context"
	"errors"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgconn"
	"github.com/jackc/pgx/v5/pgxpool"
	"go.opentelemetry.io/otel"
	"go.opentelemetry.io/otel/attribute"
	"go.opentelemetry.io/otel/metric"
)

type startKey struct{}
type queryMetrics struct {
	duration metric.Float64Histogram
	failures metric.Int64Counter
}

func newQueryMetrics() (*queryMetrics, error) {
	meter := otel.Meter("macro-terminal/database")
	d, err := meter.Float64Histogram("macro_terminal.db.query.duration", metric.WithUnit("s"), metric.WithExplicitBucketBoundaries(0.0001, 0.001, 0.005, 0.01, 0.05, 0.1, 0.5, 1, 5, 10, 30))
	if err != nil {
		return nil, err
	}
	f, err := meter.Int64Counter("macro_terminal.db.query.errors")
	if err != nil {
		return nil, err
	}
	return &queryMetrics{d, f}, nil
}

func (*queryMetrics) TraceQueryStart(ctx context.Context, _ *pgx.Conn, _ pgx.TraceQueryStartData) context.Context {
	return context.WithValue(ctx, startKey{}, time.Now())
}
func (m *queryMetrics) TraceQueryEnd(ctx context.Context, _ *pgx.Conn, data pgx.TraceQueryEndData) {
	if t, ok := ctx.Value(startKey{}).(time.Time); ok {
		m.duration.Record(ctx, time.Since(t).Seconds())
	}
	if data.Err == nil || errors.Is(data.Err, pgx.ErrNoRows) {
		return
	}
	code := "client"
	var e *pgconn.PgError
	switch {
	case errors.As(data.Err, &e):
		code = e.Code
	case errors.Is(data.Err, context.DeadlineExceeded):
		code = "timeout"
	case errors.Is(data.Err, context.Canceled):
		code = "cancelled"
	}
	m.failures.Add(ctx, 1, metric.WithAttributes(attribute.String("db_error", code)))
}

// Sample independently of incoming traffic so a silent API still reports pool health.
func Monitor(ctx context.Context, pool *pgxpool.Pool) error {
	meter := otel.Meter("macro-terminal/database")
	health, err := meter.Int64Gauge("macro_terminal.db.reachable")
	if err != nil {
		return err
	}
	connections, err := meter.Int64Gauge("macro_terminal.db.pool.connections")
	if err != nil {
		return err
	}
	ticker := time.NewTicker(15 * time.Second)
	defer ticker.Stop()
	for {
		s := pool.Stat()
		for state, n := range map[string]int32{"busy": s.AcquiredConns(), "idle": s.IdleConns(), "limit": s.MaxConns()} {
			connections.Record(ctx, int64(n), metric.WithAttributes(attribute.String("pool_state", state)))
		}
		probe, cancel := context.WithTimeout(ctx, 3*time.Second)
		err := pool.Ping(probe)
		cancel()
		if ctx.Err() != nil {
			return ctx.Err()
		}
		var up int64
		if err == nil {
			up = 1
		}
		health.Record(ctx, up)
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

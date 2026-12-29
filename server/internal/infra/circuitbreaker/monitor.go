package circuitbreaker

import (
	"context"
	"github.com/redis/go-redis/v9"
	"strconv"
	"time"
)

// Snapshot shared circuits without acquiring a recovery probe or extending their lifetime.
func (breaker *Breaker) Monitor(ctx context.Context) error {
	ticker := time.NewTicker(time.Minute)
	defer ticker.Stop()
	for {
		sample, cancel := context.WithTimeout(ctx, 5*time.Second)
		err := breaker.snapshot(sample)
		cancel()
		if err != nil && ctx.Err() == nil {
			breaker.logger.WarnContext(ctx, "Circuit measurement unavailable", "event", "circuit.snapshot_unavailable")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-ticker.C:
		}
	}
}

func (breaker *Breaker) snapshot(ctx context.Context) error {
	var cursor uint64
	for {
		keys, next, err := breaker.client.Scan(ctx, cursor, "macro-terminal:circuit:*", 100).Result()
		if err != nil {
			return err
		}
		if len(keys) > 0 {
			pipe := breaker.client.Pipeline()
			clock := pipe.Time(ctx)
			values := make([]*redis.MapStringStringCmd, len(keys))
			for i, key := range keys {
				values[i] = pipe.HGetAll(ctx, key)
			}
			if _, err := pipe.Exec(ctx); err != nil {
				return err
			}
			for _, value := range values {
				data := value.Val()
				if data["scope"] == "" {
					continue
				}
				deadline, _ := strconv.ParseInt(data["until"], 10, 64)
				lease, _ := strconv.ParseInt(data["lease_until"], 10, 64)
				now := clock.Val().UnixMilli()
				state := "closed"
				switch {
				case lease > now:
					state = "probing"
				case deadline > now:
					state = "open"
				case deadline > 0:
					state = "probe_due"
				}
				breaker.logger.InfoContext(ctx, "Dependency circuit state", "event", "circuit.snapshot", "dependency_scope", data["scope"], "circuit_state", state, "pause_reason", data["reason"], "retry_after_seconds", float64(max(0, deadline-now))/1000)
			}
		}
		if next == 0 {
			return nil
		}
		cursor = next
	}
}

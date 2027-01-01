package joblease

import (
	"context"
	"errors"
)

// Claim only when a slot is free so no batch waits for another lease to finish.
// A short claim ends discovery for this cycle. Already running batches drain independently.
func DrainBatches[T any](
	ctx context.Context, limit, size int, parallel func() int,
	claim func(context.Context, int32) ([]T, error),
	process func(context.Context, []T, bool) error,
) (int, error) {
	if size < 1 || parallel() < 1 || limit < 1 {
		return 0, errors.New("batch limits must be positive")
	}
	done := make(chan error, min(limit, parallel()))
	var result error
	total, active := 0, 0
	for total < limit && ctx.Err() == nil {
		if active >= parallel() {
			result = errors.Join(result, <-done)
			active--
			continue
		}
		n := min(size, limit-total)
		batch, err := claim(ctx, int32(n))
		if err != nil || len(batch) == 0 {
			result = errors.Join(result, err)
			break
		}
		first := total == 0
		total += len(batch)
		active++
		go func() { done <- process(ctx, batch, first) }()
		if len(batch) < n {
			break
		}
	}
	for range active {
		result = errors.Join(result, <-done)
	}
	return total, errors.Join(result, ctx.Err())
}

package joblease

import (
	"context"
	"errors"
)

// Drain claims work for available slots and waits for started handlers before returning.
func Drain[T, R any](
	ctx context.Context,
	limit, concurrency int,
	claim func(context.Context, int32) ([]T, error),
	process func(context.Context, T) (R, error),
	accept func(R),
) (int, error) {
	concurrency = min(concurrency, limit)
	if concurrency <= 0 {
		return 0, errors.New("job claim limit and concurrency must be positive")
	}
	type result struct {
		value R
		err   error
	}
	results := make(chan result, concurrency)
	remaining, active, claimedCount := limit, 0, 0
	var firstErr error
	for remaining > 0 || active > 0 {
		if ctx.Err() != nil {
			remaining = 0
		}
		if slots := min(remaining, concurrency-active); slots > 0 {
			claimed, err := claim(ctx, int32(slots))
			if err != nil && firstErr == nil {
				firstErr = err
			}
			remaining -= len(claimed)
			if err != nil || len(claimed) < slots {
				remaining = 0
			}
			claimedCount += len(claimed)
			active += len(claimed)
			for _, work := range claimed {
				go func() {
					value, err := process(ctx, work)
					results <- result{value: value, err: err}
				}()
			}
		}
		if active == 0 {
			break
		}
		for range max(1, len(results)) {
			item := <-results
			active--
			accept(item.value)
			if firstErr == nil {
				firstErr = item.err
			}
		}
	}
	return claimedCount, errors.Join(firstErr, ctx.Err())
}

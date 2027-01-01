package joblease

import (
	"context"
	"errors"
	"sync/atomic"
	"testing"
	"time"
)

func TestConcurrentBatches(t *testing.T) {
	for _, parallel := range []int{2, 4} {
		ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
		var active, peak, finished atomic.Int32
		ready := make(chan struct{})
		failure := errors.New("one batch failed")
		count, err := DrainBatches(ctx, 43, 10, func() int { return parallel }, func(_ context.Context, n int32) ([]int, error) {
			return make([]int, n), nil
		}, func(ctx context.Context, batch []int, first bool) error {
			n := active.Add(1)
			defer active.Add(-1)
			for p := peak.Load(); p < n; p = peak.Load() {
				if peak.CompareAndSwap(p, n) {
					if int(n) == parallel {
						close(ready)
					}
					break
				}
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-ready:
			}
			finished.Add(int32(len(batch)))
			if first {
				return failure
			}
			return nil
		})
		cancel()
		if count != 43 || finished.Load() != 43 || int(peak.Load()) != parallel || !errors.Is(err, failure) {
			t.Fatalf("claimed %d completed %d peak %d err %v", count, finished.Load(), peak.Load(), err)
		}
	}
}
func TestBatchCancellationStopsClaims(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	count, err := DrainBatches(ctx, 100, 10, func() int { return 1 }, func(context.Context, int32) ([]int, error) { return make([]int, 10), nil }, func(context.Context, []int, bool) error { cancel(); return nil })
	if count != 10 || !errors.Is(err, context.Canceled) {
		t.Fatalf("count %d err %v", count, err)
	}
}

func TestBatchLimitShrinksBeforeFurtherClaims(t *testing.T) {
	var slots, finished atomic.Int32
	slots.Store(2)
	ctx, cancel := context.WithTimeout(t.Context(), 3*time.Second)
	defer cancel()
	claimed := 0
	both := make(chan struct{})
	count, err := DrainBatches(ctx, 4, 1, func() int { return int(slots.Load()) }, func(context.Context, int32) ([]int, error) {
		claimed++
		if claimed == 2 {
			close(both)
		}
		if claimed > 2 && int(finished.Load()) != claimed-1 {
			t.Error("claimed before previous batches drained")
		}
		return []int{claimed}, nil
	}, func(ctx context.Context, batch []int, _ bool) error {
		select {
		case <-both:
		case <-ctx.Done():
			return ctx.Err()
		}
		slots.Store(1)
		finished.Add(1)
		return nil
	})
	if err != nil || count != 4 || finished.Load() != 4 {
		t.Fatalf("count %d err %v", count, err)
	}
}

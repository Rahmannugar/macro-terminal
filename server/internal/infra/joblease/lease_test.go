package joblease

import (
	"context"
	"errors"
	"testing"
	"time"
)

func TestRunStopsWhenHeartbeatLosesOwnership(t *testing.T) {
	err := run(t.Context(), time.Second, time.Millisecond, func(context.Context) error {
		return ErrLost
	}, func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	})
	if !errors.Is(err, ErrLost) {
		t.Fatalf("Run = %v, want lost ownership", err)
	}
}

func TestRunEnforcesDeadlineWhileHeartbeatsSucceed(t *testing.T) {
	err := run(t.Context(), 50*time.Millisecond, time.Millisecond, func(context.Context) error {
		return nil
	}, func(ctx context.Context) error {
		<-ctx.Done()
		return nil
	})
	if !errors.Is(err, context.DeadlineExceeded) {
		t.Fatalf("Run = %v, want execution deadline", err)
	}
}

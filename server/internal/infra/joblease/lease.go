package joblease

import (
	"context"
	"errors"
	"fmt"
	"time"
)

const (
	HeartbeatInterval = 10 * time.Second
	LeaseDuration     = 30 * time.Second
	RecoveryGrace     = 15 * time.Second
)

var ErrLost = errors.New("background job claim is no longer current")

// Run stops work when the deadline expires or the heartbeat can no longer confirm ownership.
func Run(ctx context.Context, timeout time.Duration, heartbeat func(context.Context) error, work func(context.Context) error) error {
	return run(ctx, timeout, HeartbeatInterval, heartbeat, work)
}

func run(ctx context.Context, timeout, interval time.Duration, heartbeat func(context.Context) error, work func(context.Context) error) error {
	deadline, cancelDeadline := context.WithTimeout(ctx, timeout)
	defer cancelDeadline()
	ctx, cancel := context.WithCancelCause(deadline)
	defer cancel(nil)
	if err := ctx.Err(); err != nil {
		return err
	}
	done := make(chan struct{})
	go func() {
		defer close(done)
		ticker := time.NewTicker(interval)
		defer ticker.Stop()
		for {
			select {
			case <-ctx.Done():
				return
			case <-ticker.C:
				probe, stop := context.WithTimeout(ctx, interval)
				err := heartbeat(probe)
				stop()
				if err != nil {
					cancel(fmt.Errorf("renew background job claim: %w", err))
					return
				}
			}
		}
	}()
	err := work(ctx)
	cause := context.Cause(ctx)
	cancel(nil)
	<-done
	return errors.Join(err, cause)
}

package main

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

func workerTestLogger() *slog.Logger {
	return slog.New(slog.NewTextHandler(io.Discard, nil))
}

func TestWorkerTaskExitCancelsAndDrainsPeers(t *testing.T) {
	failure := errors.New("pipeline failed")
	cleanupFailure := errors.New("cleanup failed")
	for _, taskError := range []error{nil, failure, context.Canceled} {
		t.Run(fmtTaskError(taskError), func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				var peersFinished atomic.Int32
				tasks := []workerTask{{name: "failed-task", run: func(context.Context) error { return taskError }}}
				for i := 0; i < 10; i++ {
					tasks = append(tasks, workerTask{name: "peer", run: func(ctx context.Context) error {
						<-ctx.Done()
						peersFinished.Add(1)
						return cleanupFailure
					}})
				}
				err := runWorkers(context.Background(), tasks, time.Second, workerTestLogger(), &workerHealth{})
				if err == nil || !strings.Contains(err.Error(), "failed-task stopped") {
					t.Fatalf("unexpected task exit was not reported: %v", err)
				}
				if taskError != nil && !errors.Is(err, taskError) {
					t.Fatalf("original failure lost: %v", err)
				}
				if !errors.Is(err, cleanupFailure) || peersFinished.Load() != 10 {
					t.Fatalf("peers were not all drained: completed=%d error=%v", peersFinished.Load(), err)
				}
			})
		})
	}
}

func fmtTaskError(err error) string {
	if err == nil {
		return "unexpected_success"
	}
	return err.Error()
}

func TestWorkerSignalWaitsForEveryTask(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		defer cancel()
		var finished atomic.Int32
		var tasks []workerTask
		for i := 0; i < 11; i++ {
			delay := 10 * time.Millisecond
			if i == 10 {
				delay = 50 * time.Millisecond
			}
			tasks = append(tasks, workerTask{name: "task", run: func(ctx context.Context) error {
				<-ctx.Done()
				time.Sleep(delay)
				finished.Add(1)
				return ctx.Err()
			}})
		}
		result := make(chan error, 1)
		go func() { result <- runWorkers(ctx, tasks, time.Second, workerTestLogger(), &workerHealth{}) }()
		synctest.Wait()
		cancel()
		if err := <-result; err != nil {
			t.Fatalf("normal shutdown failed: %v", err)
		}
		if finished.Load() != 11 {
			t.Fatalf("returned before all tasks completed: %d", finished.Load())
		}
	})
}

func TestWorkerShutdownDeadlinePreservesFailure(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		failure := errors.New("pipeline failed")
		release := make(chan struct{})
		tasks := []workerTask{
			{name: "failed-task", run: func(context.Context) error { return failure }},
			{name: "stuck-task", run: func(context.Context) error { <-release; return nil }},
		}
		err := runWorkers(context.Background(), tasks, time.Second, workerTestLogger(), &workerHealth{})
		close(release)
		synctest.Wait()
		if !errors.Is(err, failure) || !strings.Contains(err.Error(), "shutdown timed out") {
			t.Fatalf("deadline lost original failure: %v", err)
		}
	})
}

func TestWorkerDoesNotStartTasksAfterCancellation(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		var started atomic.Bool
		tasks := []workerTask{{name: "task", run: func(context.Context) error {
			started.Store(true)
			return nil
		}}}
		if err := runWorkers(ctx, tasks, time.Second, workerTestLogger(), &workerHealth{}); err != nil {
			t.Fatalf("canceled startup failed: %v", err)
		}
		synctest.Wait()
		if started.Load() {
			t.Fatal("started work after cancellation")
		}
	})
}

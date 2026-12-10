package main

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"time"
)

type workerTask struct {
	name string
	run  func(context.Context) error
}

type workerResult struct {
	name string
	err  error
}

func runWorkers(ctx context.Context, tasks []workerTask, timeout time.Duration, logger *slog.Logger, state *workerHealth) error {
	if ctx.Err() != nil || len(tasks) == 0 {
		return nil
	}
	workerContext, stopWorkers := context.WithCancel(ctx)
	defer stopWorkers()
	// A late completion must not block after the shutdown deadline has elapsed.
	results := make(chan workerResult, len(tasks))
	for _, task := range tasks {
		go func(task workerTask) {
			results <- workerResult{name: task.name, err: task.run(workerContext)}
		}(task)
	}
	state.running.Store(true)
	defer state.running.Store(false)
	logger.Info("worker started", "jobs", len(tasks))

	var runError error
	completed := 0
	select {
	case <-ctx.Done():
	case result := <-results:
		completed++
		if ctx.Err() == nil {
			if result.err == nil {
				runError = fmt.Errorf("%s stopped unexpectedly", result.name)
			} else {
				runError = fmt.Errorf("%s stopped: %w", result.name, result.err)
			}
		} else if result.err != nil && !errors.Is(result.err, context.Canceled) {
			runError = fmt.Errorf("%s stopped: %w", result.name, result.err)
		}
	}
	state.running.Store(false)
	logger.Info("worker shutdown started")
	stopWorkers()

	shutdownTimer := time.NewTimer(timeout)
	defer shutdownTimer.Stop()
	for completed < len(tasks) {
		select {
		case result := <-results:
			completed++
			if result.err != nil && !errors.Is(result.err, context.Canceled) {
				runError = errors.Join(runError, fmt.Errorf("%s stopped: %w", result.name, result.err))
			}
		case <-shutdownTimer.C:
			return errors.Join(runError, fmt.Errorf("worker shutdown timed out after %s", timeout))
		}
	}
	logger.Info("worker shutdown completed")
	return runError
}

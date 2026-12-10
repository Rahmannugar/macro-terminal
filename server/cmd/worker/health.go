package main

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/http"
	"sync/atomic"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/health"
)

const workerReadinessTimeout = 2 * time.Second

type workerHealth struct {
	running atomic.Bool
}

func (state *workerHealth) handler(ctx context.Context, database health.Database) http.Handler {
	mux := http.NewServeMux()
	mux.HandleFunc("GET /health/live", func(w http.ResponseWriter, _ *http.Request) {
		writeWorkerHealth(w, http.StatusOK, "ok")
	})
	mux.HandleFunc("GET /health/ready", func(w http.ResponseWriter, request *http.Request) {
		if !state.running.Load() || ctx.Err() != nil {
			writeWorkerHealth(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		checkContext, cancel := context.WithTimeout(request.Context(), workerReadinessTimeout)
		defer cancel()
		stopCheck := context.AfterFunc(ctx, cancel)
		defer stopCheck()
		// Shutdown or a task failure may begin while PostgreSQL is responding.
		if err := database.Ping(checkContext); err != nil || checkContext.Err() != nil || !state.running.Load() || ctx.Err() != nil {
			writeWorkerHealth(w, http.StatusServiceUnavailable, "unavailable")
			return
		}
		writeWorkerHealth(w, http.StatusOK, "ok")
	})
	return mux
}

func writeWorkerHealth(w http.ResponseWriter, code int, status string) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(code)
	_ = json.NewEncoder(w).Encode(struct {
		Status string `json:"status"`
	}{Status: status})
}

func serveWorker(ctx context.Context, address string, tasks []workerTask, database health.Database, timeout time.Duration, logger *slog.Logger) error {
	if ctx.Err() != nil {
		return nil
	}
	// Bind before starting jobs so an unavailable health port cannot leave work running.
	var listenConfig net.ListenConfig
	listener, err := listenConfig.Listen(ctx, "tcp", address)
	if err != nil {
		return fmt.Errorf("listen for worker health: %w", err)
	}
	workerContext, stop := context.WithCancel(ctx)
	defer stop()
	state := &workerHealth{}
	server := &http.Server{
		Handler:           state.handler(workerContext, database),
		ReadHeaderTimeout: 5 * time.Second,
		ReadTimeout:       5 * time.Second,
		WriteTimeout:      5 * time.Second,
		IdleTimeout:       30 * time.Second,
	}
	serverErrors := make(chan error, 1)
	go func() {
		err := server.Serve(listener)
		if errors.Is(err, http.ErrServerClosed) {
			err = nil
		} else {
			stop()
		}
		serverErrors <- err
	}()
	logger.Info("worker health listening", "address", listener.Addr().String())
	runError := runWorkers(workerContext, tasks, timeout, logger, state)
	stop()
	shutdownContext, cancelShutdown := context.WithTimeout(context.Background(), timeout)
	defer cancelShutdown()
	if err := server.Shutdown(shutdownContext); err != nil {
		runError = errors.Join(runError, fmt.Errorf("shutdown worker health: %w", err))
		if err := server.Close(); err != nil {
			runError = errors.Join(runError, fmt.Errorf("close worker health: %w", err))
		}
	}
	if err := <-serverErrors; err != nil {
		runError = errors.Join(runError, fmt.Errorf("serve worker health: %w", err))
	}
	return runError
}

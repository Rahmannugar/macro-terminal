package main

import (
	"context"
	"errors"
	"net/http"
	"net/http/httptest"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"
)

type workerDatabaseCheck func(context.Context) error

func (check workerDatabaseCheck) Ping(ctx context.Context) error { return check(ctx) }

func assertWorkerHealth(t *testing.T, handler http.Handler, path string, status int) {
	t.Helper()
	response := httptest.NewRecorder()
	handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
	if response.Code != status {
		t.Fatalf("%s: expected status %d, got %d", path, status, response.Code)
	}
}

func TestWorkerReadinessTracksSupervisorAndDatabase(t *testing.T) {
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	state := &workerHealth{}
	var pingCount int
	var databaseError error
	handler := state.handler(ctx, workerDatabaseCheck(func(context.Context) error {
		pingCount++
		return databaseError
	}))
	assertWorkerHealth(t, handler, "/health/ready", http.StatusServiceUnavailable)
	assertWorkerHealth(t, handler, "/health/live", http.StatusOK)
	if pingCount != 0 {
		t.Fatal("inactive supervisor or liveness probed PostgreSQL")
	}
	state.running.Store(true)
	assertWorkerHealth(t, handler, "/health/ready", http.StatusOK)
	databaseError = errors.New("private database failure")
	assertWorkerHealth(t, handler, "/health/ready", http.StatusServiceUnavailable)
	assertWorkerHealth(t, handler, "/health/live", http.StatusOK)
	databaseError = nil
	assertWorkerHealth(t, handler, "/health/ready", http.StatusOK)
	cancel()
	assertWorkerHealth(t, handler, "/health/ready", http.StatusServiceUnavailable)
	if pingCount != 3 {
		t.Fatalf("unexpected dependency checks: %d", pingCount)
	}
}

func TestWorkerReadinessRejectsShutdownDuringPing(t *testing.T) {
	for _, cause := range []string{"cancellation", "task-exit", "request-cancellation"} {
		t.Run(cause, func(t *testing.T) {
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			requestContext, cancelRequest := context.WithCancel(t.Context())
			defer cancelRequest()
			state := &workerHealth{}
			state.running.Store(true)
			handler := state.handler(ctx, workerDatabaseCheck(func(context.Context) error {
				switch cause {
				case "cancellation":
					cancel()
				case "task-exit":
					state.running.Store(false)
				case "request-cancellation":
					cancelRequest()
				}
				return nil
			}))
			response := httptest.NewRecorder()
			request := httptest.NewRequestWithContext(requestContext, http.MethodGet, "/health/ready", nil)
			handler.ServeHTTP(response, request)
			if response.Code != http.StatusServiceUnavailable {
				t.Fatalf("readiness succeeded during %s: %d", cause, response.Code)
			}
		})
	}
}

func TestWorkerReadinessBoundsAndCancelsPing(t *testing.T) {
	for _, shutdown := range []bool{false, true} {
		t.Run(map[bool]string{false: "deadline", true: "shutdown"}[shutdown], func(t *testing.T) {
			synctest.Test(t, func(t *testing.T) {
				ctx, cancel := context.WithCancel(t.Context())
				defer cancel()
				state := &workerHealth{}
				state.running.Store(true)
				var pingContext context.Context
				handler := state.handler(ctx, workerDatabaseCheck(func(ctx context.Context) error {
					pingContext = ctx
					<-ctx.Done()
					return ctx.Err()
				}))
				response := httptest.NewRecorder()
				done := make(chan struct{})
				go func() {
					handler.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/health/ready", nil))
					close(done)
				}()
				synctest.Wait()
				start := time.Now()
				if shutdown {
					cancel()
				} else {
					time.Sleep(workerReadinessTimeout)
				}
				<-done
				wantError := context.DeadlineExceeded
				if shutdown {
					wantError = context.Canceled
					if time.Since(start) != 0 {
						t.Fatal("shutdown waited for the readiness deadline")
					}
				}
				if response.Code != http.StatusServiceUnavailable || !errors.Is(pingContext.Err(), wantError) {
					t.Fatalf("unbounded ping: code=%d error=%v", response.Code, pingContext.Err())
				}
			})
		})
	}
}

func TestWorkerHealthBindFailureDoesNotStartJobs(t *testing.T) {
	address := "127.0.0.1:65536"
	var started atomic.Bool
	tasks := []workerTask{{name: "must-not-start", run: func(context.Context) error {
		started.Store(true)
		return nil
	}}}
	database := workerDatabaseCheck(func(context.Context) error { return nil })
	err := serveWorker(t.Context(), address, tasks, database, time.Second, workerTestLogger())
	if err == nil || !strings.Contains(err.Error(), "listen for worker health") || started.Load() {
		t.Fatalf("bind failure started work or lost failure: started=%v error=%v", started.Load(), err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if err := serveWorker(ctx, address, tasks, database, time.Second, workerTestLogger()); err != nil || started.Load() {
		t.Fatalf("canceled startup attempted to bind or start jobs: %v", err)
	}
}

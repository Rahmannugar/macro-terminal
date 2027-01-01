package indexing

import (
	"context"
	"sync"
	"time"

	"github.com/Rahmannugar/macro-terminal/server/internal/infra/telemetry"
)

// The worker owns its limit. A change affects future claims only.
type admission struct {
	mu      sync.Mutex
	slots   int
	average time.Duration
	samples int
	changed time.Time
}

func (a *admission) limit(maximum int) int {
	a.mu.Lock()
	defer a.mu.Unlock()
	return min(max(1, a.slots), maximum)
}

func (a *admission) observe(now time.Time, elapsed, timeout time.Duration, failed, full bool, maximum int) (int, bool) {
	a.mu.Lock()
	defer a.mu.Unlock()
	slots := min(max(1, a.slots), maximum)
	next := slots
	// Partial batches have different costs and must not trigger an increase.
	if full {
		if a.samples == 0 {
			a.average = elapsed
		} else {
			a.average = (3*a.average + elapsed) / 4
		}
		a.samples++
	}
	if failed || elapsed >= timeout/2 || (a.samples >= 2 && a.average >= timeout/3) {
		next = max(1, slots/2)
		a.samples = 0
		a.changed = now
	} else if full && a.samples >= 3 && a.average <= timeout/6 && now.Sub(a.changed) >= 30*time.Second {
		next = min(maximum, slots+1)
	}
	if next != slots {
		a.samples = 0
		a.changed = now
	}
	a.slots = next
	return next, next != slots
}

func (job *Job) observeInference(ctx context.Context, elapsed time.Duration, failed, full bool) {
	slots, changed := job.admission.observe(time.Now(), elapsed, job.Limits.IndexingTimeout, failed, full, job.Limits.IndexingParallel)
	telemetry.IndexingLimit(ctx, slots)
	if changed {
		job.logger.InfoContext(ctx, "Indexing concurrency changed", "event", "indexing.concurrency", "limit", slots, "inference_ms", elapsed.Milliseconds(), "failed", failed)
	}
}

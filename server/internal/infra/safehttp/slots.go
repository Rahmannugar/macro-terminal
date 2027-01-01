package safehttp

import (
	"context"
	"sync"
)

// DestinationSlots bounds concurrent calls per destination. Keys live only
// while callers are waiting or sending, including for private webhook URLs.
type DestinationSlots struct {
	mu     sync.Mutex
	active map[string]*slots
}
type slots struct {
	tokens chan struct{}
	users  int
}

func (d *DestinationSlots) Acquire(ctx context.Context, key string, limit int) (func(), error) {
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	d.mu.Lock()
	if d.active == nil {
		d.active = make(map[string]*slots)
	}
	s := d.active[key]
	if s == nil {
		s = &slots{tokens: make(chan struct{}, limit)}
		d.active[key] = s
	}
	s.users++
	d.mu.Unlock()
	leave := func() {
		d.mu.Lock()
		defer d.mu.Unlock()
		s.users--
		if s.users == 0 {
			delete(d.active, key)
		}
	}
	select {
	case <-ctx.Done():
		leave()
		return nil, ctx.Err()
	case s.tokens <- struct{}{}:
		return func() { <-s.tokens; leave() }, nil
	}
}

package safehttp

import (
	"context"
	"errors"
	"testing"
)

func TestDestinationSlots(t *testing.T) {
	var d DestinationSlots
	take := func(key string) func() {
		release, err := d.Acquire(t.Context(), key, 2)
		if err != nil {
			t.Fatal(err)
		}
		return release
	}
	first, second := take("a"), take("a")
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := d.Acquire(ctx, "a", 2); !errors.Is(err, context.Canceled) {
		t.Fatal(err)
	}
	take("b")()
	first()
	take("a")()
	second()
	if len(d.active) > 0 {
		t.Fatal("unused keys retained")
	}
}

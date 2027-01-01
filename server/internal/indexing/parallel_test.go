package indexing

import (
	"testing"
	"time"
)

func TestAdaptiveIndexing(t *testing.T) {
	var a admission
	now := time.Unix(100, 0)
	check := func(elapsed time.Duration, failed, full bool, want int) {
		t.Helper()
		got, _ := a.observe(now, elapsed, 120*time.Second, failed, full, 4)
		if got != want || a.limit(4) != want {
			t.Fatalf("limit %d, want %d", got, want)
		}
	}
	if a.limit(4) != 1 {
		t.Fatal("expected a single initial batch")
	}
	for range 6 {
		check(time.Second, false, false, 1)
	}
	for target := 2; target <= 4; target++ {
		now = now.Add(31 * time.Second)
		check(10*time.Second, false, true, target-1)
		check(10*time.Second, false, true, target-1)
		check(10*time.Second, false, true, target)
	}
	check(50*time.Second, false, true, 4)
	check(45*time.Second, false, true, 2)
	for range 4 {
		check(time.Second, false, true, 2)
	}
	check(time.Second, true, false, 1)
	check(time.Minute, false, true, 1)
	now = now.Add(31 * time.Second)
	for range 3 {
		if n, _ := a.observe(now, time.Second, time.Minute, false, true, 1); n != 1 {
			t.Fatal("exceeded configured ceiling")
		}
	}
}

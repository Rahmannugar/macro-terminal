package main

import (
	"log/slog"
	"slices"
	"testing"
)

func TestPressureOnlyChangesAtWatermarks(t *testing.T) {
	var changes []bool
	p := queuePressure{high: 1000, set: func(b bool) { changes = append(changes, b) }}
	for _, n := range []int64{999, 1000, 1050, 900, 501, 500, 501, 999} {
		p.update(t.Context(), slog.Default(), n)
	}
	if !slices.Equal(changes, []bool{true, false}) {
		t.Fatal(changes)
	}
}

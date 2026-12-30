package trace

import (
	"testing"
	"time"
)

// Use a product only after bounding both factors. This also exercises
// native int inputs before they are narrowed for the reverse task RPC.
func FuzzReverseShape(f *testing.F) {
	f.Add(1, 0, int64(time.Hour))
	f.Add(1000, 65000, int64(time.Hour/1000))
	f.Add(3, 64, int64(time.Hour/3)+1)
	f.Add(-1, 1, int64(1))
	f.Fuzz(func(t *testing.T, cycles, size int, ns int64) {
		want := cycles >= 1 && cycles <= 1000 && size >= 0 && size <= 65000 && ns >= 1 && ns <= int64(time.Hour) && int64(cycles)*ns <= int64(time.Hour)
		if ValidReverseShape(cycles, size, time.Duration(ns)) != want {
			t.Fatalf("cycles=%d size=%d interval=%dns want %v", cycles, size, ns, want)
		}
	})
}

func TestReverseShapeBoundaries(t *testing.T) {
	for _, tc := range []struct {
		cycles, size int
		interval     time.Duration
		valid        bool
	}{
		{1, 0, 1, true}, {1, 65000, time.Hour, true}, {1000, 1, time.Hour / 1000, true},
		{0, 1, 1, false}, {1001, 1, 1, false}, {2, -1, 1, false}, {2, 65001, 1, false},
		{1, 0, 0, false}, {2, 1, time.Hour/2 + 1, false},
	} {
		if ValidReverseShape(tc.cycles, tc.size, tc.interval) != tc.valid {
			t.Errorf("shape %+v", tc)
		}
	}
}

package controller

import (
	"testing"
	"time"
)

// Exercise the controller's wire conversion with the in-memory dispatcher.
func FuzzReverseTask(f *testing.F) {
	f.Add(1, 0, int64(time.Hour), "gateway")
	f.Add(1000, 65000, int64(time.Hour/1000), "anchor")
	f.Add(1001, 65001, int64(-1), "peer")
	f.Fuzz(func(t *testing.T, cycles, size int, ns int64, kind string) {
		if len(kind) > 64 {
			t.Skip()
		}
		ts := newTraceServer(t, nil)
		rep := testTraceReport("r1", "n1", kind, time.Unix(1, 0))
		rep.Size, rep.Cycles, rep.Interval = size, cycles, time.Duration(ns)
		if _, err := ts.srv.ReportTrace(from("10.0.0.1:4000"), traceRequest(t, "n1/agent-1", &rep)); err != nil {
			t.Fatal(err)
		}
		want := (kind == "gateway" || kind == "anchor") && size >= 0 && size <= 65000 && cycles >= 1 && cycles <= 1000 && ns >= 1 && ns <= int64(time.Hour) && ns*int64(cycles) <= int64(time.Hour)
		if !want {
			if len(ts.dispatch) != 0 {
				t.Fatal("unexpected reverse dispatch")
			}
			return
		}
		if len(ts.dispatch) != 1 {
			t.Fatalf("got %d tasks", len(ts.dispatch))
		}
		spec := ts.dispatch[0].spec
		if int64(spec.GetCycles()) != int64(cycles) || int64(spec.GetSize()) != int64(size) || spec.GetIntervalNs() != ns || spec.GetReverseOf() != rep.ID {
			t.Fatalf("changed task shape: %v", spec)
		}
	})
}

//go:build e2e

package e2e

import (
	"encoding/json"
	"math"
	"testing"
	"time"
)

// Keep the exact scrape times for offline replay. The compressed series
// omit unchanged samples, so they cannot prove uninterrupted coverage.
func recoverySamples(s rawSeries, restored time.Time) rawSeries {
	out := rawSeries{Labels: s.Labels}
	for _, p := range s.Points {
		if p.T.Before(restored.Add(-15*time.Second)) || p.T.After(restored.Add(4*time.Minute)) {
			continue
		}
		if math.IsNaN(p.V) || math.IsInf(p.V, 0) {
			// A stale series cannot establish recovery. Keep the invalid
			// value in the normal trace, never encode NaN in the replay.
			return rawSeries{Labels: s.Labels}
		}
		out.Points = append(out.Points, p)
	}
	return out
}

// overloadOnPhase can explain an otherwise late recovery only on the stand's
// default Prometheus 15s overload-1 run. Incomplete evidence leaves it late.
func (o *observer) overloadOnPhase(node string, restored, resolved time.Time) bool {
	const scrape = 15 * time.Second
	const step = 30 * time.Second
	const fast = time.Minute
	if o.overloadCPU == nil || o.engine.Name != "prometheus" || o.engine.Resolution != scrape || node == "" || !resolved.After(restored) {
		return false
	}
	// A 30s CPU delta may straddle the restore. The next must be clean.
	// Follow every gauge from the last pre-restore scrape through the first
	// post-resolution scrape. A different hot gauge or a rebound is not a tail.
	var lastHot, first time.Time
	var pod, instance string
	for metric, threshold := range map[string]float64{
		"kconmon_ng_agent_sched_latency_p99_seconds": 0.1,
		"kconmon_ng_agent_cpu_throttled_ratio":       0.5,
		"kconmon_ng_agent_cpu_pressure_some_ratio":   0.5,
	} {
		var prev time.Time
		cold := false
		for _, s := range o.overloadCPU[metric] {
			if s.Labels["source_node"] != node {
				continue
			}
			if !prev.IsZero() || s.Labels["pod"] == "" || s.Labels["instance"] == "" {
				return false
			}
			for _, pt := range s.Points {
				if pt.T.Before(restored.Add(-scrape)) {
					continue
				}
				if prev.IsZero() {
					if !pt.T.Before(restored) {
						return false
					}
					if first.IsZero() {
						first, pod, instance = pt.T, s.Labels["pod"], s.Labels["instance"]
					}
					if !pt.T.Equal(first) || s.Labels["pod"] != pod || s.Labels["instance"] != instance {
						return false
					}
				} else if pt.T.Sub(prev) != scrape {
					return false
				}
				prev = pt.T
				if math.IsNaN(pt.V) || math.IsInf(pt.V, 0) || pt.V < 0 {
					return false
				}
				if pt.V <= threshold {
					cold = true
				} else {
					if cold || pt.T.After(restored.Add(2*step)) {
						return false
					}
					if pt.T.After(lastHot) {
						lastHot = pt.T
					}
				}
				if pt.T.After(resolved) {
					break
				}
			}
		}
		if !prev.After(resolved) {
			return false
		}
	}
	if !lastHot.After(restored) {
		return false
	}
	// Check the actual cadence, including the first cycle after restore.
	// Project from a pre-restore evaluation rather than fitting to the clear.
	next := func(group string, eligible time.Time) time.Time {
		var anchor, prev time.Time
		for _, t := range o.groupEvals[group] {
			if t.Before(restored) {
				anchor, prev = t, t
				continue
			}
			if anchor.IsZero() || (t.Sub(prev)-step).Abs() > time.Second {
				return time.Time{}
			}
			prev = t
			anchor = anchor.Add(step)
			if t.Sub(anchor).Abs() > time.Second {
				return time.Time{}
			}
			if !anchor.Before(eligible) {
				return anchor
			}
		}
		return time.Time{}
	}
	// The 1m maximum drops the last high sample at the open left edge.
	// The alert's [1m:30s] subquery reads on epoch-aligned steps.
	record := next("kconmon-records", lastHot.Add(fast))
	if record.IsZero() {
		return false
	}
	read := record.Truncate(step)
	if read.Before(record) {
		read = read.Add(step)
	}
	want := next("kconmon-alerts", read)
	return !want.IsZero() && resolved.Sub(want).Abs() <= verdictTolerance
}

func TestOverloadQuota(t *testing.T) {
	prev := quotaSample{pid: 7, path: "/agent", periods: 20, throttled: 3, usec: 1000}
	now := quotaSample{pid: 7, path: "/agent", periods: 24, throttled: 6, usec: 2000}
	if !now.confirmsOverload(prev) {
		t.Fatal("missed sustained throttling")
	}
	for name, change := range map[string]func(*quotaSample){
		"restart":       func(s *quotaSample) { s.pid++ },
		"new cgroup":    func(s *quotaSample) { s.path = "/replacement" },
		"half":          func(s *quotaSample) { s.throttled = 5 },
		"short":         func(s *quotaSample) { s.periods-- },
		"reset":         func(s *quotaSample) { s.periods = 2 },
		"no delay":      func(s *quotaSample) { s.usec = prev.usec },
		"invalid count": func(s *quotaSample) { s.throttled = 9 },
	} {
		s := now
		change(&s)
		if s.confirmsOverload(prev) {
			t.Errorf("accepted %s", name)
		}
	}
	if now.confirmsOverload(quotaSample{}) {
		t.Fatal("accepted a single sample")
	}
}

func TestOverloadOnPhase(t *testing.T) {
	// Restore at 17:33:07.070 UTC, final hot scrape at 17:33:45.874.
	base := time.Date(2026, 12, 21, 17, 33, 0, 0, time.UTC)
	at := func(ms int) time.Time { return base.Add(time.Duration(ms) * time.Millisecond) }
	restored, resolved := at(7070), at(163889)
	const cpu = "kconmon_ng_agent_sched_latency_p99_seconds"
	const pressure = "kconmon_ng_agent_cpu_pressure_some_ratio"
	const alerts = "kconmon-alerts"
	fixture := func() *observer {
		o := newObserver(&chaosEngine{Name: "prometheus", Resolution: 15 * time.Second})
		o.overloadCPU = map[string][]rawSeries{}
		for g, ms := range map[string]int{"kconmon-records": 11731, alerts: 13844} {
			for i := -1; i <= 7; i++ {
				o.groupEvals[g] = append(o.groupEvals[g], at(ms+i*30000))
			}
		}
		for _, m := range []string{cpu, pressure, "kconmon_ng_agent_cpu_throttled_ratio"} {
			s := rawSeries{Labels: map[string]string{"source_node": "worker2", "pod": "agent", "instance": "target"}}
			for ms := 874; ms <= 225874; ms += 15000 {
				v := 0.0
				if m == cpu && ms <= 45874 {
					v = 0.5369
				}
				s.Points = append(s.Points, rawPoint{T: at(ms), V: v})
			}
			o.overloadCPU[m] = []rawSeries{s}
		}
		return o
	}
	if !clearedLate(resolved.Sub(restored), 150*time.Second) || !fixture().overloadOnPhase("worker2", restored, resolved) {
		t.Fatal("expected the final hot scrape to explain the delayed recovery")
	}
	t.Run("offline replay", func(t *testing.T) {
		o := fixture()
		for metric, streams := range o.overloadCPU {
			o.overloadCPU[metric][0] = recoverySamples(streams[0], restored)
		}
		data, err := json.Marshal(engineRecord{OverloadCPU: o.overloadCPU})
		if err != nil {
			t.Fatal(err)
		}
		var record engineRecord
		if err := json.Unmarshal(data, &record); err != nil {
			t.Fatal(err)
		}
		o.overloadCPU = record.OverloadCPU
		if !o.overloadOnPhase("worker2", restored, resolved) {
			t.Fatal("lost recovery evidence during replay")
		}
		stale := o.overloadCPU[cpu][0]
		stale.Points[1].V = math.NaN()
		o.overloadCPU[cpu][0] = recoverySamples(stale, restored)
		if o.overloadOnPhase("worker2", restored, resolved) {
			t.Fatal("accepted a stale trace")
		}
	})
	for _, delta := range []time.Duration{-6 * time.Second, 6 * time.Second, 30 * time.Second} {
		if fixture().overloadOnPhase("worker2", restored, resolved.Add(delta)) {
			t.Fatalf("accepted phase shift %v", delta)
		}
	}
	for name, mutate := range map[string]func(*observer){
		"other gauge":            func(o *observer) { o.overloadCPU[pressure][0].Points[3].V = 0.9 },
		"not hot before restore": func(o *observer) { o.overloadCPU[cpu][0].Points[0].V = 0 },
		"rebound":                func(o *observer) { o.overloadCPU[cpu][0].Points[2].V = 0 },
		"after 75 seconds":       func(o *observer) { o.overloadCPU[cpu][0].Points[7].V = 0.9 },
		"prolonged": func(o *observer) {
			for i := 4; i <= 5; i++ {
				o.overloadCPU[cpu][0].Points[i].V = 0.9
			}
		},
		"missing gauge": func(o *observer) { delete(o.overloadCPU, pressure) },
		"gap": func(o *observer) {
			s := o.overloadCPU[cpu][0].Points
			o.overloadCPU[cpu][0].Points = append(s[:6], s[7:]...)
		},
		"truncated":     func(o *observer) { o.overloadCPU[cpu][0].Points = o.overloadCPU[cpu][0].Points[:7] },
		"NaN":           func(o *observer) { o.overloadCPU[cpu][0].Points[2].V = math.NaN() },
		"missing group": func(o *observer) { delete(o.groupEvals, alerts) },
		"other interval": func(o *observer) {
			for i := range o.groupEvals[alerts] {
				o.groupEvals[alerts][i] = at(13844 + (i-1)*15000)
			}
		},
		"skipped record": func(o *observer) {
			g := "kconmon-records"
			v := o.groupEvals[g]
			o.groupEvals[g] = append(v[:2], v[3:]...)
		},
		"other resolution": func(o *observer) { o.engine.Resolution = time.Minute },
	} {
		t.Run(name, func(t *testing.T) {
			o := fixture()
			mutate(o)
			if o.overloadOnPhase("worker2", restored, resolved) {
				t.Fatal("accepted ambiguous recovery")
			}
		})
	}
}

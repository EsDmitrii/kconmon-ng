//go:build e2e

package e2e

import (
	"encoding/json"
	"io/fs"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"
)

func TestChaosVerdictTolerance(t *testing.T) {
	s := time.Second
	m := time.Minute
	// winNodeLost: [2m,4m] at 15s, deadline 4m+30s; [3m,6m] at 60s, deadline 6m+2m.
	for _, c := range []struct {
		name          string
		res, d        time.Duration
		late, outside bool
	}{
		{"15s inside", 15 * s, 3 * m, false, false},
		{"15s window end plus resolution plus tolerance", 15 * s, 4*m + 15*s + verdictTolerance, false, false},
		{"15s at the deadline", 15 * s, 4*m + 30*s, false, true},
		{"15s deadline plus tolerance", 15 * s, 4*m + 30*s + verdictTolerance, false, true},
		{"15s one second past the tolerance", 15 * s, 4*m + 30*s + verdictTolerance + s, true, true},
		{"15s early edge plus tolerance", 15 * s, 2*m - 15*s - verdictTolerance, false, false},
		{"15s one second before the early edge", 15 * s, 2*m - 15*s - verdictTolerance - s, false, true},
		{"15s past the window, inside the bound", 15 * s, 4*m + 16*s + verdictTolerance, false, true},
		{"60s inside", 60 * s, 5 * m, false, false},
		{"60s deadline plus tolerance", 60 * s, 8*m + verdictTolerance, false, true},
		{"60s one second past", 60 * s, 8*m + verdictTolerance + s, true, true},
		{"60s early edge", 60 * s, 2*m - verdictTolerance, false, false},
		{"60s before the early edge", 60 * s, 2*m - verdictTolerance - s, false, true},
	} {
		late, outside := winNodeLost.firstFiringBounds(c.d, c.res)
		if late != c.late || outside != c.outside {
			t.Errorf("%s: late=%v outside=%v, want %v %v", c.name, late, outside, c.late, c.outside)
		}
	}

	if clearedLate(2*m+30*s+verdictTolerance, 2*m+30*s) {
		t.Error("a resolve at the budget plus the tolerance must pass")
	}
	if !clearedLate(2*m+30*s+verdictTolerance+time.Millisecond, 2*m+30*s) {
		t.Error("a resolve past the tolerance must fail")
	}
	restored := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	if endedEarly(restored.Add(-verdictTolerance), restored) {
		t.Error("ending the tolerance before the repair is within the tolerance")
	}
	if !endedEarly(restored.Add(-verdictTolerance-time.Millisecond), restored) {
		t.Error("ending earlier than the tolerance before the repair is early")
	}
}

func TestChaosVerdictClearMargin(t *testing.T) {
	m := time.Minute
	e := (&chaosEngine{}).evalInterval()
	for _, c := range []struct {
		name string
		x    chaosExpect
		res  time.Duration
		want time.Duration
	}{
		{"15s: the evaluation interval", chaosExpect{clear15: 2 * m, clear60: 5 * m}, 15 * time.Second, 2*m + 30*time.Second},
		{"60s: the resolution", chaosExpect{clear15: 2 * m, clear60: 5 * m}, m, 5*m + m},
		{"15s default", chaosExpect{}, 15 * time.Second, 3*m + 30*time.Second},
		{"60s default", chaosExpect{}, m, 5*m + m},
		{"60s override only at 15s", chaosExpect{clear15: 2 * m}, m, 5*m + m},
	} {
		if got := c.x.clearBudget(c.res, e); got != c.want {
			t.Errorf("%s: budget %s, want %s", c.name, got, c.want)
		}
	}
	if clearMargin(30*time.Second, 15*time.Second) != 30*time.Second || clearMargin(30*time.Second, m) != m {
		t.Error("margin must be max(evaluation interval, resolution)")
	}
}

// verdictCase judges one expected alert that fires at fire after the injection and goes inactive at
// cleared after the repair (negative: before it), on an engine with the given resolution.
func verdictCase(x chaosExpect, res time.Duration, fire, cleared time.Duration) chaosVerdict {
	t0 := time.Date(2026, 12, 17, 12, 0, 0, 0, time.UTC)
	hold := 20 * time.Minute
	f := &chaosFault{Victims: []string{"n"}, Injected: map[string]time.Time{"n": t0}, Restored: t0.Add(hold)}
	a := &alertTrack{Alert: x.Alert, Labels: x.Labels, state: "inactive", Transitions: []alertTransition{
		{State: "firing", At: t0.Add(fire)}, {State: "inactive", At: f.Restored.Add(cleared)}}}
	o := &observer{engine: &chaosEngine{Name: "e", Resolution: res}, alerts: map[string]*alertTrack{alertKey(x.Alert, x.Labels): a}}
	return judge(f, []chaosExpect{x}, o, 0, f.Restored.Add(15*time.Minute), nil, nil, "")
}

func TestChaosVerdictJudgeTolerance(t *testing.T) {
	s := time.Second
	m := time.Minute
	x := chaosExpect{Alert: "PairNetworkDown", Labels: map[string]string{"node": "n"}, window: winNodeLost, clear15: 2 * m, clear60: 5 * m}
	for _, c := range []struct {
		name       string
		res        time.Duration
		fire, done time.Duration
		pass       bool
	}{
		// The failing pair run: resolved 2m31s against 2m30s.
		{"15s resolve 1s over the sim bound", 15 * s, 3 * m, 2*m + 31*s, true},
		{"15s resolve at bound plus tolerance", 15 * s, 3 * m, 2*m + 35*s, true},
		{"15s resolve 1s past the tolerance", 15 * s, 3 * m, 2*m + 36*s, false},
		// 60s: the margin is a resolution, not 30s (coredns resolved 5m42s against 5m30s).
		{"60s resolve 5m42s", m, 5 * m, 5*m + 42*s, true},
		{"60s resolve at the margin", m, 5 * m, 6 * m, true},
		{"60s resolve at margin plus tolerance", m, 5 * m, 6*m + 5*s, true},
		{"60s resolve past margin plus tolerance", m, 5 * m, 6*m + 6*s, false},
		// Ending a few seconds before the repair is jitter, ending a minute before is not.
		{"15s ends 4s before the repair", 15 * s, 3 * m, -4 * s, true},
		{"15s ends 6s before the repair", 15 * s, 3 * m, -6 * s, false},
	} {
		v := verdictCase(x, c.res, c.fire, c.done)
		if v.Pass != c.pass {
			t.Errorf("%s: pass=%v errors=%v, want pass=%v", c.name, v.Pass, v.Errors, c.pass)
		}
	}
}

func TestChaosWindowBurstyLoss(t *testing.T) {
	sc := chaosScenarios["bursty-loss"]
	x := sc.expect(&chaosStand{}, &chaosFault{Victims: []string{"n2"}})
	if len(x) != 1 {
		t.Fatalf("%d expectations", len(x))
	}
	m, s := time.Minute, time.Second
	// The short history and first-hour runs enter one burst apart and end at 48m.
	if got := x[0].window.at(m); got != [2]time.Duration{8*m + 30*s, 16*m + 30*s} {
		t.Errorf("60s window %v, want both simulator starts", got)
	}
	if x[0].clear60 != 8*m {
		t.Errorf("60s clear %s, want 8m (48m - 40m)", x[0].clear60)
	}
	if got := x[0].window.at(15 * s); got != [2]time.Duration{14*m + 30*s, 17*m + 30*s} {
		t.Errorf("15s window %v, want B1", got)
	}
	// The live vmalert runs include a second-burst onset at 15m45s.
	for _, d := range []time.Duration{8*m + 14*s, 8*m + 34*s, 8*m + 49*s, 7*m + 52*s, 15*m + 45*s} {
		if late, outside := x[0].window.firstFiringBounds(d, m); late || outside {
			t.Errorf("first page at %s: late=%v outside=%v", d, late, outside)
		}
	}
}

func TestChaosVerdictPairPhase(t *testing.T) {
	s := time.Second
	tick := time.Date(2026, 12, 20, 11, 43, 0, 0, time.UTC)
	o := newObserver(&chaosEngine{Name: "prometheus", Resolution: 15 * s})
	o.ruleGroup["PairNetworkDown"] = "kconmon-alerts"
	o.groupEvals["kconmon-alerts"] = []time.Time{tick.Add(20 * s), tick.Add(50 * s), tick.Add(80 * s)}
	repair := tick.Add(11 * s)
	inactive := tick.Add(170 * s)
	budget := chaosExpect{clear15: 2 * time.Minute}.clearBudget(o.engine.Resolution, o.engine.evalInterval())
	late := func(name string, at time.Time) bool {
		return clearedLate(o.clearTick(name, at).Sub(repair), budget)
	}
	if late("PairNetworkDown", inactive) || !late("PairNetworkDown", inactive.Add(30*s)) {
		t.Error("the observed pair recovery must pass and the following evaluation must fail")
	}
	if !late("NodeLost", inactive) {
		t.Error("unrelated alert inherited the pair correction")
	}
	o.engine.Name = "vmalert"
	if !late("PairNetworkDown", inactive) {
		t.Error("vmalert query timestamps already align to the grid")
	}
	o.engine.Name, o.groupEvals = "prometheus", nil
	if !late("PairNetworkDown", inactive) {
		t.Error("a missing group phase changed the deadline")
	}
}

// TestChaosVerdictReplay checks a two-engine fixture offline by default. Set
// KCONMON_CHAOS_REJUDGE to a directory (searched for chaos record JSON files, one per file name) and
// optionally KCONMON_CHAOS_REJUDGE_OUT to a file for the table. Nothing is started; a record whose
// scenario is no longer known is skipped. Chronic-loss excuses are not stored, so a record the run
// excused is judged without the excuse.
func TestChaosVerdictReplay(t *testing.T) {
	root := os.Getenv("KCONMON_CHAOS_REJUDGE")
	fixture := root == ""
	if fixture {
		root = filepath.Join("testdata", "replay")
	}
	seen := map[string]bool{}
	var files []string
	err := filepath.WalkDir(root, func(p string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() || !strings.HasSuffix(p, ".json") || filepath.Base(filepath.Dir(p)) != "chaos" || seen[d.Name()] {
			return err
		}
		seen[d.Name()] = true
		files = append(files, p)
		return nil
	})
	if err != nil {
		t.Fatal(err)
	}
	slices.SortFunc(files, func(a, b string) int { return strings.Compare(filepath.Base(a), filepath.Base(b)) })
	var table []string
	for _, p := range files {
		data, err := os.ReadFile(p)
		if err != nil {
			t.Fatal(err)
		}
		var rec chaosRecord
		if err := json.Unmarshal(data, &rec); err != nil || rec.Fault == nil {
			t.Logf("skip %s: not a chaos record", filepath.Base(p))
			continue
		}
		sc, ok := chaosScenarios[rec.Scenario]
		if !ok || sc.expect == nil {
			t.Logf("skip %s: scenario %q has no expectations", filepath.Base(p), rec.Scenario)
			continue
		}
		stand := &chaosStand{cni: rec.CNI, nodes: rec.Nodes}
		exp := sc.expect(stand, rec.Fault)
		off := time.Duration(rec.ClockOffsetMS * float64(time.Millisecond))
		for _, er := range rec.Engines {
			o := &observer{engine: &chaosEngine{Name: er.Engine, Resolution: time.Duration(er.ResolutionS * float64(time.Second))},
				alerts: map[string]*alertTrack{}}
			for _, a := range er.Alerts {
				if n := len(a.Transitions); n > 0 {
					a.state = a.Transitions[n-1].State
				}
				o.alerts[alertKey(a.Alert, a.Labels)] = a
			}
			o.gaps = slices.Clone(er.PollGaps)
			o.groupEvals, o.ruleGroup = er.GroupEvals, er.RuleGroup
			o.overloadCPU = er.OverloadCPU
			v := judge(rec.Fault, exp, o, off, rec.End, sc.ignore, er.EpisodesAfter, "")
			state := func(ok bool) string {
				if ok {
					return "PASS"
				}
				return "FAIL"
			}
			row := strings.Join([]string{rec.Scenario, er.Engine, filepath.Base(p), "stored " + state(er.Verdict.Pass), "replay " + state(v.Pass)}, " | ")
			table = append(table, row)
			for _, e := range v.Errors {
				table = append(table, "    ERR "+e)
			}
			for _, e := range er.Verdict.Errors {
				table = append(table, "    stored ERR "+e)
			}
			t.Log(row)
		}
	}
	if fixture {
		want := []string{
			"pair | prometheus | pair.json | stored PASS | replay PASS",
			"pair | vmalert | pair.json | stored PASS | replay PASS",
		}
		got := slices.Clone(table)
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("unexpected fixture replay:\n%s\nwant:\n%s", strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
		return
	}
	if out := os.Getenv("KCONMON_CHAOS_REJUDGE_OUT"); out != "" {
		if err := os.WriteFile(out, []byte(strings.Join(table, "\n")+"\n"), 0o644); err != nil {
			t.Fatal(err)
		}
	}
}

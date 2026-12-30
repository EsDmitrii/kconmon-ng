package agent

import (
	"context"
	"math"
	"slices"
	"strconv"
	"testing"
	"testing/fstest"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/prometheus/client_golang/prometheus"
)

const (
	schedP99Family  = "kconmon_ng_agent_sched_latency_p99_seconds"
	throttledFamily = "kconmon_ng_agent_cpu_throttled_ratio"
	pressureFamily  = "kconmon_ng_agent_cpu_pressure_some_ratio"
)

// fakeSchedLatencies stands in for runtime/metrics: counts are cumulative since start, exactly as
// /sched/latencies:seconds reports them.
type fakeSchedLatencies struct {
	counts  []uint64
	buckets []float64
	ok      bool
}

func (f *fakeSchedLatencies) SchedLatencies() (counts []uint64, buckets []float64, ok bool) {
	return slices.Clone(f.counts), f.buckets, f.ok
}

// latencyBuckets mirrors the runtime's layout: an underflow bucket from -Inf and an overflow one to +Inf.
var latencyBuckets = []float64{math.Inf(-1), 0, 0.001, 0.01, 0.1, math.Inf(1)}

func newTestStarvation(t *testing.T) (*prometheus.Registry, *starvationSampler, *fakeSchedLatencies, fstest.MapFS) {
	t.Helper()
	reg := prometheus.NewRegistry()
	m := metrics.NewPrometheusMetrics("kconmon_ng", reg)
	sched := &fakeSchedLatencies{counts: make([]uint64, len(latencyBuckets)-1), buckets: latencyBuckets, ok: true}
	fsys := fstest.MapFS{}
	s := newStarvationSampler("node-a", m)
	s.sched = sched
	s.fsys = fsys
	return reg, s, sched, fsys
}

// starvationGauge reads one of the three gauges for node-a; ok is false when the series is absent.
func starvationGauge(t *testing.T, reg *prometheus.Registry, family string) (float64, bool) {
	t.Helper()
	families, err := reg.Gather()
	if err != nil {
		t.Fatalf("gather: %v", err)
	}
	for _, f := range families {
		if f.GetName() != family {
			continue
		}
		for _, m := range f.GetMetric() {
			labels := m.GetLabel()
			if len(labels) != 1 || labels[0].GetName() != "source_node" || labels[0].GetValue() != "node-a" {
				t.Fatalf("%s carries labels %v, want only source_node=node-a", family, labels)
			}
			return m.GetGauge().GetValue(), true
		}
	}
	return 0, false
}

func wantGauge(t *testing.T, reg *prometheus.Registry, family string, want float64) {
	t.Helper()
	got, ok := starvationGauge(t, reg, family)
	if !ok {
		t.Fatalf("%s absent, want %v", family, want)
	}
	if math.Abs(got-want) > 1e-12 {
		t.Fatalf("%s = %v, want %v", family, got, want)
	}
}

func wantAbsent(t *testing.T, reg *prometheus.Registry, family, why string) {
	t.Helper()
	if got, ok := starvationGauge(t, reg, family); ok {
		t.Fatalf("%s = %v, want the series absent: %s", family, got, why)
	}
}

/*
The p99 is over what happened between two samples, not since start: a cumulative histogram keeps
an hour of calm in it and hides a starved half minute. The first sample only sets the baseline.
*/
func TestStarvationSchedLatencyP99FromTheDeltaBetweenSamples(t *testing.T) {
	reg, s, sched, _ := newTestStarvation(t)

	// A long calm history: 1000 waits under 1ms.
	sched.counts = []uint64{0, 1000, 0, 0, 0}
	s.sample()
	wantAbsent(t, reg, schedP99Family, "one sample is a baseline, not a window")

	// The last window: 98 waits in (1ms, 10ms], 2 in (10ms, 100ms].
	sched.counts = []uint64{0, 1000, 98, 2, 0}
	s.sample()
	// The 99th of 100 waits sits in (10ms, 100ms]; the cumulative histogram would answer 10ms.
	wantGauge(t, reg, schedP99Family, 0.1)

	// A calm window after it brings the p99 back down.
	sched.counts = []uint64{0, 1100, 98, 2, 0}
	s.sample()
	wantGauge(t, reg, schedP99Family, 0.001)
}

// The overflow bucket has no upper bound to report, so its lower bound is the p99.
func TestStarvationSchedLatencyP99UsesTheLowerBoundOfTheOverflowBucket(t *testing.T) {
	reg, s, sched, _ := newTestStarvation(t)
	s.sample()
	sched.counts = []uint64{0, 0, 0, 0, 5}
	s.sample()
	wantGauge(t, reg, schedP99Family, 0.1)
}

// A window in which no goroutine waited at all is no latency: 0, not absent and not NaN.
func TestStarvationSchedLatencyP99IsZeroWithoutNewObservations(t *testing.T) {
	reg, s, sched, _ := newTestStarvation(t)
	sched.counts = []uint64{0, 7, 3, 0, 0}
	s.sample()
	s.sample()
	wantGauge(t, reg, schedP99Family, 0)
}

// Unreadable means absent, and a series written earlier goes away rather than serving a stale reading.
func TestStarvationSchedLatencyAbsentWhenUnreadable(t *testing.T) {
	reg, s, sched, _ := newTestStarvation(t)
	sched.ok = false
	s.sample()
	s.sample()
	wantAbsent(t, reg, schedP99Family, "the runtime exports no /sched/latencies:seconds")

	sched.ok = true
	s.sample()
	sched.counts = []uint64{0, 0, 1, 0, 0}
	s.sample()
	wantGauge(t, reg, schedP99Family, 0.01)

	sched.ok = false
	s.sample()
	wantAbsent(t, reg, schedP99Family, "a reading that stopped must not stay")

	// Back again, the window restarts from a fresh baseline rather than from the last good sample.
	sched.ok = true
	sched.counts = []uint64{0, 0, 1, 50, 0}
	s.sample()
	wantAbsent(t, reg, schedP99Family, "the first sample after a gap is a baseline")
}

func cpuStat(periods, throttled int) []byte {
	return []byte("usage_usec 1000\nuser_usec 600\nsystem_usec 400\nnr_periods " + strconv.Itoa(periods) +
		"\nnr_throttled " + strconv.Itoa(throttled) + "\nthrottled_usec 123456789\n")
}

/*
The ratio is throttled CFS periods over elapsed CFS periods, bounded [0, 1]. throttled_usec would
not do: it sums per-CPU time, so a limit over several CPUs throttled for the whole window reads
above 1. cgroup v1 names the fields the same.
*/
func TestStarvationThrottledRatioFromCFSPeriods(t *testing.T) {
	for _, path := range []string{
		"sys/fs/cgroup/cpu.stat",             // cgroup v2, the container's own cgroup namespace
		"sys/fs/cgroup/cpu,cpuacct/cpu.stat", // cgroup v1
		"sys/fs/cgroup/cpu/cpu.stat",         // cgroup v1 without the merged mount
	} {
		t.Run(path, func(t *testing.T) {
			reg, s, _, fsys := newTestStarvation(t)
			fsys[path] = &fstest.MapFile{Data: cpuStat(100, 10)}
			s.sample()
			wantAbsent(t, reg, throttledFamily, "one sample is a baseline, not a window")

			// 300 periods elapsed, 75 of them throttled; throttled_usec stays out of it.
			fsys[path] = &fstest.MapFile{Data: cpuStat(400, 85)}
			s.sample()
			wantGauge(t, reg, throttledFamily, 0.25)
		})
	}
}

// Without a CPU limit no CFS period elapses, and an unlimited cgroup cannot be throttled: 0.
func TestStarvationThrottledRatioZeroWithoutACPULimit(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(0, 0)}
	s.sample()
	s.sample()
	wantGauge(t, reg, throttledFamily, 0)
}

func TestStarvationThrottledRatioAbsentWithoutCPUStat(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	s.sample()
	s.sample()
	wantAbsent(t, reg, throttledFamily, "no cpu.stat is readable")

	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(100, 0)}
	s.sample()
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(200, 50)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.5)

	delete(fsys, "sys/fs/cgroup/cpu.stat")
	s.sample()
	wantAbsent(t, reg, throttledFamily, "a reading that stopped must not stay")
}

// Without the cpu controller cpu.stat prints no bandwidth counters: no quota, nothing to throttle, 0.
func TestStarvationThrottledRatioZeroWithoutTheCPUController(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: []byte("usage_usec 1000\nuser_usec 600\nsystem_usec 400\n")}
	s.sample()
	wantAbsent(t, reg, throttledFamily, "one sample is a baseline, not a window")
	s.sample()
	wantGauge(t, reg, throttledFamily, 0)
}

// A counter that is there but does not parse spoils that sample only: the next good read is measured
// against the last good one.
func TestStarvationThrottledRatioAbsentForAGarbledSample(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(100, 0)}
	s.sample()
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(200, 20)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.2)

	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: []byte("nr_periods 250\nnr_throttled 3x\n")}
	s.sample()
	wantAbsent(t, reg, throttledFamily, "nr_throttled does not parse")

	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(300, 70)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.5)
}

/*
The kernel prints both counters with %d from an int: past 2^31 periods they read negative. That is a
wrap, not a reading of 0 throttled periods, and the next sample starts a new window.
*/
func TestStarvationThrottledRatioRebaselinesWhenCountersWrapNegative(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(2147483547, 1000)}
	s.sample()
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(2147483647, 1010)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.1)

	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(-2147483548, 1030)}
	s.sample()
	wantAbsent(t, reg, throttledFamily, "nr_periods wrapped")

	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(-2147483448, 1060)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.3)
}

// Counters that went backwards belong to another cgroup now: no delta across them, a new baseline.
func TestStarvationThrottledRatioRebaselinesWhenCountersGoBack(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(500, 100)}
	s.sample()
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(600, 110)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.1)

	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(10, 5)}
	s.sample()
	wantAbsent(t, reg, throttledFamily, "a delta across a counter reset means nothing")

	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(110, 25)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.2)
}

/*
PSI is the agent's own cgroup only. Host /proc/pressure/cpu is high on any busy node while the agent
still gets its CPU, and discounting that agent's failures would drop valid network verdicts.
*/
func TestStarvationPressureReadsOnlyTheAgentsCgroup(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["proc/pressure/cpu"] = &fstest.MapFile{Data: []byte(
		"some avg10=97.00 avg60=90.00 avg300=80.00 total=1\nfull avg10=0.00 avg60=0.00 avg300=0.00 total=0\n")}
	s.sample()
	wantAbsent(t, reg, pressureFamily, "host pressure is not the agent's")

	// avg10 is already a window, so the first sample exports it.
	fsys["sys/fs/cgroup/cpu.pressure"] = &fstest.MapFile{Data: []byte(
		"some avg10=12.50 avg60=3.00 avg300=1.00 total=4242\nfull avg10=2.00 avg60=1.00 avg300=0.50 total=99\n")}
	s.sample()
	wantGauge(t, reg, pressureFamily, 0.125)

	// PSI switched off at boot (psi=0) leaves files that refuse to read or read empty.
	fsys["sys/fs/cgroup/cpu.pressure"] = &fstest.MapFile{Data: []byte{}}
	s.sample()
	wantAbsent(t, reg, pressureFamily, "an empty cpu.pressure is no reading")
}

/*
A bare-host agent, or a pod in the host cgroup namespace, sees the whole hierarchy at /sys/fs/cgroup;
its own cgroup is the one /proc/self/cgroup names, and the root's files describe the host. In a
private cgroup namespace the path is "/" and the two coincide.
*/
func TestStarvationPrefersTheCgroupProcSelfNames(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["proc/self/cgroup"] = &fstest.MapFile{Data: []byte("0::/system.slice/kconmon-ng-agent.service\n")}
	own := "sys/fs/cgroup/system.slice/kconmon-ng-agent.service/"
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(0, 0)}
	fsys["sys/fs/cgroup/cpu.pressure"] = &fstest.MapFile{Data: []byte("some avg10=90.00 avg60=0 avg300=0 total=0\n")}
	fsys[own+"cpu.stat"] = &fstest.MapFile{Data: cpuStat(100, 0)}
	fsys[own+"cpu.pressure"] = &fstest.MapFile{Data: []byte("some avg10=5.00 avg60=0 avg300=0 total=0\n")}
	s.sample()
	fsys[own+"cpu.stat"] = &fstest.MapFile{Data: cpuStat(200, 40)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.4)
	wantGauge(t, reg, pressureFamily, 0.05)

	// A path that does not resolve here (a bind-mounted subtree) falls back to the mount root.
	fsys["proc/self/cgroup"] = &fstest.MapFile{Data: []byte("0::/kubepods.slice/elsewhere.scope\n")}
	s.sample()
	wantGauge(t, reg, pressureFamily, 0.9)
}

/*
Once the agent's own cgroup is found, the mount root is never read in its place: in the host cgroup
namespace that root is the host's, and per-cgroup PSI switched off (cgroup.pressure 0) or a failed
read would otherwise export host-wide pressure as this agent's starvation.
*/
func TestStarvationOwnCgroupWithoutItsFilesNeverReadsTheRoot(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["proc/self/cgroup"] = &fstest.MapFile{Data: []byte("0::/system.slice/kconmon-ng-agent.service\n")}
	fsys["sys/fs/cgroup/system.slice/kconmon-ng-agent.service/cgroup.procs"] = &fstest.MapFile{Data: []byte("1\n")}
	fsys["sys/fs/cgroup/cpu.pressure"] = &fstest.MapFile{Data: []byte("some avg10=90.00 avg60=0 avg300=0 total=0\n")}
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(100, 0)}
	s.sample()
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(200, 90)}
	s.sample()
	wantAbsent(t, reg, pressureFamily, "the agent's cgroup has no cpu.pressure; the root's is the host's")
	wantAbsent(t, reg, throttledFamily, "the agent's cgroup has no cpu.stat; the root's is the host's")
}

/*
cgroup v1 the same way: a bare host's agent under a systemd CPUQuota is throttled in its own
cpu,cpuacct cgroup, while the mount root, the host's, never is.
*/
func TestStarvationReadsTheV1CgroupProcSelfNames(t *testing.T) {
	for _, mount := range []string{"sys/fs/cgroup/cpu,cpuacct", "sys/fs/cgroup/cpu"} {
		t.Run(mount, func(t *testing.T) {
			reg, s, _, fsys := newTestStarvation(t)
			fsys["proc/self/cgroup"] = &fstest.MapFile{Data: []byte(
				"12:pids:/system.slice/kconmon-ng-agent.service\n" +
					"4:cpu,cpuacct:/system.slice/kconmon-ng-agent.service\n" +
					"1:name=systemd:/system.slice/kconmon-ng-agent.service\n" +
					"0::/system.slice/kconmon-ng-agent.service\n")}
			own := mount + "/system.slice/kconmon-ng-agent.service/cpu.stat"
			fsys[mount+"/cpu.stat"] = &fstest.MapFile{Data: cpuStat(0, 0)}
			fsys[own] = &fstest.MapFile{Data: cpuStat(1000, 0)}
			s.sample()
			fsys[own] = &fstest.MapFile{Data: cpuStat(1300, 240)}
			s.sample()
			wantGauge(t, reg, throttledFamily, 0.8)

			delete(fsys, own)
			fsys[mount+"/system.slice/kconmon-ng-agent.service/tasks"] = &fstest.MapFile{Data: []byte("1\n")}
			s.sample()
			s.sample()
			wantAbsent(t, reg, throttledFamily, "the agent's v1 cgroup has no cpu.stat; the root's is the host's")
		})
	}
}

// In a v1 pod the cpu mount is a bind of the container's own cgroup: the host path /proc/self/cgroup
// names does not exist under it, and the mount root is the agent's.
func TestStarvationV1PodReadsTheBindMountedRoot(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["proc/self/cgroup"] = &fstest.MapFile{Data: []byte("4:cpu,cpuacct:/kubepods/burstable/pod1234/abcdef\n")}
	fsys["sys/fs/cgroup/cpu,cpuacct/cpu.stat"] = &fstest.MapFile{Data: cpuStat(100, 0)}
	s.sample()
	fsys["sys/fs/cgroup/cpu,cpuacct/cpu.stat"] = &fstest.MapFile{Data: cpuStat(200, 25)}
	s.sample()
	wantGauge(t, reg, throttledFamily, 0.25)
}

// A cgroup path that climbs out of the mount resolves to nothing rather than to another directory.
func TestStarvationIgnoresACgroupPathOutsideTheMount(t *testing.T) {
	reg, s, _, fsys := newTestStarvation(t)
	fsys["proc/self/cgroup"] = &fstest.MapFile{Data: []byte("0::/../../../proc\n")}
	fsys["proc/cpu.pressure"] = &fstest.MapFile{Data: []byte("some avg10=77.00 avg60=0 avg300=0 total=0\n")}
	fsys["sys/fs/cgroup/cpu.pressure"] = &fstest.MapFile{Data: []byte("some avg10=1.00 avg60=0 avg300=0 total=0\n")}
	s.sample()
	wantGauge(t, reg, pressureFamily, 0.01)
}

// The sampler samples at start and on every tick, until its context ends.
func TestStarvationSamplerRunsOnEveryTick(t *testing.T) {
	reg, s, sched, fsys := newTestStarvation(t)
	sched.counts = []uint64{0, 10, 0, 0, 0}
	fsys["sys/fs/cgroup/cpu.stat"] = &fstest.MapFile{Data: cpuStat(100, 0)}

	ctx, cancel := context.WithCancel(context.Background())
	tick := make(chan time.Time)
	done := make(chan struct{})
	go func() {
		s.run(ctx, tick)
		close(done)
	}()

	// The tick channel is unbuffered: a send returns only once the loop took it, so the start sample
	// is done; the next send proves the same for the first tick's sample.
	tick <- time.Now()
	tick <- time.Now()
	cancel()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("the sampler did not stop when its context ended")
	}
	wantGauge(t, reg, schedP99Family, 0)
	wantGauge(t, reg, throttledFamily, 0)
}

// The Go runtime this agent is built with exports the histogram the p99 is read from.
func TestRuntimeExportsSchedLatencies(t *testing.T) {
	counts, buckets, ok := runtimeSchedLatencies{}.SchedLatencies()
	if !ok {
		t.Fatalf("runtime/metrics has no %s histogram", schedLatenciesMetric)
	}
	if len(buckets) != len(counts)+1 {
		t.Fatalf("%d buckets for %d counts, want one boundary more than counts", len(buckets), len(counts))
	}
}

// Run starts the sampler before the first registration: starvation is the agent's own state, and an
// agent starved while its controller is away still owes that reading.
func TestRunExportsStarvationGaugesWhileControllerIsUnreachable(t *testing.T) {
	refused := freePorts(t, 1)[0]
	cfg := testRunConfig(t, "127.0.0.1:"+strconv.Itoa(refused))
	cfg.Agent.NodeName = "starved-node"
	a, err := New(cfg)
	if err != nil {
		t.Fatalf("New: %v", err)
	}
	a.starvationEvery = 10 * time.Millisecond
	startRun(t, a)

	waitFor(t, 5*time.Second, schedP99Family+"{source_node=starved-node}", func() bool {
		return slices.Contains(labelValues(t, a.promReg, schedP99Family, "source_node"), "starved-node")
	})
}

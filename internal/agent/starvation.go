package agent

import (
	"bufio"
	"bytes"
	"context"
	"io/fs"
	"math"
	"os"
	"path"
	rtmetrics "runtime/metrics"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
)

// starvationInterval is the window of the two delta gauges, and how often all three are sampled.
const starvationInterval = 30 * time.Second

const schedLatenciesMetric = "/sched/latencies:seconds"

// schedLatencyReader returns the Go runtime's cumulative scheduling-latency histogram: counts per
// bucket and the len(counts)+1 boundaries; ok is false when the runtime does not export it.
type schedLatencyReader interface {
	SchedLatencies() (counts []uint64, buckets []float64, ok bool)
}

type runtimeSchedLatencies struct{}

func (runtimeSchedLatencies) SchedLatencies() (counts []uint64, buckets []float64, ok bool) {
	sample := []rtmetrics.Sample{{Name: schedLatenciesMetric}}
	rtmetrics.Read(sample)
	if sample[0].Value.Kind() != rtmetrics.KindFloat64Histogram {
		return nil, nil, false
	}
	h := sample[0].Value.Float64Histogram()
	return slices.Clone(h.Counts), h.Buckets, true
}

// v2Mount is where an unprivileged container and a bare host both see cgroup v2.
const v2Mount = "sys/fs/cgroup"

// v1Mounts are the cgroup v1 cpu controller's mounts; distributions name it either way, and on a
// hybrid host /sys/fs/cgroup itself is a tmpfs that holds them.
var v1Mounts = []string{"sys/fs/cgroup/cpu,cpuacct", "sys/fs/cgroup/cpu"}

/*
starvationSampler exports how starved this agent itself is for CPU, the evidence the rules need to
drop failures a starved source took and page that source instead. It reads only what an
unprivileged container sees: the Go runtime and the agent's own cgroup files.
*/
type starvationSampler struct {
	node  string
	m     *metrics.PrometheusMetrics
	sched schedLatencyReader
	// fsys is rooted at "/" in production; paths below carry no leading slash.
	fsys fs.FS

	prevSched []uint64
	prevCPU   *cfsCounters
	prevPath  string
}

// cfsCounters are nr_periods and nr_throttled; the kernel prints both from an int, so they read
// negative once they pass 2^31.
type cfsCounters struct {
	periods, throttled int64
}

func newStarvationSampler(node string, m *metrics.PrometheusMetrics) *starvationSampler {
	return &starvationSampler{node: node, m: m, sched: runtimeSchedLatencies{}, fsys: os.DirFS("/")}
}

// run samples once at start and then on every tick until ctx ends.
func (s *starvationSampler) run(ctx context.Context, tick <-chan time.Time) {
	s.sample()
	for {
		select {
		case <-ctx.Done():
			return
		case <-tick:
			s.sample()
		}
	}
}

func (s *starvationSampler) sample() {
	src := s.cgroupSources()
	s.sampleSchedLatency()
	s.sampleThrottling(src.cpuStat)
	s.samplePressure(src.pressure)
}

func (s *starvationSampler) sampleSchedLatency() {
	counts, buckets, ok := s.sched.SchedLatencies()
	prev := s.prevSched
	s.prevSched = nil
	if !ok || len(buckets) != len(counts)+1 {
		s.m.AgentSchedLatencyP99.DeleteLabelValues(s.node)
		return
	}
	s.prevSched = counts
	if len(prev) != len(counts) {
		s.m.AgentSchedLatencyP99.DeleteLabelValues(s.node)
		return
	}
	delta := make([]uint64, len(counts))
	for i := range counts {
		if counts[i] < prev[i] {
			s.m.AgentSchedLatencyP99.DeleteLabelValues(s.node)
			return
		}
		delta[i] = counts[i] - prev[i]
	}
	p99, ok := bucketQuantile(0.99, delta, buckets)
	if !ok {
		s.m.AgentSchedLatencyP99.DeleteLabelValues(s.node)
		return
	}
	s.m.AgentSchedLatencyP99.WithLabelValues(s.node).Set(p99)
}

/*
bucketQuantile is the bound of the bucket the q-quantile of counts falls in: its upper bound, or the
lower one for the overflow bucket, which has none. No observations is no latency, 0.
*/
func bucketQuantile(q float64, counts []uint64, buckets []float64) (float64, bool) {
	var total uint64
	for _, c := range counts {
		total += c
	}
	if total == 0 {
		return 0, true
	}
	rank := uint64(math.Ceil(q * float64(total)))
	var seen uint64
	for i, c := range counts {
		seen += c
		if seen < rank {
			continue
		}
		v := buckets[i+1]
		if math.IsInf(v, 1) {
			v = buckets[i]
		}
		return v, !math.IsInf(v, 0) && !math.IsNaN(v)
	}
	return 0, false
}

func (s *starvationSampler) sampleThrottling(paths []string) {
	cur, source, found, parsed := s.readCPUStat(paths)
	if !found {
		s.prevCPU, s.prevPath = nil, ""
		s.m.AgentCPUThrottledRatio.DeleteLabelValues(s.node)
		return
	}
	if !parsed {
		// The last good baseline stays: one garbled read costs one sample, not two.
		s.m.AgentCPUThrottledRatio.DeleteLabelValues(s.node)
		return
	}
	prev, prevPath := s.prevCPU, s.prevPath
	s.prevCPU, s.prevPath = &cur, source
	if prev == nil || prevPath != source || cur.periods < prev.periods || cur.throttled < prev.throttled {
		s.m.AgentCPUThrottledRatio.DeleteLabelValues(s.node)
		return
	}
	periods := cur.periods - prev.periods
	if periods == 0 {
		s.m.AgentCPUThrottledRatio.WithLabelValues(s.node).Set(0)
		return
	}
	s.m.AgentCPUThrottledRatio.WithLabelValues(s.node).Set(min(1, float64(cur.throttled-prev.throttled)/float64(periods)))
}

// readCPUStat reads the first of paths that exists: that file is the agent's, and a garbled one is
// not a reason to read another cgroup's.
func (s *starvationSampler) readCPUStat(paths []string) (c cfsCounters, source string, found, parsed bool) {
	for _, p := range paths {
		data, err := fs.ReadFile(s.fsys, p)
		if err != nil {
			continue
		}
		c, parsed = parseCFSCounters(data)
		return c, p, true, parsed
	}
	return cfsCounters{}, "", false, false
}

/*
parseCFSCounters reads nr_periods and nr_throttled. A cgroup without the cpu controller prints
neither: it has no quota, cannot be throttled, and reads as 0 periods. A counter that is there but
does not parse makes the whole read unusable.
*/
func parseCFSCounters(data []byte) (cfsCounters, bool) {
	var c cfsCounters
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		key, value, _ := strings.Cut(sc.Text(), " ")
		var into *int64
		switch key {
		case "nr_periods":
			into = &c.periods
		case "nr_throttled":
			into = &c.throttled
		default:
			continue
		}
		n, err := strconv.ParseInt(strings.TrimSpace(value), 10, 64)
		if err != nil {
			return cfsCounters{}, false
		}
		*into = n
	}
	return c, true
}

func (s *starvationSampler) samplePressure(file string) {
	if data, err := fs.ReadFile(s.fsys, file); err == nil {
		if avg10, ok := parsePressureSomeAvg10(data); ok {
			s.m.AgentCPUPressureSomeRatio.WithLabelValues(s.node).Set(avg10 / 100)
			return
		}
	}
	s.m.AgentCPUPressureSomeRatio.DeleteLabelValues(s.node)
}

func parsePressureSomeAvg10(data []byte) (float64, bool) {
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fields := strings.Fields(sc.Text())
		if len(fields) == 0 || fields[0] != "some" {
			continue
		}
		for _, f := range fields[1:] {
			raw, found := strings.CutPrefix(f, "avg10=")
			if !found {
				continue
			}
			v, err := strconv.ParseFloat(raw, 64)
			if err != nil || math.IsNaN(v) || v < 0 || v > 100 {
				return 0, false
			}
			return v, true
		}
	}
	return 0, false
}

// cgroupSources are the files this sample reads the agent's CPU accounting from.
type cgroupSources struct {
	cpuStat  []string // the first that exists is the agent's
	pressure string
}

/*
cgroupSources prefers the cgroup /proc/self/cgroup names when that directory exists under the mount,
and then reads nothing else: a bare-host agent, or a pod in the host cgroup namespace, sees the whole
hierarchy, where the mount root is the HOST's cgroup (host-wide PSI, and a cpu.stat no quota ever
throttles). In a private cgroup namespace the path is "/", and in a v1 pod the mount is a bind of the
agent's own cgroup under which the host path does not exist; both read the mount root.
*/
func (s *starvationSampler) cgroupSources() cgroupSources {
	v2, v1 := s.ownCgroupDirs()
	if v2 != "" {
		return cgroupSources{cpuStat: []string{path.Join(v2, "cpu.stat")}, pressure: path.Join(v2, "cpu.pressure")}
	}
	src := cgroupSources{pressure: path.Join(v2Mount, "cpu.pressure")}
	if v1 != "" {
		src.cpuStat = []string{path.Join(v1, "cpu.stat")}
		return src
	}
	// v2 first: on a v1 or hybrid host there is no cpu.stat at the top of /sys/fs/cgroup.
	src.cpuStat = []string{path.Join(v2Mount, "cpu.stat")}
	for _, mount := range v1Mounts {
		src.cpuStat = append(src.cpuStat, path.Join(mount, "cpu.stat"))
	}
	return src
}

// ownCgroupDirs resolves the v2 line and the v1 cpu controller line of /proc/self/cgroup onto their
// mounts; each is "" unless it names a directory other than the mount root that exists here.
func (s *starvationSampler) ownCgroupDirs() (v2, v1 string) {
	data, err := fs.ReadFile(s.fsys, "proc/self/cgroup")
	if err != nil {
		return "", ""
	}
	sc := bufio.NewScanner(bytes.NewReader(data))
	for sc.Scan() {
		fields := strings.SplitN(sc.Text(), ":", 3)
		if len(fields) != 3 {
			continue
		}
		rel := strings.TrimPrefix(fields[2], "/")
		switch {
		case fields[0] == "0" && fields[1] == "":
			v2 = s.existingDir(v2Mount, rel)
		case slices.Contains(strings.Split(fields[1], ","), "cpu"):
			for _, mount := range v1Mounts {
				if v1 = s.existingDir(mount, rel); v1 != "" {
					break
				}
			}
		}
	}
	return v2, v1
}

// existingDir checks rel before joining it: path.Join would resolve a ".." out of the mount.
func (s *starvationSampler) existingDir(mount, rel string) string {
	if rel == "" || !fs.ValidPath(rel) {
		return ""
	}
	dir := mount + "/" + rel
	if info, err := fs.Stat(s.fsys, dir); err != nil || !info.IsDir() {
		return ""
	}
	return dir
}

package config

import (
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"gopkg.in/yaml.v3"
)

// The chart writes its own checker timing into the ConfigMap, so a default changed only in
// defaults.go never reaches a chart install.
func TestChartCheckerTimingMatchesBinaryDefaults(t *testing.T) {
	raw, err := os.ReadFile(filepath.Join("..", "..", "charts", "kconmon-ng", "values.yaml"))
	if err != nil {
		t.Fatal(err)
	}
	var values struct {
		Config struct {
			Checkers map[string]struct {
				Interval     string  `yaml:"interval"`
				Timeout      *string `yaml:"timeout"`
				ProbeTimeout string  `yaml:"probeTimeout"`
				PacketGap    string  `yaml:"packetGap"`
			} `yaml:"checkers"`
		} `yaml:"config"`
	}
	if err := yaml.Unmarshal(raw, &values); err != nil {
		t.Fatalf("values.yaml: %v", err)
	}

	d := DefaultConfig().Checkers
	want := map[string]struct{ interval, timeout time.Duration }{
		"tcp":  {d.TCP.Interval, d.TCP.Timeout},
		"udp":  {d.UDP.Interval, d.UDP.ProbeTimeout},
		"icmp": {d.ICMP.Interval, d.ICMP.Timeout},
		"pmtu": {d.PMTU.Interval, d.PMTU.Timeout},
		"dns":  {d.DNS.Interval, d.DNS.Timeout},
		"http": {d.HTTP.Interval, d.HTTP.Timeout},
	}
	for name, w := range want {
		c, ok := values.Config.Checkers[name]
		if !ok {
			t.Errorf("values.yaml has no config.checkers.%s", name)
			continue
		}
		timeoutKey, timeout := "timeout", ""
		if c.Timeout != nil {
			timeout = *c.Timeout
		}
		fields := []struct {
			key, got string
			want     time.Duration
		}{{"interval", c.Interval, w.interval}}
		if name == "udp" {
			// The burst's deadline has its own key since 3.0.0, and the old per-packet key is gone.
			if c.Timeout != nil {
				t.Errorf("values.yaml still carries config.checkers.udp.timeout (%q), removed in 3.0.0", timeout)
			}
			timeoutKey, timeout = "probeTimeout", c.ProbeTimeout
			fields = append(fields, struct {
				key, got string
				want     time.Duration
			}{"packetGap", c.PacketGap, d.UDP.PacketGap})
		}
		fields = append(fields, struct {
			key, got string
			want     time.Duration
		}{timeoutKey, timeout, w.timeout})
		for _, f := range fields {
			if got, err := time.ParseDuration(f.got); err != nil || got != f.want {
				t.Errorf("config.checkers.%s.%s is %q in values.yaml, the binary default is %s", name, f.key, f.got, f.want)
			}
		}
	}
}

func TestHelmRenderedDefaultsLoadWithoutWarnings(t *testing.T) {
	helm := helmBinary(t)
	out, err := exec.CommandContext(t.Context(), helm, "template", filepath.Join("..", "..", "charts", "kconmon-ng")).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template failed: %v\n%s", err, out)
	}
	cfgYAML := extractConfigMapConfig(t, string(out))
	logs := captureLog(t)
	if err := NewLoader(writeConfig(t, cfgYAML)).Load(); err != nil {
		t.Fatal(err)
	}
	if got := logs.String(); strings.Contains(got, "level=WARN") {
		t.Fatalf("the chart's default config logs a warning about itself:\n%s", got)
	}
}

// renderUDP renders the chart with args and loads the agent's config.yaml from it.
func renderUDP(t *testing.T, args ...string) (UDPCheckerConfig, string) {
	t.Helper()
	helm := helmBinary(t)
	out, err := exec.CommandContext(t.Context(), helm,
		append([]string{"template", filepath.Join("..", "..", "charts", "kconmon-ng")}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %v failed: %v\n%s", args, err, out)
	}
	cfgYAML := extractConfigMapConfig(t, string(out))
	logs := captureLog(t)
	loader := NewLoader(writeConfig(t, cfgYAML))
	if err := loader.Load(); err != nil {
		t.Fatalf("rendered config failed strict validation: %v\nconfig:\n%s", err, cfgYAML)
	}
	if got := logs.String(); strings.Contains(got, "level=WARN") {
		t.Errorf("the rendered config logs a warning about itself:\n%s", got)
	}
	var doc struct {
		Checkers struct {
			UDP map[string]any `yaml:"udp"`
		} `yaml:"checkers"`
	}
	if err := yaml.Unmarshal([]byte(cfgYAML), &doc); err != nil {
		t.Fatal(err)
	}
	if v, ok := doc.Checkers.UDP["timeout"]; ok {
		t.Errorf("the chart rendered checkers.udp.timeout (%v), a key 3.0.0 agents no longer read", v)
	}
	return loader.Get().Checkers.UDP, cfgYAML
}

// The chart's burst keys reach the agent as set, and the old per-packet key never does: the 2.5.2
// default in a carried-over values file renders, and stays out of config.yaml.
func TestHelmRenderedUDPBurstLoads(t *testing.T) {
	d := DefaultConfig().Checkers.UDP
	if got, _ := renderUDP(t); got.ProbeTimeout != d.ProbeTimeout || got.PacketGap != d.PacketGap {
		t.Errorf("default render: probeTimeout %v, packetGap %v; want the agent defaults %v, %v",
			got.ProbeTimeout, got.PacketGap, d.ProbeTimeout, d.PacketGap)
	}

	got, cfgYAML := renderUDP(t,
		"--set", "config.checkers.udp.interval=3s",
		"--set", "config.checkers.udp.probeTimeout=500ms",
		"--set", "config.checkers.udp.packetGap=0s",
		"--set", "config.checkers.udp.packets=10")
	if got.Interval != 3*time.Second || got.ProbeTimeout != 500*time.Millisecond || got.PacketGap != 0 || got.Packets != 10 {
		t.Errorf("tuned render loaded as %+v, want interval 3s, probeTimeout 500ms, packetGap 0, packets 10\n%s", got, cfgYAML)
	}

	if got, _ := renderUDP(t, "--set", "config.checkers.udp.timeout=250ms"); got.ProbeTimeout != d.ProbeTimeout {
		t.Errorf("udp.timeout 250ms moved probeTimeout to %v, want the default %v", got.ProbeTimeout, d.ProbeTimeout)
	}
}

// renderTopology renders the chart with args and loads the shared config.yaml from it, warning-free.
func renderTopology(t *testing.T, args ...string) (TopologyConfig, map[string]any) {
	t.Helper()
	helm := helmBinary(t)
	out, err := exec.CommandContext(t.Context(), helm,
		append([]string{"template", filepath.Join("..", "..", "charts", "kconmon-ng")}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %v failed: %v\n%s", args, err, out)
	}
	cfgYAML := extractConfigMapConfig(t, string(out))
	logs := captureLog(t)
	loader := NewLoader(writeConfig(t, cfgYAML))
	if err := loader.Load(); err != nil {
		t.Fatalf("rendered config failed strict validation: %v\nconfig:\n%s", err, cfgYAML)
	}
	if got := logs.String(); strings.Contains(got, "level=WARN") {
		t.Errorf("the rendered config logs a warning about itself:\n%s", got)
	}
	var doc struct {
		Topology struct {
			Sparse map[string]any `yaml:"sparse"`
		} `yaml:"topology"`
	}
	if err := yaml.Unmarshal([]byte(cfgYAML), &doc); err != nil {
		t.Fatal(err)
	}
	return loader.Get().Topology, doc.Topology.Sparse
}

// probersPerNode reaches the controller as set and is written only off its default (an image before
// 3.0.0 exits on the key), and the 2.5.2 knobs a carried-over values file holds at their defaults
// render without ever reaching config.yaml.
func TestHelmRenderedSparseTopologyLoads(t *testing.T) {
	sparse := []string{"--set", "topology.mode=sparse"}
	for _, tc := range []struct {
		name string
		args []string
		want int
	}{
		{"defaults", sparse, DefaultProbersPerNode},
		{"no flags: the chart defaults are sparse", nil, DefaultProbersPerNode},
		{"probersPerNode 4", append(sparse, "--set", "topology.sparse.probersPerNode=4"), 4},
		{"probersPerNode 6, the default spelled out", append(sparse, "--set", "topology.sparse.probersPerNode=6"), 6},
		{"2.5.2 knobs at their defaults", append(sparse, "--set", "topology.sparse.ringDegree=2",
			"--set", "topology.sparse.zoneChords=2"), DefaultProbersPerNode},
	} {
		t.Run(tc.name, func(t *testing.T) {
			got, raw := renderTopology(t, tc.args...)
			if got.Mode != TopologyModeSparse || got.Sparse.ProbersPerNode != tc.want {
				t.Errorf("loaded %+v, want sparse with probersPerNode %d", got, tc.want)
			}
			for _, key := range []string{"ringDegree", "zoneChords"} {
				if v, ok := raw[key]; ok {
					t.Errorf("the chart rendered topology.sparse.%s (%v), a key 3.0.0 no longer reads", key, v)
				}
			}
			if got.Sparse.AutoThreshold != 76 {
				t.Errorf("chart default topology.sparse.autoThreshold = %d, want 76 (full mesh through 75 nodes)", got.Sparse.AutoThreshold)
			}
			if _, ok := raw["probersPerNode"]; ok != (tc.want != DefaultProbersPerNode) {
				t.Errorf("topology.sparse.probersPerNode rendered = %v for %d, want it only off the default", ok, tc.want)
			}
		})
	}
}

package config

import (
	"os"
	"path/filepath"
	"strings"
	"testing"
)

func TestDefaultConfigTopologyIsFullMesh(t *testing.T) {
	cfg := DefaultConfig()

	if cfg.Topology.Mode != TopologyModeFull {
		t.Errorf("default topology.mode = %q, want %q", cfg.Topology.Mode, TopologyModeFull)
	}
	if DefaultProbersPerNode != 6 || cfg.Topology.Sparse.ProbersPerNode != DefaultProbersPerNode {
		t.Errorf("default topology.sparse.probersPerNode = %d (DefaultProbersPerNode %d), want 6",
			cfg.Topology.Sparse.ProbersPerNode, DefaultProbersPerNode)
	}
	if cfg.Topology.Sparse.AutoThreshold != 0 {
		t.Errorf("default topology.sparse.autoThreshold = %d, want 0", cfg.Topology.Sparse.AutoThreshold)
	}
}

func TestLoadTopologyFromFile(t *testing.T) {
	content := `
topology:
  mode: sparse
  sparse:
    probersPerNode: 8
    autoThreshold: 20
`
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	loader := NewLoader(path)
	if err := loader.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	cfg := loader.Get()

	if cfg.Topology.Mode != TopologyModeSparse {
		t.Errorf("topology.mode = %q, want %q", cfg.Topology.Mode, TopologyModeSparse)
	}
	if cfg.Topology.Sparse.ProbersPerNode != 8 {
		t.Errorf("topology.sparse.probersPerNode = %d, want 8", cfg.Topology.Sparse.ProbersPerNode)
	}
	if cfg.Topology.Sparse.AutoThreshold != 20 {
		t.Errorf("topology.sparse.autoThreshold = %d, want 20", cfg.Topology.Sparse.AutoThreshold)
	}
}

// TestLoadTopologyPartialSparseKeepsDefaults pins that switching the mode alone keeps the
// documented sparse default (probersPerNode 6), so `mode: sparse` is usable on its own.
func TestLoadTopologyPartialSparseKeepsDefaults(t *testing.T) {
	content := "topology:\n  mode: sparse\n"
	dir := t.TempDir()
	path := filepath.Join(dir, "config.yaml")
	if err := os.WriteFile(path, []byte(content), 0o600); err != nil {
		t.Fatal(err)
	}

	loader := NewLoader(path)
	if err := loader.Load(); err != nil {
		t.Fatalf("Load: %v", err)
	}
	if got := loader.Get().Topology.Sparse.ProbersPerNode; got != 6 {
		t.Errorf("sparse default not preserved: probersPerNode %d", got)
	}
}

func TestTopologyValidation(t *testing.T) {
	sparse := func(probers int) func(*Config) {
		return func(c *Config) {
			c.Topology.Mode = "sparse"
			c.Topology.Sparse.ProbersPerNode = probers
		}
	}
	tests := []struct {
		name    string
		modify  func(*Config)
		wantErr bool
	}{
		{name: "empty mode is accepted as full", modify: func(c *Config) { c.Topology.Mode = "" }},
		{name: "mode full", modify: func(c *Config) { c.Topology.Mode = "full" }},
		{name: "mode sparse with defaults", modify: func(c *Config) { c.Topology.Mode = "sparse" }},
		{name: "mode is case-insensitive", modify: func(c *Config) { c.Topology.Mode = "Sparse" }},
		{name: "unknown mode is refused", modify: func(c *Config) { c.Topology.Mode = "mesh" }, wantErr: true},
		{name: "probersPerNode 2, the lower bound", modify: sparse(2)},
		{name: "probersPerNode 16, the upper bound", modify: sparse(16)},
		{name: "probersPerNode 6", modify: sparse(6)},
		// Half of the probers come from each permutation, so an odd number cannot be planned.
		{name: "probersPerNode odd", modify: sparse(5), wantErr: true},
		{name: "probersPerNode 1", modify: sparse(1), wantErr: true},
		{name: "probersPerNode 0", modify: sparse(0), wantErr: true},
		{name: "probersPerNode negative", modify: sparse(-2), wantErr: true},
		{name: "probersPerNode above the bound", modify: sparse(18), wantErr: true},
		{
			name: "sparse negative autoThreshold is refused",
			modify: func(c *Config) {
				c.Topology.Mode = "sparse"
				c.Topology.Sparse.AutoThreshold = -5
			},
			wantErr: true,
		},
		{
			name: "full mode does not validate the unused sparse block",
			modify: func(c *Config) {
				c.Topology.Mode = "full"
				c.Topology.Sparse.ProbersPerNode = 3
			},
		},
	}

	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			tt.modify(cfg)

			loader := &Loader{}
			err := loader.validate(cfg)
			if tt.wantErr && err == nil {
				t.Error("expected a validation error, got nil")
			}
			if !tt.wantErr && err != nil {
				t.Errorf("unexpected validation error: %v", err)
			}
			if err != nil && strings.HasPrefix(tt.name, "probersPerNode") && !strings.Contains(err.Error(), "topology.sparse.probersPerNode") {
				t.Errorf("refusal %q does not name topology.sparse.probersPerNode", err)
			}
		})
	}
}

/*
topology.sparse.ringDegree and zoneChords shaped the 2.5.2 plan (a ring by name plus zone chords);
3.0.0 plans hashed permutations sized by probersPerNode and reads neither. A tuned value would be
dropped in silence, so anything but the old default refuses to start, in any mode, and names the
successor. The old default is what a carried-over 2.5.2 config holds: it loads with one warning per
key and changes nothing.
*/
func TestRemovedSparseKnobs(t *testing.T) {
	for _, tc := range []struct {
		name, yaml string
		wantErr    string
		warns      []string
	}{
		{name: "ringDegree tuned", yaml: "topology:\n  mode: sparse\n  sparse:\n    ringDegree: 3\n",
			wantErr: "topology.sparse.ringDegree"},
		{name: "zoneChords off", yaml: "topology:\n  mode: sparse\n  sparse:\n    zoneChords: 0\n",
			wantErr: "topology.sparse.zoneChords"},
		{name: "zoneChords tuned in full mode", yaml: "topology:\n  sparse:\n    zoneChords: 64\n",
			wantErr: "topology.sparse.zoneChords"},
		{name: "ringDegree tuned beside probersPerNode",
			yaml:    "topology:\n  mode: sparse\n  sparse:\n    probersPerNode: 6\n    ringDegree: 1\n",
			wantErr: "topology.sparse.ringDegree"},
		{name: "both at the 2.5.2 defaults",
			yaml:  "topology:\n  mode: sparse\n  sparse:\n    ringDegree: 2\n    zoneChords: 2\n    autoThreshold: 12\n",
			warns: []string{"topology.sparse.ringDegree", "topology.sparse.zoneChords"}},
		{name: "ringDegree at the default in full mode", yaml: "topology:\n  sparse:\n    ringDegree: 2\n",
			warns: []string{"topology.sparse.ringDegree"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			logs := captureLog(t)
			loader := NewLoader(writeConfig(t, tc.yaml))
			err := loader.Load()
			if tc.wantErr != "" {
				if err == nil {
					t.Fatal("a tuned 2.5.2 sparse knob loaded: it would be ignored without a word")
				}
				for _, want := range []string{tc.wantErr, "topology.sparse.probersPerNode"} {
					if !strings.Contains(err.Error(), want) {
						t.Errorf("refusal %q does not name %s", err, want)
					}
				}
				return
			}
			if err != nil {
				t.Fatalf("the 2.5.2 defaults must keep loading: %v", err)
			}
			out := logs.String()
			if n := strings.Count(out, "level=WARN"); n != len(tc.warns) {
				t.Errorf("want %d warnings, got %d:\n%s", len(tc.warns), n, out)
			}
			for _, key := range tc.warns {
				if !strings.Contains(out, key) {
					t.Errorf("no warning names %s:\n%s", key, out)
				}
			}
			if got := loader.Get().Topology.Sparse.ProbersPerNode; got != DefaultProbersPerNode {
				t.Errorf("probersPerNode = %d with the old keys set, want the default %d untouched", got, DefaultProbersPerNode)
			}
		})
	}
}

// A sparse config without the old keys says nothing about them.
func TestSparseWithoutRemovedKnobsNoWarning(t *testing.T) {
	logs := captureLog(t)
	if err := NewLoader(writeConfig(t, "topology:\n  mode: sparse\n  sparse:\n    probersPerNode: 6\n")).Load(); err != nil {
		t.Fatal(err)
	}
	if out := logs.String(); strings.Contains(out, "level=WARN") {
		t.Errorf("a config without ringDegree or zoneChords warned:\n%s", out)
	}
}

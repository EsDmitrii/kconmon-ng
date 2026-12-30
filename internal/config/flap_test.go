package config

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

// agent.flap.minBreakRounds (card misc P9a): 5 when left out, any count from 1, refused below.
func TestAgentFlapMinBreakRounds(t *testing.T) {
	cases := []struct {
		name, yaml string
		want       int
		err        string
	}{
		{name: "left out", yaml: "agent:\n  zone: z1\n", want: DefaultMinBreakRounds},
		{name: "set", yaml: "agent:\n  flap:\n    minBreakRounds: 3\n", want: 3},
		{name: "one", yaml: "agent:\n  flap:\n    minBreakRounds: 1\n", want: 1},
		{name: "zero", yaml: "agent:\n  flap:\n    minBreakRounds: 0\n", err: "agent.flap.minBreakRounds must be at least 1"},
		{name: "unknown key", yaml: "agent:\n  flap:\n    minBreakRound: 3\n", err: "minBreakRound"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			loader := NewLoader(writeConfig(t, tc.yaml))
			err := loader.Load()
			if tc.err != "" {
				if err == nil || !strings.Contains(err.Error(), tc.err) {
					t.Fatalf("Load() = %v, want an error naming %q", err, tc.err)
				}
				return
			}
			if err != nil {
				t.Fatalf("Load(): %v", err)
			}
			if got := loader.Get().Agent.Flap.MinBreakRounds; got != tc.want {
				t.Errorf("agent.flap.minBreakRounds = %d, want %d", got, tc.want)
			}
		})
	}
	if DefaultConfig().Agent.Flap.MinBreakRounds != 5 {
		t.Errorf("the default is %d, card misc B4 says 5", DefaultConfig().Agent.Flap.MinBreakRounds)
	}
}

// agent.flap.minBreakRounds through the chart: the default renders no agent block (an agent before
// 3.0.0 refuses the key), any other value reaches the agent as set.
func TestHelmRenderedMinBreakRounds(t *testing.T) {
	helm := helmBinary(t)
	for _, tc := range []struct {
		set   []string
		want  int
		block bool
	}{
		{nil, DefaultMinBreakRounds, false},
		{[]string{"--set", "agent.flap.minBreakRounds=5"}, 5, false},
		{[]string{"--set", "agent.flap.minBreakRounds=3"}, 3, true},
		{[]string{"--set", "agent.flap.minBreakRounds=12"}, 12, true},
	} {
		args := append([]string{"template", filepath.Join("..", "..", "charts", "kconmon-ng")}, tc.set...)
		out, err := exec.CommandContext(t.Context(), helm, args...).CombinedOutput()
		if err != nil {
			t.Fatalf("helm template %v: %v\n%s", tc.set, err, out)
		}
		cfgYAML := extractConfigMapConfig(t, string(out))
		loader := NewLoader(writeConfig(t, cfgYAML))
		if err := loader.Load(); err != nil {
			t.Fatalf("%v: rendered config does not load: %v\n%s", tc.set, err, cfgYAML)
		}
		if got := loader.Get().Agent.Flap.MinBreakRounds; got != tc.want {
			t.Errorf("%v: minBreakRounds %d, want %d", tc.set, got, tc.want)
		}
		if block := strings.Contains(cfgYAML, "minBreakRounds"); block != tc.block {
			t.Errorf("%v: config.yaml carries minBreakRounds: %v, want %v\n%s", tc.set, block, tc.block, cfgYAML)
		}
	}
}

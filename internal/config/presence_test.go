package config

import (
	"strings"
	"testing"
	"time"
)

func TestDefaultConfigPresenceKeys(t *testing.T) {
	c := DefaultConfig().Controller
	if c.AgentPodSelector != "" {
		t.Errorf("controller.agentPodSelector default = %q, want empty (no pod watcher)", c.AgentPodSelector)
	}
	if c.StateConfigMap.Name != DefaultStateConfigMapName {
		t.Errorf("controller.stateConfigMap.name default = %q, want %q", c.StateConfigMap.Name, DefaultStateConfigMapName)
	}
}

func TestLoadPresenceKeysFromFile(t *testing.T) {
	content := `
controller:
  agentPodSelector: "app.kubernetes.io/name=kconmon-ng,app.kubernetes.io/component=agent"
  stateConfigMap:
    name: kc-state
`
	loader := NewLoader(writeConfig(t, content))
	if err := loader.Load(); err != nil {
		t.Fatal(err)
	}
	c := loader.Get().Controller
	if c.AgentPodSelector != "app.kubernetes.io/name=kconmon-ng,app.kubernetes.io/component=agent" {
		t.Errorf("controller.agentPodSelector = %q", c.AgentPodSelector)
	}
	if c.StateConfigMap.Name != "kc-state" {
		t.Errorf("controller.stateConfigMap.name = %q, want kc-state", c.StateConfigMap.Name)
	}
}

// The chart hands both keys to the controller container as env, so the shared config.yaml (which
// agents older than 3.0.0 decode strictly) never carries them.
func TestPresenceKeysEnvOverrides(t *testing.T) {
	t.Setenv("KCONMON_NG_AGENT_POD_SELECTOR", "app=env")
	t.Setenv("KCONMON_NG_STATE_CONFIGMAP", "env-state")
	content := `
controller:
  agentPodSelector: "app=file"
  stateConfigMap:
    name: file-state
`
	loader := NewLoader(writeConfig(t, content))
	if err := loader.Load(); err != nil {
		t.Fatal(err)
	}
	c := loader.Get().Controller
	if c.AgentPodSelector != "app=env" {
		t.Errorf("controller.agentPodSelector = %q, want env override app=env", c.AgentPodSelector)
	}
	if c.StateConfigMap.Name != "env-state" {
		t.Errorf("controller.stateConfigMap.name = %q, want env override env-state", c.StateConfigMap.Name)
	}
}

func TestAgentPodSelectorMustParse(t *testing.T) {
	tests := []struct {
		selector string
		wantErr  bool
	}{
		{"", false},
		{"app.kubernetes.io/name=kconmon-ng,app.kubernetes.io/instance=t,app.kubernetes.io/component=agent", false},
		{"app in (a,b),tier!=web", false},
		{"=agent", true},
		{"app=a b", true},
		{"app=(", true},
		{"Bad Key=x", true},
		// Parses, but selects every pod in the namespace: the watcher would track foreign pods as agents.
		{" ", true},
	}
	for _, tt := range tests {
		t.Run(tt.selector, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Controller.AgentPodSelector = tt.selector
			err := NewLoader("").validate(cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validate(%q) error = %v, wantErr %v", tt.selector, err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "controller.agentPodSelector") {
				t.Errorf("error %q does not name controller.agentPodSelector", err)
			}
		})
	}
}

func TestStateConfigMapNameMustBeAnObjectName(t *testing.T) {
	tests := []struct {
		name    string
		wantErr bool
	}{
		{"kconmon-ng-controller-state", false},
		{"kc.state", false},
		{"", true},
		{"Kc-State", true},
		{"kc_state", true},
		{strings.Repeat("a", 254), true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			cfg := DefaultConfig()
			cfg.Controller.StateConfigMap.Name = tt.name
			err := NewLoader("").validate(cfg)
			if (err != nil) != tt.wantErr {
				t.Fatalf("validate(%q) error = %v, wantErr %v", tt.name, err, tt.wantErr)
			}
			if err != nil && !strings.Contains(err.Error(), "controller.stateConfigMap.name") {
				t.Errorf("error %q does not name controller.stateConfigMap.name", err)
			}
		})
	}
}

// controller.presence.departureBound arrives as env like the other controller-only keys: 30m by
// default, refused below 20m plus one presence grace and when it does not parse.
func TestDepartureBound(t *testing.T) {
	if b := DefaultConfig().Controller.Presence.DepartureBound; b != 30*time.Minute {
		t.Errorf("default departure bound %v, want 30m", b)
	}
	if MinDepartureBound != 20*time.Minute+30*time.Second {
		t.Errorf("MinDepartureBound %v, want 20m30s", MinDepartureBound)
	}
	for _, tc := range []struct {
		env     string
		want    time.Duration
		wantErr bool
	}{
		{"45m", 45 * time.Minute, false},
		{"20m30s", 20*time.Minute + 30*time.Second, false},
		{"20m29s", 0, true},
		{"0", 0, true},
		{"30", 0, true},
		{"soon", 0, true},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv("KCONMON_NG_DEPARTURE_BOUND", tc.env)
			loader := NewLoader(writeConfig(t, "controller:\n  agentTtl: 30s\n"))
			err := loader.Load()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Load with KCONMON_NG_DEPARTURE_BOUND=%s: %v, wantErr %v", tc.env, err, tc.wantErr)
			}
			if err != nil {
				if !strings.Contains(err.Error(), "controller.presence.departureBound") {
					t.Errorf("error %q does not name the key", err)
				}
				return
			}
			if got := loader.Get().Controller.Presence.DepartureBound; got != tc.want {
				t.Errorf("departure bound %v, want %v", got, tc.want)
			}
		})
	}
}

// controller.callerBinding arrives as env: node by default, one of strict, node and off, anything
// else refused.
func TestCallerBinding(t *testing.T) {
	if b := DefaultConfig().Controller.CallerBinding; b != CallerBindingNode {
		t.Errorf("default caller binding %q, want node", b)
	}
	for _, tc := range []struct {
		env     string
		wantErr bool
	}{
		{"strict", false},
		{"node", false},
		{"off", false},
		{"Strict", true},
		{"loose", true},
	} {
		t.Run(tc.env, func(t *testing.T) {
			t.Setenv("KCONMON_NG_CALLER_BINDING", tc.env)
			loader := NewLoader(writeConfig(t, "controller:\n  agentTtl: 30s\n"))
			err := loader.Load()
			if (err != nil) != tc.wantErr {
				t.Fatalf("Load with KCONMON_NG_CALLER_BINDING=%s: %v, wantErr %v", tc.env, err, tc.wantErr)
			}
			if err != nil {
				if !strings.Contains(err.Error(), "controller.callerBinding") {
					t.Errorf("error %q does not name the key", err)
				}
				return
			}
			if got := loader.Get().Controller.CallerBinding; got != tc.env {
				t.Errorf("caller binding %q, want %q", got, tc.env)
			}
		})
	}
}

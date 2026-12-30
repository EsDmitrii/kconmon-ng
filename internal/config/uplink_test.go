package config

import (
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// renderUplink renders the chart with args and loads the shared config.yaml from it.
func renderUplink(t *testing.T, args ...string) (UplinkCheckerConfig, string) {
	t.Helper()
	out, err := exec.CommandContext(t.Context(), helmBinary(t),
		append([]string{"template", filepath.Join("..", "..", "charts", "kconmon-ng")}, args...)...).CombinedOutput()
	if err != nil {
		t.Fatalf("helm template %v failed: %v\n%s", args, err, out)
	}
	cfgYAML := extractConfigMapConfig(t, string(out))
	loader := NewLoader(writeConfig(t, cfgYAML))
	if err := loader.Load(); err != nil {
		t.Fatalf("rendered config failed strict validation: %v\nconfig:\n%s", err, cfgYAML)
	}
	return loader.Get().Checkers.Uplink, cfgYAML
}

// The default render writes no uplink block (an agent before 3.0.0 exits on the key) and loads as
// the compiled defaults; anchors and tuned keys reach the agent as set.
func TestHelmRenderedUplinkLoads(t *testing.T) {
	d := DefaultConfig().Checkers.Uplink
	got, cfgYAML := renderUplink(t)
	if strings.Contains(cfgYAML, "uplink") {
		t.Errorf("the default render writes the uplink block:\n%s", cfgYAML)
	}
	if !got.Enabled || got.Interval != d.Interval || got.Packets != 10 || got.Gateway.Discovery != "auto" || len(got.Anchors) != 0 {
		t.Errorf("default render loaded as %+v", got)
	}

	got, cfgYAML = renderUplink(t,
		"--set-json", `config.checkers.uplink.anchors=[{"name":"cloudflare","address":"1.1.1.1"},{"name":"hetzner","address":"185.12.64.1"}]`,
		"--set", "config.checkers.uplink.gateway.discovery=off",
		"--set", "config.checkers.uplink.packets=20",
		"--set", "config.checkers.uplink.interval=10s")
	if len(got.Anchors) != 2 || got.Anchors[1] != (UplinkAnchor{Name: "hetzner", Address: "185.12.64.1"}) ||
		got.Gateway.Discovery != "off" || got.Packets != 20 || got.Interval != 10*time.Second ||
		got.PacketGap != d.PacketGap || got.ProbeTimeout != d.ProbeTimeout {
		t.Errorf("tuned render loaded as %+v\n%s", got, cfgYAML)
	}

	if got, _ := renderUplink(t, "--set", "config.checkers.uplink.enabled=false"); got.Enabled {
		t.Error("enabled=false rendered an enabled checker")
	}
}

func TestValidateUplink(t *testing.T) {
	ok := DefaultConfig().Checkers.Uplink
	for _, tc := range []struct {
		name string
		mod  func(*UplinkCheckerConfig)
		want string
	}{
		{"defaults", func(*UplinkCheckerConfig) {}, ""},
		{"off skips the rest", func(u *UplinkCheckerConfig) { u.Enabled = false; u.Packets = 0 }, ""},
		{"zero gap", func(u *UplinkCheckerConfig) { u.PacketGap = 0 }, "packetGap"},
		{"burst past the interval", func(u *UplinkCheckerConfig) { u.Packets = 100; u.PacketGap = 50 * time.Millisecond }, "below checkers.uplink.interval"},
		{"packets", func(u *UplinkCheckerConfig) { u.Packets = 101 }, "packets"},
		{"discovery", func(u *UplinkCheckerConfig) { u.Gateway.Discovery = "magic" }, "discovery"},
		{"anchor named gateway", func(u *UplinkCheckerConfig) { u.Anchors = []UplinkAnchor{{Name: "gateway", Address: "1.1.1.1"}} }, "gateway's target label"},
		{"anchor without a name", func(u *UplinkCheckerConfig) { u.Anchors = []UplinkAnchor{{Address: "1.1.1.1"}} }, "name is empty"},
		{"duplicate anchor", func(u *UplinkCheckerConfig) {
			u.Anchors = []UplinkAnchor{{Name: "a", Address: "1.1.1.1"}, {Name: "a", Address: "8.8.8.8"}}
		}, "used twice"},
		{"anchor by host name", func(u *UplinkCheckerConfig) { u.Anchors = []UplinkAnchor{{Name: "a", Address: "one.one.one.one"}} }, "must be an IP"},
		{"loopback anchor", func(u *UplinkCheckerConfig) { u.Anchors = []UplinkAnchor{{Name: "a", Address: "127.0.0.1"}} }, "not an address past"},
		{"ipv6 anchor", func(u *UplinkCheckerConfig) { u.Anchors = []UplinkAnchor{{Name: "a", Address: "2606:4700:4700::1111"}} }, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			u := ok
			u.Anchors = nil
			tc.mod(&u)
			err := validateUplink(&u)
			switch {
			case tc.want == "" && err != nil:
				t.Fatalf("unexpected %v", err)
			case tc.want != "" && (err == nil || !strings.Contains(err.Error(), tc.want)):
				t.Fatalf("got %v, want %q", err, tc.want)
			}
		})
	}
}

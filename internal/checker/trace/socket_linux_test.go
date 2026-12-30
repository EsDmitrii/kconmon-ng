//go:build linux

package trace

import (
	"errors"
	"net/netip"
	"os"
	"syscall"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Run in a non-root container with KCONMON_TEST_PING=icmp when the GID
// is in ping_group_range, or udp when excluded. TTL 1 expires at the
// container bridge, so the router test needs no external responder.
func TestLinuxPingAndErrorQueue(t *testing.T) {
	want := os.Getenv("KCONMON_TEST_PING")
	if want == "" {
		t.Skip("requires a configured Linux container bridge")
	}
	if os.Geteuid() == 0 {
		t.Fatal("requires non-root user")
	}
	local := netip.MustParseAddr("127.0.0.1")
	sock, err := openSocket(local, model.TraceModeICMP, 64)
	if err == nil {
		_ = sock.close()
	}
	if want == model.TraceModeUDP {
		if !errors.Is(err, syscall.EACCES) {
			t.Fatalf("excluded GID: got %v, want EACCES", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	cfg := Config{MaxHops: 1, Cycles: 1, Interval: 100 * time.Millisecond, Size: 64, Timeout: time.Second}
	for _, mode := range []string{"", model.TraceModeUDP} {
		cfg.Mode = mode
		expected := mode
		if mode == "" {
			expected = want
		}
		res, runErr := New().Run(t.Context(), local, cfg)
		if runErr != nil || res.Mode != expected || !res.Reached || len(res.Hops) != 1 || res.Hops[0].Address != local.String() || res.Hops[0].Received != 1 {
			t.Fatalf("loopback, want %s: %+v, %v", expected, res, runErr)
		}
		t.Logf("loopback %s: %+v", expected, res.Hops)
		router, runErr := New().Run(t.Context(), netip.MustParseAddr("192.0.2.1"), cfg)
		if runErr != nil || router.Mode != expected || router.Reached || len(router.Hops) != 1 || router.Hops[0].Received != 1 || router.Hops[0].Address == "" {
			t.Fatalf("TTL 1, want %s Time Exceeded: %+v, %v", expected, router, runErr)
		}
		t.Logf("router %s: %+v", expected, router.Hops)
		if expected == model.TraceModeUDP {
			break
		}
	}
}

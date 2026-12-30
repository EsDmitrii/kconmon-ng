//go:build linux

package uplink

import (
	"errors"
	"net/netip"
	"os"
	"syscall"
	"testing"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func TestLinuxPingBurst(t *testing.T) {
	mode := os.Getenv("KCONMON_TEST_PING")
	if mode == "" {
		t.Skip("requires a configured ping_group_range")
	}
	if os.Geteuid() == 0 {
		t.Fatal("requires non-root user")
	}
	dst := netip.MustParseAddr("127.0.0.1")
	conn, err := openPing(dst)
	if err == nil {
		_ = conn.close()
	}
	if mode == "udp" {
		if !errors.Is(err, syscall.EACCES) {
			t.Fatalf("excluded GID: got %v, want EACCES", err)
		}
	} else if err != nil {
		t.Fatal(err)
	}
	c := New(baseConfig(), Env{HostNetwork: true})
	got := c.probe(t.Context(), target{kind: model.UplinkKindGateway, addr: dst})
	t.Logf("ping burst: %+v", got)
	if mode == "udp" {
		if got.State != model.UplinkStateSocketDenied || got.Counted || !c.denied() {
			t.Fatal("denied ping must back off without counting loss")
		}
		return
	}
	if !got.Counted || got.Received != got.Sent || got.Sent == 0 {
		t.Fatal("loopback ping burst failed")
	}
}

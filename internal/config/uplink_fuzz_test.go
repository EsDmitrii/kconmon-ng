package config

import (
	"net/netip"
	"testing"
	"time"
)

func FuzzUplinkConfig(f *testing.F) {
	f.Add("auto", "edge", "192.0.2.1", "other")
	f.Add("route", "gateway", "::1", "gateway")
	f.Add("off", "v6", "2001:db8::1", "v6")
	f.Add("trace", "edge", "fe80::1%en0", "v6")
	f.Fuzz(func(t *testing.T, mode, name, address, other string) {
		u := UplinkCheckerConfig{Enabled: true, Interval: time.Minute, Packets: 10, PacketGap: time.Millisecond, ProbeTimeout: time.Second,
			Gateway: UplinkGatewayConfig{Discovery: mode}, Anchors: []UplinkAnchor{{Name: name, Address: address}, {Name: other, Address: "192.0.2.2"}}}
		ip, err := netip.ParseAddr(address)
		validName := func(s string) bool { return len(s) > 0 && len(s) <= 63 && s != "gateway" }
		want := (mode == "auto" || mode == "route" || mode == "trace" || mode == "off") && name != other && validName(name) && validName(other) && err == nil && ip.Zone() == "" && !ip.IsLoopback() && !ip.IsUnspecified() && !ip.IsLinkLocalUnicast() && !ip.IsMulticast()
		if err := validateUplink(&u); (err == nil) != want {
			t.Fatalf("want valid=%v, got %v", want, err)
		}
	})
}

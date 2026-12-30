package config

import (
	"fmt"
	"math"
	"net/netip"
	"time"
)

// UplinkCheckerConfig is checkers.uplink: ICMP bursts to the node's gateway and to the anchors, the
// UDP burst's shape (packets packetGap apart, one deadline probeTimeout after the last send).
type UplinkCheckerConfig struct {
	Enabled      bool                `yaml:"enabled"`
	Interval     time.Duration       `yaml:"interval"`
	Packets      int                 `yaml:"packets"`
	PacketGap    time.Duration       `yaml:"packetGap"`
	ProbeTimeout time.Duration       `yaml:"probeTimeout"`
	Gateway      UplinkGatewayConfig `yaml:"gateway"`
	Anchors      []UplinkAnchor      `yaml:"anchors"`
}

// UplinkGatewayConfig: discovery is auto (route under hostNetwork, trace in the pod network), route,
// trace or off (an egress-gateway cluster, where the pod's first router belongs to another node).
type UplinkGatewayConfig struct {
	Discovery string `yaml:"discovery"`
}

// UplinkAnchor is an address past the uplink. Its series are labelled by name, never by address.
type UplinkAnchor struct {
	Name    string `yaml:"name"`
	Address string `yaml:"address"`
}

var uplinkDiscoveryModes = []string{"auto", "route", "trace", "off"}

// maxUplinkAnchorName bounds an anchor's name, a label value of every uplink series.
const maxUplinkAnchorName = 63

func validateUplink(u *UplinkCheckerConfig) error {
	if !u.Enabled {
		return nil
	}
	if err := validateInterval("uplink", u.Interval); err != nil {
		return err
	}
	if err := validateTimeout("checkers.uplink.probeTimeout", u.ProbeTimeout); err != nil {
		return err
	}
	if u.Packets < 1 || u.Packets > maxUDPPackets {
		return fmt.Errorf("checkers.uplink.packets must be between 1 and %d, got %d", maxUDPPackets, u.Packets)
	}
	// A gap of zero would make every burst late: lateness is measured in gaps.
	if u.PacketGap <= 0 {
		return fmt.Errorf("checkers.uplink.packetGap must be > 0 when the checker is enabled, got %v", u.PacketGap)
	}
	burst := time.Duration(math.MaxInt64)
	if u.PacketGap <= (math.MaxInt64-u.ProbeTimeout)/time.Duration(u.Packets) {
		burst = time.Duration(u.Packets)*u.PacketGap + u.ProbeTimeout
	}
	if burst >= u.Interval {
		return fmt.Errorf("checkers.uplink.packets x checkers.uplink.packetGap + checkers.uplink.probeTimeout (%d x %v + %v) "+
			"must be below checkers.uplink.interval (%v)", u.Packets, u.PacketGap, u.ProbeTimeout, u.Interval)
	}
	valid := false
	for _, m := range uplinkDiscoveryModes {
		valid = valid || u.Gateway.Discovery == m
	}
	if !valid {
		return fmt.Errorf("checkers.uplink.gateway.discovery must be one of %v, got %q", uplinkDiscoveryModes, u.Gateway.Discovery)
	}
	seen := make(map[string]bool, len(u.Anchors))
	for i, a := range u.Anchors {
		key := fmt.Sprintf("checkers.uplink.anchors[%d]", i)
		switch {
		case a.Name == "":
			return fmt.Errorf("%s.name is empty", key)
		case a.Name == "gateway":
			return fmt.Errorf("%s.name %q is the gateway's target label; name the anchor otherwise", key, a.Name)
		case len(a.Name) > maxUplinkAnchorName:
			return fmt.Errorf("%s.name is %d bytes, more than %d", key, len(a.Name), maxUplinkAnchorName)
		case seen[a.Name]:
			return fmt.Errorf("%s.name %q is used twice", key, a.Name)
		}
		seen[a.Name] = true
		addr, err := netip.ParseAddr(a.Address)
		if err != nil || addr.Zone() != "" {
			return fmt.Errorf("%s.address %q must be an IP address", key, a.Address)
		}
		if addr.IsUnspecified() || addr.IsLoopback() || addr.IsLinkLocalUnicast() || addr.IsMulticast() {
			return fmt.Errorf("%s.address %q is not an address past the uplink", key, a.Address)
		}
	}
	return nil
}

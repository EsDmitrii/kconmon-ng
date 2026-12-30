//go:build !linux

package uplink

import (
	"errors"
	"net/netip"
)

func routeGateway(netip.Addr) (netip.Addr, error) {
	return netip.Addr{}, errors.New("uplink: route lookup needs Linux netlink")
}

//go:build !linux

package trace

import "net/netip"

func openSocket(netip.Addr, string, int) (socket, error) { return nil, ErrUnsupported }

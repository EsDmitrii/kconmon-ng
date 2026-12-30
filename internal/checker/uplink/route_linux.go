//go:build linux

package uplink

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"sync/atomic"

	"golang.org/x/sys/unix"
)

var routeSeq atomic.Uint32

// routeGateway asks the kernel (RTM_GETROUTE, no capability) which next hop it uses toward dst,
// policy routing included. The zero Addr with a nil error is a destination on a link of this host.
func routeGateway(dst netip.Addr) (netip.Addr, error) {
	dst = dst.Unmap()
	seq := routeSeq.Add(1)
	fd, err := unix.Socket(unix.AF_NETLINK, unix.SOCK_RAW|unix.SOCK_CLOEXEC, unix.NETLINK_ROUTE)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("netlink socket: %w", err)
	}
	defer func() { _ = unix.Close(fd) }()
	tv := unix.Timeval{Sec: 1}
	if err = unix.SetsockoptTimeval(fd, unix.SOL_SOCKET, unix.SO_RCVTIMEO, &tv); err != nil {
		return netip.Addr{}, fmt.Errorf("netlink socket: %w", err)
	}
	if err = unix.Sendto(fd, routeRequest(dst, seq), 0, &unix.SockaddrNetlink{Family: unix.AF_NETLINK}); err != nil {
		return netip.Addr{}, fmt.Errorf("netlink RTM_GETROUTE: %w", err)
	}
	buf := make([]byte, 8192)
	n, _, err := unix.Recvfrom(fd, buf, 0)
	if err != nil {
		return netip.Addr{}, fmt.Errorf("netlink RTM_GETROUTE reply: %w", err)
	}
	return parseRouteGateway(buf[:n], seq)
}

func routeRequest(dst netip.Addr, seq uint32) []byte {
	family, bits := uint8(unix.AF_INET), uint8(32)
	if dst.Is6() {
		family, bits = unix.AF_INET6, 128
	}
	addr := dst.AsSlice()
	attr := binary.NativeEndian.AppendUint16(nil, uint16(unix.SizeofRtAttr+len(addr))) //nolint:gosec // G115: 16 bytes at most
	attr = binary.NativeEndian.AppendUint16(attr, unix.RTA_DST)
	attr = append(attr, addr...)
	b := binary.NativeEndian.AppendUint32(nil, uint32(unix.SizeofNlMsghdr+unix.SizeofRtMsg+len(attr))) //nolint:gosec // G115: under 64 bytes
	b = binary.NativeEndian.AppendUint16(b, unix.RTM_GETROUTE)
	b = binary.NativeEndian.AppendUint16(b, unix.NLM_F_REQUEST)
	b = binary.NativeEndian.AppendUint32(b, seq)
	b = binary.NativeEndian.AppendUint32(b, 0)
	b = append(b, family, bits, 0, 0, 0, 0, 0, 0)
	b = binary.NativeEndian.AppendUint32(b, 0)
	return append(b, attr...)
}

var errRouteMalformed = errors.New("malformed netlink route reply")

// parseRouteGateway reads RTA_GATEWAY off the RTM_NEWROUTE answering seq; for a multipath route the
// first next hop's gateway.
func parseRouteGateway(b []byte, seq uint32) (netip.Addr, error) {
	for len(b) >= unix.SizeofNlMsghdr {
		msgLen := int(binary.NativeEndian.Uint32(b[0:4]))
		if msgLen < unix.SizeofNlMsghdr || msgLen > len(b) {
			return netip.Addr{}, errRouteMalformed
		}
		typ, msgSeq := binary.NativeEndian.Uint16(b[4:6]), binary.NativeEndian.Uint32(b[8:12])
		body := b[unix.SizeofNlMsghdr:msgLen]
		b = b[min(align(msgLen), len(b)):]
		if msgSeq != seq {
			continue
		}
		switch typ {
		case unix.NLMSG_ERROR:
			if len(body) < 4 {
				return netip.Addr{}, errRouteMalformed
			}
			if code := int32(binary.NativeEndian.Uint32(body[0:4])); code != 0 { //nolint:gosec // G115: the errno is a negative int32 on the wire
				return netip.Addr{}, fmt.Errorf("netlink RTM_GETROUTE: %w", unix.Errno(-code)) //nolint:gosec // G115: -code is a small positive errno
			}
		case unix.RTM_NEWROUTE:
			if len(body) < unix.SizeofRtMsg {
				return netip.Addr{}, errRouteMalformed
			}
			return gatewayAttr(body[unix.SizeofRtMsg:])
		}
	}
	return netip.Addr{}, errRouteMalformed
}

func gatewayAttr(attrs []byte) (netip.Addr, error) {
	for len(attrs) >= unix.SizeofRtAttr {
		l := int(binary.NativeEndian.Uint16(attrs[0:2]))
		typ := binary.NativeEndian.Uint16(attrs[2:4])
		if l < unix.SizeofRtAttr || l > len(attrs) {
			return netip.Addr{}, errRouteMalformed
		}
		val := attrs[unix.SizeofRtAttr:l]
		attrs = attrs[min(align(l), len(attrs)):]
		switch typ {
		case unix.RTA_GATEWAY:
			if a, ok := netip.AddrFromSlice(val); ok {
				return a.Unmap(), nil
			}
			return netip.Addr{}, errRouteMalformed
		case unix.RTA_MULTIPATH:
			// struct rtnexthop (8 bytes) then its own attributes.
			if len(val) >= 8 {
				n := int(binary.NativeEndian.Uint16(val[0:2]))
				if n >= 8 && n <= len(val) {
					if gw, err := gatewayAttr(val[8:n]); err == nil && gw.IsValid() {
						return gw, nil
					}
				}
			}
		}
	}
	return netip.Addr{}, nil
}

func align(n int) int { return (n + unix.NLMSG_ALIGNTO - 1) &^ (unix.NLMSG_ALIGNTO - 1) }

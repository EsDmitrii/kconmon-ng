package trace

import (
	"encoding/binary"
	"net/netip"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// Linux ABI numbers, spelled out so the parser builds and is tested on every platform.
const (
	solIP       = 0  // SOL_IP
	solIPv6     = 41 // SOL_IPV6
	ipRecvErr   = 11 // IP_RECVERR
	ipv6RecvErr = 25 // IPV6_RECVERR

	afInet  = 2  // AF_INET
	afInet6 = 10 // AF_INET6 on Linux

	originICMP  = 2 // SO_EE_ORIGIN_ICMP
	originICMP6 = 3 // SO_EE_ORIGIN_ICMP6

	icmp4EchoRequest = 8
	icmp4EchoReply   = 0
	icmp4Unreachable = 3
	icmp4TimeExceed  = 11
	icmp6EchoRequest = 128
	icmp6EchoReply   = 129
	icmp6Unreachable = 1
	icmp6TimeExceed  = 3

	// sizeofExtendedErr is struct sock_extended_err; SO_EE_OFFENDER's sockaddr follows it.
	sizeofExtendedErr = 16
)

// UDP probes carry their id in the destination port, the only field a router quoting the RFC 792
// minimum (IP header + 8 bytes) is sure to return. Ports from traceroute's base, 128 cycles' worth.
const (
	udpBasePort = 33434
	udpIDSpace  = 128 * seqStride
	icmpIDSpace = 1 << 16
)

// extendedErr is the part of an IP_RECVERR / IPV6_RECVERR control message a trace reads.
type extendedErr struct {
	origin   uint8
	icmpType uint8
	icmpCode uint8
	offender netip.Addr
}

// parseExtendedErr reads struct sock_extended_err and the SO_EE_OFFENDER address after it from one
// control message. ok is false for any other control message or a truncated one.
func parseExtendedErr(level, typ int32, data []byte) (extendedErr, bool) {
	if (level != solIP || typ != ipRecvErr) && (level != solIPv6 || typ != ipv6RecvErr) {
		return extendedErr{}, false
	}
	if len(data) < sizeofExtendedErr+4 {
		return extendedErr{}, false
	}
	e := extendedErr{origin: data[4], icmpType: data[5], icmpCode: data[6]}
	sa := data[sizeofExtendedErr:]
	switch binary.NativeEndian.Uint16(sa[0:2]) {
	case afInet:
		if len(sa) < 8 {
			return extendedErr{}, false
		}
		e.offender = netip.AddrFrom4([4]byte(sa[4:8]))
	case afInet6:
		if len(sa) < 24 {
			return extendedErr{}, false
		}
		e.offender = netip.AddrFrom16([16]byte(sa[8:24])).Unmap()
	default:
		// SO_EE_ORIGIN_LOCAL and friends name no offender; such errors are not a hop's answer.
		return extendedErr{}, false
	}
	return e, true
}

// classify maps an ICMP error to a reply kind. Only Time Exceeded and Destination Unreachable
// are a hop's answer; anything else on the queue (a local error, Packet Too Big, Parameter
// Problem) is not and is dropped.
func classify(e extendedErr, dst netip.Addr) (replyKind, bool) {
	var exceeded, unreachable bool
	switch e.origin {
	case originICMP:
		exceeded, unreachable = e.icmpType == icmp4TimeExceed, e.icmpType == icmp4Unreachable
	case originICMP6:
		exceeded, unreachable = e.icmpType == icmp6TimeExceed, e.icmpType == icmp6Unreachable
	default:
		return 0, false
	}
	switch {
	case exceeded:
		return replyHop, true
	case unreachable && e.offender == dst:
		return replyDest, true
	case unreachable:
		return replyUnreach, true
	}
	return 0, false
}

// decodeErrQueue turns one error-queue message into a reply. quoted is the message's data: for the
// ICMP socket the quoted echo request from its ICMP header on, for UDP the quoted payload. port is
// the quoted destination port the kernel returns in msg_name (UDP only).
func decodeErrQueue(mode string, dst netip.Addr, e extendedErr, quoted []byte, port int, at time.Time) (reply, bool) {
	kind, ok := classify(e, dst)
	if !ok {
		return reply{}, false
	}
	var id int
	if mode == model.TraceModeUDP {
		id = port - udpBasePort
		if id < 0 || id >= udpIDSpace {
			return reply{}, false
		}
	} else {
		echo := byte(icmp4EchoRequest)
		if dst.Is6() {
			echo = icmp6EchoRequest
		}
		// The sequence sits in the first 8 bytes; a router that quoted fewer cannot be matched.
		if len(quoted) < 8 || quoted[0] != echo {
			return reply{}, false
		}
		id = int(binary.BigEndian.Uint16(quoted[6:8]))
	}
	return reply{id: id, from: e.offender, kind: kind, at: at}, true
}

// decodeEchoReply turns data read from the ICMP socket into the destination's reply.
func decodeEchoReply(dst, from netip.Addr, data []byte, at time.Time) (reply, bool) {
	want := byte(icmp4EchoReply)
	if dst.Is6() {
		want = icmp6EchoReply
	}
	if len(data) < 8 || data[0] != want {
		return reply{}, false
	}
	return reply{id: int(binary.BigEndian.Uint16(data[6:8])), from: from.Unmap(), kind: replyDest, at: at}, true
}

// payloadSize is what a probe carries after the IP and ICMP/UDP headers for an IP packet of size
// bytes (mtr -s counts the headers in).
func payloadSize(v6 bool, size int) int {
	hdr := 20 + 8
	if v6 {
		hdr = 40 + 8
	}
	return max(0, size-hdr)
}

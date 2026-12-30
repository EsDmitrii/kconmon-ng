package trace

import (
	"encoding/binary"
	"net/netip"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// extErrBytes builds what the kernel puts in an IP_RECVERR / IPV6_RECVERR control message: struct
// sock_extended_err, then the offender's sockaddr_in or sockaddr_in6.
func extErrBytes(origin, typ, code uint8, offender netip.Addr) []byte {
	b := make([]byte, sizeofExtendedErr)
	binary.NativeEndian.PutUint32(b[0:4], 113) // ee_errno, not read
	b[4], b[5], b[6] = origin, typ, code
	if offender.Is4() {
		sa := make([]byte, 16)
		binary.NativeEndian.PutUint16(sa[0:2], afInet)
		a := offender.As4()
		copy(sa[4:8], a[:])
		return append(b, sa...)
	}
	sa := make([]byte, 28)
	binary.NativeEndian.PutUint16(sa[0:2], afInet6)
	a := offender.As16()
	copy(sa[8:24], a[:])
	return append(b, sa...)
}

func echoQuote(typ uint8, seq uint16, n int) []byte {
	b := make([]byte, n)
	b[0] = typ
	binary.BigEndian.PutUint16(b[4:6], 0xbeef) // the kernel's echo id, not ours to check
	if n >= 8 {
		binary.BigEndian.PutUint16(b[6:8], seq)
	}
	return b
}

func TestParseExtendedErr(t *testing.T) {
	router4, router6 := addr("10.1.0.1"), addr("fd00:1::1")
	cases := []struct {
		name         string
		level, typ   int32
		data         []byte
		wantOK       bool
		wantOffender netip.Addr
	}{
		{"v4 time exceeded", solIP, ipRecvErr, extErrBytes(originICMP, 11, 0, router4), true, router4},
		{"v6 time exceeded", solIPv6, ipv6RecvErr, extErrBytes(originICMP6, 3, 0, router6), true, router6},
		{"v4-mapped offender on a v6 socket", solIPv6, ipv6RecvErr,
			extErrBytes(originICMP6, 3, 0, addr("::ffff:10.1.0.1")), true, router4},
		{"another control message", solIP, 2 /* IP_TTL */, extErrBytes(originICMP, 11, 0, router4), false, netip.Addr{}},
		{"v6 level with the v4 type", solIPv6, ipRecvErr, extErrBytes(originICMP6, 3, 0, router6), false, netip.Addr{}},
		{"truncated header", solIP, ipRecvErr, extErrBytes(originICMP, 11, 0, router4)[:12], false, netip.Addr{}},
		{"truncated v4 offender", solIP, ipRecvErr, extErrBytes(originICMP, 11, 0, router4)[:22], false, netip.Addr{}},
		{"truncated v6 offender", solIPv6, ipv6RecvErr, extErrBytes(originICMP6, 3, 0, router6)[:36], false, netip.Addr{}},
		{"no offender family (local error)", solIP, ipRecvErr, make([]byte, 32), false, netip.Addr{}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			e, ok := parseExtendedErr(tc.level, tc.typ, tc.data)
			if ok != tc.wantOK || (ok && e.offender != tc.wantOffender) {
				t.Errorf("ok %v offender %v, want %v %v", ok, e.offender, tc.wantOK, tc.wantOffender)
			}
		})
	}
}

func TestDecodeErrQueue(t *testing.T) {
	dst4, dst6 := addr("10.3.0.2"), addr("fd00:2::2")
	r4, r6 := addr("10.1.0.1"), addr("fd00:1::1")
	at := time.Unix(0, 0)
	ext := func(origin, typ, code uint8, off netip.Addr) extendedErr {
		e, ok := parseExtendedErr(solIP, ipRecvErr, extErrBytes(origin, typ, code, off))
		if !ok {
			t.Fatalf("fixture did not parse")
		}
		return e
	}
	cases := []struct {
		name     string
		mode     string
		dst      netip.Addr
		e        extendedErr
		quoted   []byte
		port     int
		wantOK   bool
		wantID   int
		wantKind replyKind
	}{
		{"v4 icmp time exceeded, 528-byte quote", model.TraceModeICMP, dst4, ext(originICMP, 11, 0, r4),
			echoQuote(icmp4EchoRequest, 4097, 528), 0, true, 4097, replyHop},
		{"v4 icmp quote of exactly 8 bytes", model.TraceModeICMP, dst4, ext(originICMP, 11, 0, r4),
			echoQuote(icmp4EchoRequest, 66, 8), 0, true, 66, replyHop},
		{"v4 icmp quote too short for the sequence", model.TraceModeICMP, dst4, ext(originICMP, 11, 0, r4),
			echoQuote(icmp4EchoRequest, 66, 7), 0, false, 0, 0},
		{"v4 icmp quote that is not our echo", model.TraceModeICMP, dst4, ext(originICMP, 11, 0, r4),
			echoQuote(icmp4EchoReply, 66, 64), 0, false, 0, 0},
		{"v4 router host unreachable ends the path", model.TraceModeICMP, dst4, ext(originICMP, 3, 1, r4),
			echoQuote(icmp4EchoRequest, 3, 28), 0, true, 3, replyUnreach},
		{"v4 destination admin-prohibited is the destination", model.TraceModeICMP, dst4, ext(originICMP, 3, 13, dst4),
			echoQuote(icmp4EchoRequest, 3, 28), 0, true, 3, replyDest},
		{"v4 parameter problem is no hop's answer", model.TraceModeICMP, dst4, ext(originICMP, 12, 0, r4),
			echoQuote(icmp4EchoRequest, 3, 28), 0, false, 0, 0},
		{"v4 udp time exceeded, id from the port", model.TraceModeUDP, dst4, ext(originICMP, 11, 0, r4),
			nil, udpBasePort + 130, true, 130, replyHop},
		{"v4 udp port unreachable from the destination", model.TraceModeUDP, dst4, ext(originICMP, 3, 3, dst4),
			make([]byte, 56), udpBasePort + 67, true, 67, replyDest},
		{"v4 udp port below the range", model.TraceModeUDP, dst4, ext(originICMP, 11, 0, r4),
			nil, udpBasePort - 1, false, 0, 0},
		{"v4 udp port past the range", model.TraceModeUDP, dst4, ext(originICMP, 11, 0, r4),
			nil, udpBasePort + udpIDSpace, false, 0, 0},
		{"v6 icmp time exceeded", model.TraceModeICMP, dst6, ext(originICMP6, 3, 0, r6),
			echoQuote(icmp6EchoRequest, 200, 952), 0, true, 200, replyHop},
		{"v6 icmp quote of the v4 echo type", model.TraceModeICMP, dst6, ext(originICMP6, 3, 0, r6),
			echoQuote(icmp4EchoRequest, 200, 64), 0, false, 0, 0},
		{"v6 udp port unreachable from the destination", model.TraceModeUDP, dst6, ext(originICMP6, 1, 4, dst6),
			nil, udpBasePort + 5, true, 5, replyDest},
		{"v6 router address unreachable", model.TraceModeUDP, dst6, ext(originICMP6, 1, 3, r6),
			nil, udpBasePort + 5, true, 5, replyUnreach},
		{"v6 packet too big is no hop's answer", model.TraceModeICMP, dst6, ext(originICMP6, 2, 0, r6),
			echoQuote(icmp6EchoRequest, 5, 64), 0, false, 0, 0},
		{"v4 type under the v6 origin is read as v6", model.TraceModeICMP, dst6, ext(originICMP6, 11, 0, r6),
			echoQuote(icmp6EchoRequest, 5, 64), 0, false, 0, 0},
		{"local origin", model.TraceModeICMP, dst4, extendedErr{origin: 1, offender: r4},
			echoQuote(icmp4EchoRequest, 5, 64), 0, false, 0, 0},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := decodeErrQueue(tc.mode, tc.dst, tc.e, tc.quoted, tc.port, at)
			if ok != tc.wantOK {
				t.Fatalf("ok %v, want %v (%+v)", ok, tc.wantOK, r)
			}
			if ok && (r.id != tc.wantID || r.kind != tc.wantKind || r.from != tc.e.offender || !r.at.Equal(at)) {
				t.Errorf("reply %+v, want id %d kind %d from %v", r, tc.wantID, tc.wantKind, tc.e.offender)
			}
		})
	}
}

func TestDecodeEchoReply(t *testing.T) {
	dst4, dst6 := addr("10.3.0.2"), addr("fd00:2::2")
	cases := []struct {
		name   string
		dst    netip.Addr
		data   []byte
		wantOK bool
	}{
		{"v4 echo reply", dst4, echoQuote(icmp4EchoReply, 131, 980), true},
		{"v6 echo reply", dst6, echoQuote(icmp6EchoReply, 131, 960), true},
		{"v4 echo request looped back", dst4, echoQuote(icmp4EchoRequest, 131, 64), false},
		{"v6 reply type on a v4 trace", dst4, echoQuote(icmp6EchoReply, 131, 64), false},
		{"short", dst4, echoQuote(icmp4EchoReply, 131, 6), false},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r, ok := decodeEchoReply(tc.dst, tc.dst, tc.data, time.Unix(0, 0))
			if ok != tc.wantOK || (ok && (r.id != 131 || r.kind != replyDest || r.from != tc.dst)) {
				t.Errorf("reply %+v ok %v, want ok %v id 131 from the destination", r, ok, tc.wantOK)
			}
		})
	}
}

func TestPayloadSizeCountsTheHeadersIn(t *testing.T) {
	// mtr -s 1000: the probe's IP packet is 1000 bytes; the card's probe sent 972 bytes of payload.
	if got := payloadSize(false, 1000); got != 972 {
		t.Errorf("v4 payload %d, want 972", got)
	}
	if got := payloadSize(true, 1000); got != 952 {
		t.Errorf("v6 payload %d, want 952", got)
	}
	if got := payloadSize(false, 10); got != 0 {
		t.Errorf("payload %d for a size under the headers, want 0", got)
	}
}

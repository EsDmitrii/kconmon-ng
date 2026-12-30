package uplink

import (
	"errors"
	"fmt"
	"math/rand/v2"
	"net"
	"net/netip"
	"os"
	"runtime"
	"time"

	"golang.org/x/net/icmp"
	"golang.org/x/net/ipv4"
	"golang.org/x/net/ipv6"
)

// echoData is the echo payload: ping's default 56 bytes.
var echoData = make([]byte, 56)

// datagramPing is an unprivileged ICMP datagram ("ping") socket: no capability, only the node's
// ping_group_range, which answers EACCES when it excludes the agent's GID.
type datagramPing struct {
	conn  *icmp.PacketConn
	dst   netip.Addr
	to    net.Addr
	v6    bool
	id    int
	base  int
	buf   []byte
	echo  icmp.Type
	reply icmp.Type
}

func openPing(dst netip.Addr) (pingConn, error) {
	dst = dst.Unmap()
	network, echo, reply := "udp4", icmp.Type(ipv4.ICMPTypeEcho), icmp.Type(ipv4.ICMPTypeEchoReply)
	if dst.Is6() {
		network, echo, reply = "udp6", ipv6.ICMPTypeEchoRequest, ipv6.ICMPTypeEchoReply
	}
	conn, err := icmp.ListenPacket(network, "")
	if err != nil {
		return nil, fmt.Errorf("uplink: ping socket: %w", err)
	}
	return &datagramPing{
		conn:  conn,
		dst:   dst,
		to:    &net.UDPAddr{IP: dst.AsSlice()},
		v6:    dst.Is6(),
		id:    rand.IntN(1 << 16),       //nolint:gosec // G404: an echo id, not a secret
		base:  rand.IntN(1<<16 - 1<<10), //nolint:gosec // as above; room for a burst above it
		buf:   make([]byte, 1500),
		echo:  echo,
		reply: reply,
	}, nil
}

func (p *datagramPing) send(seq int) error {
	msg := icmp.Message{Type: p.echo, Body: &icmp.Echo{ID: p.id, Seq: p.base + seq, Data: echoData}}
	b, err := msg.Marshal(nil)
	if err != nil {
		return err
	}
	_, err = p.conn.WriteTo(b, p.to)
	return err
}

func (p *datagramPing) recv(deadline time.Time) (seq int, ok bool, err error) {
	proto := 1
	if p.v6 {
		proto = 58
	}
	for {
		if derr := p.conn.SetReadDeadline(deadline); derr != nil {
			return 0, false, derr
		}
		n, from, rerr := p.conn.ReadFrom(p.buf)
		if rerr != nil {
			if errors.Is(rerr, os.ErrDeadlineExceeded) {
				return 0, false, nil
			}
			return 0, false, rerr
		}
		if !p.fromDst(from) {
			continue
		}
		m, perr := icmp.ParseMessage(proto, p.buf[:n])
		if perr != nil || m.Type != p.reply {
			continue
		}
		e, isEcho := m.Body.(*icmp.Echo)
		// Linux rewrites the echo id of a ping socket to the socket's own and delivers only its
		// replies; elsewhere the socket may see other echoes, and the id tells them apart.
		if !isEcho || (runtime.GOOS != "linux" && e.ID != p.id) {
			continue
		}
		return e.Seq - p.base, true, nil
	}
}

func (p *datagramPing) fromDst(from net.Addr) bool {
	var ip net.IP
	switch a := from.(type) {
	case *net.UDPAddr:
		ip = a.IP
	case *net.IPAddr:
		ip = a.IP
	}
	a, ok := netip.AddrFromSlice(ip)
	return ok && a.Unmap() == p.dst
}

func (p *datagramPing) close() error { return p.conn.Close() }

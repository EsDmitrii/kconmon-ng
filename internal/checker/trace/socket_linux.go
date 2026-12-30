//go:build linux

package trace

import (
	"encoding/binary"
	"errors"
	"fmt"
	"net/netip"
	"time"

	"golang.org/x/sys/unix"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// linuxSocket is an unconnected ICMP or UDP datagram socket with IP_RECVERR / IPV6_RECVERR on.
// Without RECVERR the kernel drops the routers' Time Exceeded for a datagram socket and only the
// destination is heard; with it every ICMP error that quotes our probe lands on the error queue.
type linuxSocket struct {
	fd      int
	v6      bool
	mode    string
	dst     netip.Addr
	packet  []byte
	buf     []byte
	oob     []byte
	pollFds []unix.PollFd
}

func openSocket(dst netip.Addr, mode string, size int) (socket, error) {
	v6 := dst.Is6()
	family, level, opt := unix.AF_INET, unix.IPPROTO_IP, unix.IP_RECVERR
	if v6 {
		family, level, opt = unix.AF_INET6, unix.IPPROTO_IPV6, unix.IPV6_RECVERR
	}
	proto := unix.IPPROTO_UDP
	if mode == model.TraceModeICMP {
		proto = unix.IPPROTO_ICMP
		if v6 {
			proto = unix.IPPROTO_ICMPV6
		}
	}
	fd, err := unix.Socket(family, unix.SOCK_DGRAM|unix.SOCK_NONBLOCK|unix.SOCK_CLOEXEC, proto)
	if err != nil {
		return nil, fmt.Errorf("trace: %s socket: %w", mode, err)
	}
	if err := unix.SetsockoptInt(fd, level, opt, 1); err != nil {
		_ = unix.Close(fd)
		return nil, fmt.Errorf("trace: recverr: %w", err)
	}
	s := &linuxSocket{
		fd:      fd,
		v6:      v6,
		mode:    mode,
		dst:     dst,
		buf:     make([]byte, 2048),
		oob:     make([]byte, 512),
		pollFds: []unix.PollFd{{Fd: int32(fd), Events: unix.POLLIN}}, //nolint:gosec // an fd fits int32
	}
	payload := payloadSize(v6, size)
	if mode == model.TraceModeICMP {
		// The kernel fills the echo id and the checksum of a ping socket's datagram.
		s.packet = make([]byte, 8+payload)
		s.packet[0] = icmp4EchoRequest
		if v6 {
			s.packet[0] = icmp6EchoRequest
		}
	} else {
		s.packet = make([]byte, payload)
	}
	return s, nil
}

func (s *linuxSocket) idSpace() int {
	if s.mode == model.TraceModeUDP {
		return udpIDSpace
	}
	return icmpIDSpace
}

func (s *linuxSocket) sockaddr(port int) unix.Sockaddr {
	if s.v6 {
		return &unix.SockaddrInet6{Port: port, Addr: s.dst.As16()}
	}
	return &unix.SockaddrInet4{Port: port, Addr: s.dst.As4()}
}

func (s *linuxSocket) send(id, ttl int) error {
	var err error
	if s.v6 {
		err = unix.SetsockoptInt(s.fd, unix.IPPROTO_IPV6, unix.IPV6_UNICAST_HOPS, ttl)
	} else {
		err = unix.SetsockoptInt(s.fd, unix.IPPROTO_IP, unix.IP_TTL, ttl)
	}
	if err != nil {
		return fmt.Errorf("trace: ttl %d: %w", ttl, err)
	}
	port := 0
	if s.mode == model.TraceModeICMP {
		binary.BigEndian.PutUint16(s.packet[6:8], uint16(id)) //nolint:gosec // id < icmpIDSpace
	} else {
		port = udpBasePort + id
	}
	return unix.Sendto(s.fd, s.packet, 0, s.sockaddr(port))
}

func (s *linuxSocket) recv(deadline time.Time) (reply, bool, error) {
	for {
		rep, ok, more, err := s.readErrQueue()
		if err != nil || ok {
			return rep, ok, err
		}
		if !more {
			rep, ok, more, err = s.readData()
			if err != nil || ok {
				return rep, ok, err
			}
		}
		if more {
			continue // something was read and was not ours: read again before sleeping
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return reply{}, false, nil
		}
		ms := int((wait + time.Millisecond - 1) / time.Millisecond)
		// POLLERR (the error queue) is reported without being asked for.
		if _, err := unix.Poll(s.pollFds, ms); err != nil && !errors.Is(err, unix.EINTR) {
			return reply{}, false, err
		}
	}
}

// readErrQueue reads one message off the error queue. more is true when a message was read but is
// not a reply of ours.
func (s *linuxSocket) readErrQueue() (rep reply, ok, more bool, err error) {
	n, oobn, _, from, err := unix.Recvmsg(s.fd, s.buf, s.oob, unix.MSG_ERRQUEUE|unix.MSG_DONTWAIT)
	if err != nil {
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			return reply{}, false, false, nil
		}
		return reply{}, false, false, fmt.Errorf("errqueue: %w", err)
	}
	at := time.Now()
	// A control message that does not parse is not a reply of ours: msgs is empty then.
	msgs, _ := unix.ParseSocketControlMessage(s.oob[:oobn])
	port := 0
	switch sa := from.(type) {
	case *unix.SockaddrInet4:
		port = sa.Port
	case *unix.SockaddrInet6:
		port = sa.Port
	}
	for _, m := range msgs {
		e, eok := parseExtendedErr(m.Header.Level, m.Header.Type, m.Data)
		if !eok {
			continue
		}
		if r, rok := decodeErrQueue(s.mode, s.dst, e, s.buf[:n], port, at); rok {
			return r, true, false, nil
		}
	}
	return reply{}, false, true, nil
}

// readData reads one datagram: on the ICMP socket the destination's echo reply. A UDP trace takes
// no data: its destination answers with a Port Unreachable on the error queue.
func (s *linuxSocket) readData() (rep reply, ok, more bool, err error) {
	n, from, err := unix.Recvfrom(s.fd, s.buf, unix.MSG_DONTWAIT)
	if err != nil {
		if errors.Is(err, unix.EAGAIN) || errors.Is(err, unix.EINTR) {
			return reply{}, false, false, nil
		}
		// With IP_RECVERR a pending error can surface on a plain read; the error queue has it.
		if errors.Is(err, unix.EHOSTUNREACH) || errors.Is(err, unix.ECONNREFUSED) ||
			errors.Is(err, unix.ENETUNREACH) || errors.Is(err, unix.EMSGSIZE) {
			return reply{}, false, true, nil
		}
		return reply{}, false, false, fmt.Errorf("read: %w", err)
	}
	if s.mode != model.TraceModeICMP {
		return reply{}, false, true, nil
	}
	var addr netip.Addr
	switch sa := from.(type) {
	case *unix.SockaddrInet4:
		addr = netip.AddrFrom4(sa.Addr)
	case *unix.SockaddrInet6:
		addr = netip.AddrFrom16(sa.Addr)
	}
	r, rok := decodeEchoReply(s.dst, addr, s.buf[:n], time.Now())
	return r, rok, !rok, nil
}

func (s *linuxSocket) close() error { return unix.Close(s.fd) }

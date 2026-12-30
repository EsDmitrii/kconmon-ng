package checker

import (
	"context"
	"encoding/binary"
	"errors"
	"fmt"
	"math"
	"net"
	"strconv"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// UDPChecker probes a peer with one burst: packets datagrams packetGap apart, every echo counted
// against a single deadline probeTimeout after the last send slot.
type UDPChecker struct {
	probeTimeout time.Duration
	packetGap    time.Duration
	packets      int
	port         int
}

func NewUDPChecker(probeTimeout, packetGap time.Duration, packets, port int) *UDPChecker {
	return &UDPChecker{
		probeTimeout: probeTimeout,
		packetGap:    packetGap,
		packets:      packets,
		port:         port,
	}
}

func (c *UDPChecker) Name() model.CheckType {
	return model.CheckUDP
}

// MaxProbeDuration is the burst's pacing, (packets-1) x packetGap, plus its deadline.
func (c *UDPChecker) MaxProbeDuration() time.Duration {
	return time.Duration(max(c.packets-1, 0))*c.packetGap + c.probeTimeout
}

func (c *UDPChecker) Check(ctx context.Context, target Target) model.CheckResult { //nolint:gocritic // hugeParam: Target is a VALUE by design -- a checker must not be able to mutate the caller's copy, and one 80-byte copy per probe is nothing next to the probe itself
	result := model.CheckResult{
		Type:      model.CheckUDP,
		Timestamp: time.Now(),
	}

	/* A PEER is probed on the echo port it REPORTED at registration (Target.UDPPort), and on the
	   checker's own configured port when it reported none: an agent older than 2.4.0 sends no ports
	   and still assumes the fleet-wide "one port set" contract. Target.Port is the peer's HTTP port,
	   never a UDP one. An EXTERNAL destination has no agent behind it, so the port the operator asked
	   for is the only port that means anything; probing c.port there sent every packet to the wrong
	   place and reported 100% loss.

	   With no port at all an external target has nothing to fall back TO. Falling back to c.port
	   pointed the probe at the agent's own echo port (config.grpcPort, 9090 by default) on someone
	   else's host: a UDP diagnostic against a public address that reported a clean 100% loss while
	   naming the operator's intended destination, and quietly sent packets at a port nobody asked
	   about. An error says the same thing honestly. */
	port := target.UDPPort
	if port == 0 {
		port = c.port
	}
	if target.External {
		if target.Port == 0 {
			result.Error = "external UDP destination has no port: name one on the target (address host:port, or the port field)"
			return result
		}
		port = target.Port
	}
	addr := net.JoinHostPort(target.PodIP, strconv.Itoa(port))
	raddr, err := net.ResolveUDPAddr("udp", addr)
	if err != nil {
		result.Error = fmt.Sprintf("resolve UDP addr: %v", err)
		return result
	}

	conn, err := net.DialUDP("udp", nil, raddr)
	if err != nil {
		result.Error = fmt.Sprintf("UDP dial: %v", err)
		return result
	}
	defer func() { _ = conn.Close() }()

	/* One burst, one deadline. Packet i leaves at start + i x packetGap whatever the replies do, and
	   an echo counts until probeTimeout after the last slot, so a probe is over by
	   (packets-1) x packetGap + probeTimeout, MaxProbeDuration. Config validation holds the stricter
	   packets x packetGap + probeTimeout against the interval.
	   Waiting out a deadline per packet before the next send made a silent peer cost
	   packets x timeout, and a slow one packets x RTT.
	   The probe's own fresh socket is closed at the end, so an echo after the deadline is never read
	   at all: it is a loss, and it cannot land in the next probe. */
	start := time.Now()
	deadline := start.Add(c.MaxProbeDuration())
	if err := conn.SetWriteDeadline(deadline); err != nil {
		result.Error = fmt.Sprintf("UDP socket: %v", err)
		return result
	}

	sentAt := make([]time.Time, c.packets)
	rtt := make([]time.Duration, c.packets)
	answered := make([]bool, c.packets)
	sent := 0
	received := 0
	/* attempted counts the packets this probe TRIED to put on the wire, and writeErr keeps the first
	   reason one could not go.
	   Write failures used to be swallowed with a bare `continue`: on a total blackout — the peer's
	   route gone, EPERM, ECONNREFUSED on the connected socket — nothing was sent, `sent` stayed 0,
	   the loss computation was skipped, and LossRatio kept its 0.0 zero value. The gauge then
	   published "no loss" for a pair where not one datagram left the host, so a
	   packet_loss_ratio > 0.5 alert stayed silent through the outage, and the operator-facing error
	   read "UDP loss: 0% (0/0)". */
	attempted := 0
	var writeErr error

	/* A cancelled ctx (shutdown, a reload stopping the loop) pulls the read deadline to now, so the
	   probe ends at once instead of waiting out the burst's deadline. collect checks ctx after
	   setting its own deadline, so a cancel that lands before that cannot be overwritten. */
	stopCancel := context.AfterFunc(ctx, func() { _ = conn.SetReadDeadline(time.Now()) })
	defer stopCancel()

	/* collect reads echoes until `until`; with untilAll it also stops once every sent packet has
	   answered. A read error other than the deadline is an ICMP error for one earlier datagram
	   (ECONNREFUSED on a connected socket), reported once per datagram, so reading goes on and the
	   gap keeps its pacing; more such errors than datagrams tried means the socket itself is gone. */
	buf := make([]byte, 1024)
	readErrs := 0
	socketGone := false
	collect := func(until time.Time, untilAll bool) {
		if socketGone || !time.Now().Before(until) {
			return
		}
		if err := conn.SetReadDeadline(until); err != nil {
			socketGone = true
			return
		}
		if ctx.Err() != nil {
			return
		}
		for !untilAll || received < sent {
			n, err := conn.Read(buf)
			at := time.Now()
			if err != nil {
				var ne net.Error
				if errors.As(err, &ne) && ne.Timeout() {
					return
				}
				readErrs++
				if readErrs > attempted || errors.Is(err, net.ErrClosed) {
					socketGone = true
					return
				}
				continue
			}
			seq, ok := ParseUDPPacket(buf[:n])
			if !ok || seq >= uint32(c.packets) { //nolint:gosec // packets is validated to 1-100
				continue
			}
			// Not a packet of this burst that went out, or a duplicate of one already counted.
			if sentAt[seq].IsZero() || answered[seq] {
				continue
			}
			answered[seq] = true
			rtt[seq] = at.Sub(sentAt[seq])
			received++
		}
	}

	for i := range c.packets {
		collect(start.Add(time.Duration(i)*c.packetGap), false)
		if ctx.Err() != nil {
			result.Error = "context cancelled"
			return result
		}

		payload := binary.BigEndian.AppendUint32(nil, uint32(i)) //nolint:gosec // i is bounded by c.packets
		attempted++
		sendTime := time.Now()
		if _, err := conn.Write(payload); err != nil {
			if writeErr == nil {
				writeErr = err
			}
			continue
		}
		sentAt[i] = sendTime
		sent++
	}
	collect(deadline, true)
	if ctx.Err() != nil {
		result.Error = "context cancelled"
		return result
	}

	// Sequence order, not arrival order: jitter compares consecutive packets of the burst.
	rtts := make([]time.Duration, 0, received)
	for i := range answered {
		if answered[i] {
			rtts = append(rtts, rtt[i])
		}
	}

	details := &model.UDPDetails{
		PacketsSent: sent,
		PacketsRecv: received,
	}

	switch {
	case sent > 0:
		details.LossRatio = 1.0 - float64(received)/float64(sent)
	case attempted > 0:
		// Nothing left the host. That is total loss, not the absence of a reading.
		details.LossRatio = 1.0
	}

	if len(rtts) > 0 {
		details.MeanRTT = meanDuration(rtts)
		details.Variance = varianceDuration(rtts, details.MeanRTT)
		details.Jitter = jitterDuration(rtts)
	}

	result.Success = received > 0 && details.LossRatio < 1.0
	result.Duration = details.MeanRTT
	result.Details = details

	if !result.Success {
		if sent == 0 && writeErr != nil {
			// The write error itself, which nothing recorded before: "UDP loss: 0% (0/0)" told the
			// operator neither what happened nor that anything had.
			result.Error = fmt.Sprintf("UDP send failed for all %d packets: %v", attempted, writeErr)
		} else {
			result.Error = fmt.Sprintf("UDP loss: %.0f%% (%d/%d)", details.LossRatio*100, sent-received, sent)
		}
	}

	return result
}

func meanDuration(ds []time.Duration) time.Duration {
	if len(ds) == 0 {
		return 0
	}
	var sum int64
	for _, d := range ds {
		sum += int64(d)
	}
	return time.Duration(sum / int64(len(ds)))
}

func varianceDuration(ds []time.Duration, mean time.Duration) time.Duration {
	if len(ds) < 2 {
		return 0
	}
	var sum float64
	for _, d := range ds {
		diff := float64(d - mean)
		sum += diff * diff
	}
	return time.Duration(math.Sqrt(sum / float64(len(ds)-1)))
}

func jitterDuration(ds []time.Duration) time.Duration {
	if len(ds) < 2 {
		return 0
	}
	var sum int64
	for i := 1; i < len(ds); i++ {
		diff := int64(ds[i]) - int64(ds[i-1])
		if diff < 0 {
			diff = -diff
		}
		sum += diff
	}
	return time.Duration(sum / int64(len(ds)-1))
}

// ParseUDPPacket extracts the sequence number from a UDP probe packet.
// Returns the sequence number and true if valid, or 0 and false otherwise.
func ParseUDPPacket(data []byte) (uint32, bool) {
	if len(data) < 4 {
		return 0, false
	}
	return binary.BigEndian.Uint32(data[:4]), true
}

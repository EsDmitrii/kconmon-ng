package checker

import (
	"context"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

type Target struct {
	AgentID  string
	NodeName string
	PodIP    string
	Zone     string
	// Port is what the TCP checker dials: the peer's httpPort, or the operator's port for External
	// targets. UDPPort is the peer's echo port; 0 = use the checker's own configured port.
	Port    int
	UDPPort int
	// External marks a destination that is NOT a kconmon peer. Two checkers speak the agent's own
	// protocol once the transport is up -- TCP asks /readyz, UDP probes the agent's echo port -- and
	// against a plain host both of those are the wrong question: the port answered, and the check
	// still reported a failure. For an external target Port is what the OPERATOR asked for, and the
	// transport-level probe IS the check.
	External bool
	// Lost marks a peer the controller still lists while its agent is silent. It is probed like any
	// other and never reaches a metric label; only the reactive MTR trigger reads it.
	Lost bool
	// HostIP is the peer's node address, where a trace toward the peer's node goes; empty from an
	// older agent or controller.
	HostIP string
	// Gateway is the peer's discovered uplink gateway as the controller relays it; empty while the
	// peer has none or the controller predates the field. It decides the near/far bucket only.
	Gateway string
}

// PeerPorts are the probing agent's OWN listener ports, the fallback for a peer that reported none:
// an agent older than 2.4.0 sends no ports and still assumes the fleet-wide "one port set" contract.
type PeerPorts struct {
	HTTP int
	UDP  int
}

type Checker interface {
	Name() model.CheckType
	Check(ctx context.Context, target Target) model.CheckResult
}

// PeerChecker is a Checker the scheduler probes once per peer each round; it sizes the round's
// fan-out from MaxProbeDuration.
type PeerChecker interface {
	Checker
	// MaxProbeDuration is what a probe of a silent peer takes, every deadline waited out.
	MaxProbeDuration() time.Duration
}

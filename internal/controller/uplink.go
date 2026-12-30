package controller

import (
	"log/slog"
	"net/netip"
)

// reasonUplinkGatewayUpdated rebuilds the peer lists when an agent's uplink gateway changes. It is no
// topology event: the console's topology fold knows nothing of gateways, so nothing is published.
const reasonUplinkGatewayUpdated = "uplink_gateway_updated"

// uplinkAddress is s as a canonical plain address, or "" when s is empty or anything else. The
// gateway and the node address are advisory: one that does not parse is dropped, the registration and
// the heartbeat stay.
func uplinkAddress(s string) string {
	if s == "" {
		return ""
	}
	a, err := netip.ParseAddr(s)
	if err != nil || a.Zone() != "" || !a.IsValid() || a.IsUnspecified() {
		return ""
	}
	return a.Unmap().String()
}

/*
UpdateUplinkGateway records the gateway an agent reported on its heartbeat and, when it changed,
rebuilds and broadcasts the peer lists, so every peer's near/far bucket follows a rediscovery. A
gateway changes at most once per rediscovery period (two agreeing walks), so the broadcast is rare.
*/
func (r *Registry) UpdateUplinkGateway(agentID, gateway string) {
	// Every heartbeat lands here: an unchanged gateway must not wait on notifyMu behind a broadcast.
	r.mu.RLock()
	agent, ok := r.agents[agentID]
	same := !ok || agent.info.UplinkGateway == gateway
	r.mu.RUnlock()
	if same {
		return
	}
	r.notifyMu.Lock()
	defer r.notifyMu.Unlock()
	r.mu.Lock()
	agent, ok = r.agents[agentID]
	if !ok || agent.info.UplinkGateway == gateway {
		r.mu.Unlock()
		return
	}
	agent.info.UplinkGateway = gateway
	subject := TopologySubject{AgentID: agent.info.ID, NodeName: agent.info.NodeName, Zone: agent.info.Zone, Labels: agent.info.Labels}
	snapshot := r.snapshotLocked()
	r.mu.Unlock()

	slog.Info("agent uplink gateway updated", "node", subject.NodeName, "gateway", gateway)
	r.notifyChange(snapshot, TopologyChange{Reason: reasonUplinkGatewayUpdated, Subjects: []TopologySubject{subject}})
}

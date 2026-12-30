package controller

import (
	"context"
	"log/slog"
	"maps"
	"net/netip"
	"slices"
	"strings"
	"sync"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
	corev1 "k8s.io/api/core/v1"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

type NodeWatcher struct {
	mu          sync.RWMutex
	nodes       map[string]model.NodeInfo
	schedulable map[string]bool
	taints      map[string][]corev1.Taint
	// silent holds the nodes whose kubelet stopped reporting (nodeSilent); made on first use.
	silent map[string]bool
	// cordons holds, per cordoned node, what the node object said when this watcher first saw the
	// cordon (PresenceNode.Cordon); made on first use.
	cordons map[string]CordonSight
	// podCIDRs is every node's spec.podCIDRs: on an overlay with host-local IPAM (flannel, kubenet)
	// the node's tunnel address lies inside, and kube-proxy masqueradeAll sends a pod's call from it.
	podCIDRs map[string][]netip.Prefix
	// addresses is every node's status.addresses, every type, by node: where a hostNetwork agent may
	// send from. Kept apart from nodes, which the topology API serves.
	addresses          map[string][]string
	failureDomainLabel string
	stopCh             chan struct{}
	stopOnce           sync.Once

	onNodesChange func()
	onZoneChange  func(nodeName, zone string)

	// synced is the event handler's sync: the initial list has reached nodes. nil for a watcher fed
	// by hand, which counts as synced.
	synced cache.InformerSynced
	access listAccess
}

// HasSynced reports whether the initial node list is in.
func (nw *NodeWatcher) HasSynced() bool { return nw.synced == nil || nw.synced() }

func (nw *NodeWatcher) forbidden() bool { return nw.access.forbidden() }

func (nw *NodeWatcher) Stop() {
	nw.stopOnce.Do(func() { close(nw.stopCh) })
}

// OnNodesChange registers a callback invoked whenever a node is added, updated or removed. It is
// called synchronously from the informer event handlers, without nw.mu held.
func (nw *NodeWatcher) OnNodesChange(fn func()) {
	nw.mu.Lock()
	nw.onNodesChange = fn
	nw.mu.Unlock()
}

// ExpectedAgents counts the nodes expected to run an agent: every schedulable node, and a cordoned
// one while hasAgent reports its agent registered. The DaemonSet keeps running on a cordoned node,
// so that agent must not offset a missing one elsewhere; a cordoned node whose agent went away is
// drained or powered off for maintenance and is missing nothing.
func (nw *NodeWatcher) ExpectedAgents(hasAgent func(nodeName string) bool) int {
	nw.mu.RLock()
	defer nw.mu.RUnlock()

	count := 0
	for name, ok := range nw.schedulable {
		if ok || hasAgent(name) {
			count++
		}
	}
	return count
}

// notifyNodes reports a node change to the registered callback. Caller must not hold nw.mu.
func (nw *NodeWatcher) notifyNodes() {
	nw.mu.RLock()
	fn := nw.onNodesChange
	nw.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

func (nw *NodeWatcher) GetNodes() []model.NodeInfo {
	nw.mu.RLock()
	defer nw.mu.RUnlock()

	nodes := make([]model.NodeInfo, 0, len(nw.nodes))
	for _, n := range nw.nodes {
		nodes = append(nodes, n)
	}
	return nodes
}

// PresenceNodes is every node as presence reads it, by name, as a copy.
func (nw *NodeWatcher) PresenceNodes() []PresenceNode {
	nw.mu.RLock()
	defer nw.mu.RUnlock()

	out := make([]PresenceNode, 0, len(nw.nodes))
	for name, n := range nw.nodes {
		out = append(out, PresenceNode{
			Name:        name,
			Zone:        n.Zone,
			Ready:       n.Ready,
			Schedulable: nw.schedulable[name],
			Silent:      nw.silent[name],
			Cordon:      nw.cordons[name],
			Labels:      maps.Clone(n.Labels),
			Taints:      slices.Clone(nw.taints[name]),
		})
	}
	slices.SortFunc(out, func(a, b PresenceNode) int { return strings.Compare(a.Name, b.Name) })
	return out
}

// ZoneFor returns the failure-domain zone for nodeName, or "" if the node is
// unknown or has no zone label.
func (nw *NodeWatcher) ZoneFor(nodeName string) string {
	nw.mu.RLock()
	defer nw.mu.RUnlock()

	if n, ok := nw.nodes[nodeName]; ok {
		return n.Zone
	}
	return ""
}

// OnZoneChange registers a callback invoked whenever a node's resolved zone
// changes (including the first time a zone is observed). It is called
// synchronously from the informer event handlers.
func (nw *NodeWatcher) OnZoneChange(fn func(nodeName, zone string)) {
	nw.mu.Lock()
	nw.onZoneChange = fn
	nw.mu.Unlock()
}

// notifyZone reports a zone change to the registered callback.
// Caller must not hold nw.mu.
func (nw *NodeWatcher) notifyZone(nodeName, zone string) {
	nw.mu.RLock()
	fn := nw.onZoneChange
	nw.mu.RUnlock()
	if fn != nil {
		fn(nodeName, zone)
	}
}

func (nw *NodeWatcher) onNodeEvent(obj any) {
	node, ok := obj.(*corev1.Node)
	if !ok {
		return
	}
	nw.access.heard()

	info := model.NodeInfo{
		Name:   node.Name,
		Zone:   node.Labels[nw.failureDomainLabel],
		Labels: node.Labels,
		Ready:  isNodeReady(node),
	}

	nw.mu.Lock()
	prev, existed := nw.nodes[node.Name]
	wasSchedulable, seen := nw.schedulable[node.Name]
	nw.nodes[node.Name] = info
	nw.schedulable[node.Name] = !node.Spec.Unschedulable
	switch {
	case !node.Spec.Unschedulable:
		delete(nw.cordons, node.Name)
	case !seen || wasSchedulable:
		if nw.cordons == nil {
			nw.cordons = make(map[string]CordonSight)
		}
		nw.cordons[node.Name] = CordonSight{Ready: info.Ready, FirstSight: !seen}
	}
	nw.taints[node.Name] = slices.Clone(node.Spec.Taints)
	if nw.silent == nil {
		nw.silent = make(map[string]bool)
	}
	nw.silent[node.Name] = nodeSilent(node)
	if nw.addresses == nil {
		nw.addresses = map[string][]string{}
	}
	nw.addresses[node.Name] = nodeAddresses(node)
	if nw.podCIDRs == nil {
		nw.podCIDRs = map[string][]netip.Prefix{}
	}
	nw.podCIDRs[node.Name] = nodePodCIDRs(node)
	nw.mu.Unlock()

	slog.Debug("node updated", "name", node.Name, "zone", info.Zone, "ready", info.Ready,
		"schedulable", !node.Spec.Unschedulable)

	/* A zone that was REMOVED is a change like any other.
	   The old guard (`info.Zone != "" && ...`) skipped the notification when a node's
	   topology.kubernetes.io/zone label was deleted or renamed away, so every agent on that node kept
	   the old zone in the registry — served by GET /api/v1/topology and shipped to the whole fleet in
	   AgentMeta.zone, which made peers classify probes as cross-zone against a zone that no longer
	   exists. Registry.UpdateZone already handles "" correctly. */
	zoneChanged := (!existed && info.Zone != "") || (existed && prev.Zone != info.Zone)

	nw.notifyNodes()
	if zoneChanged {
		nw.notifyZone(node.Name, info.Zone)
	}
}

func (nw *NodeWatcher) onNodeDelete(obj any) {
	nw.access.heard()
	node, ok := obj.(*corev1.Node)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			return
		}
		node, ok = tombstone.Obj.(*corev1.Node)
		if !ok {
			return
		}
	}

	nw.mu.Lock()
	delete(nw.nodes, node.Name)
	delete(nw.schedulable, node.Name)
	delete(nw.taints, node.Name)
	delete(nw.silent, node.Name)
	delete(nw.cordons, node.Name)
	delete(nw.addresses, node.Name)
	delete(nw.podCIDRs, node.Name)
	nw.mu.Unlock()

	slog.Info("node removed", "name", node.Name)

	nw.notifyNodes()
}

// nodeStatusNeverUpdated is the node lifecycle controller's reason for a Ready of Unknown on a node
// whose kubelet never reported.
const nodeStatusNeverUpdated = "NodeStatusNeverUpdated"

// nodeSilent is a node whose Ready condition went Unknown after its kubelet had reported: the node
// lifecycle controller's word that nothing on the node reaches the API server any more.
func nodeSilent(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionUnknown && cond.Reason != nodeStatusNeverUpdated
		}
	}
	return false
}

// NodeAddresses returns the node's status.addresses, every type, as a copy; nil for a node it does
// not know.
func (nw *NodeWatcher) NodeAddresses(name string) []string {
	nw.mu.RLock()
	defer nw.mu.RUnlock()
	return slices.Clone(nw.addresses[name])
}

// NodeWithAddress returns the node whose status.addresses lists a, "" for none.
func (nw *NodeWatcher) NodeWithAddress(a netip.Addr) string {
	nw.mu.RLock()
	defer nw.mu.RUnlock()
	for node, addrs := range nw.addresses {
		if slices.Contains(parseAddrs(addrs), a) {
			return node
		}
	}
	return ""
}

// NodePodCIDRs returns the node's spec.podCIDRs; nil for a node it does not know or without any.
func (nw *NodeWatcher) NodePodCIDRs(name string) []netip.Prefix {
	nw.mu.RLock()
	defer nw.mu.RUnlock()
	return slices.Clone(nw.podCIDRs[name])
}

func nodePodCIDRs(node *corev1.Node) []netip.Prefix {
	cidrs := node.Spec.PodCIDRs
	if len(cidrs) == 0 && node.Spec.PodCIDR != "" {
		cidrs = []string{node.Spec.PodCIDR}
	}
	var out []netip.Prefix
	for _, c := range cidrs {
		if p, err := netip.ParsePrefix(c); err == nil {
			out = append(out, p.Masked())
		}
	}
	return out
}

func nodeAddresses(node *corev1.Node) []string {
	out := make([]string, 0, len(node.Status.Addresses))
	for _, a := range node.Status.Addresses {
		out = append(out, a.Address)
	}
	return out
}

func isNodeReady(node *corev1.Node) bool {
	for _, cond := range node.Status.Conditions {
		if cond.Type == corev1.NodeReady {
			return cond.Status == corev1.ConditionTrue
		}
	}
	return false
}

// NewNodeWatcherWithContext starts a NodeWatcher that stops when ctx is cancelled. It does not wait for
// the sync; see HasSynced.
func NewNodeWatcherWithContext(ctx context.Context, clientset kubernetes.Interface, failureDomainLabel string) *NodeWatcher {
	nw := &NodeWatcher{
		nodes:              make(map[string]model.NodeInfo),
		schedulable:        make(map[string]bool),
		taints:             make(map[string][]corev1.Taint),
		failureDomainLabel: failureDomainLabel,
		stopCh:             make(chan struct{}),
	}

	go func() {
		<-ctx.Done()
		nw.Stop()
	}()

	factory := informers.NewSharedInformerFactory(clientset, 0)
	nodeInformer := factory.Core().V1().Nodes().Informer()

	reg, err := nodeInformer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    func(obj any) { nw.onNodeEvent(obj) },
		UpdateFunc: func(_, obj any) { nw.onNodeEvent(obj) },
		DeleteFunc: func(obj any) { nw.onNodeDelete(obj) },
	})
	if err != nil {
		slog.Warn("failed to register node event handler", "error", err)
		nw.synced = func() bool { return false }
	} else {
		nw.synced = reg.HasSynced
	}
	if err := nodeInformer.SetWatchErrorHandlerWithContext(nw.access.observe); err != nil {
		slog.Warn("failed to register node list error handler", "error", err)
	}

	factory.Start(nw.stopCh)

	return nw
}

package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"
	"unicode"

	pb "github.com/EsDmitrii/kconmon-ng/api/proto"
	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/controller/meshplan"
	"github.com/EsDmitrii/kconmon-ng/internal/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	"github.com/google/uuid"
	"google.golang.org/grpc"
	"google.golang.org/grpc/codes"
	"google.golang.org/grpc/peer"
	"google.golang.org/grpc/status"
	"google.golang.org/protobuf/types/known/emptypb"
	"google.golang.org/protobuf/types/known/timestamppb"
)

type GRPCServer struct {
	pb.UnimplementedAgentRegistryServer
	pb.UnimplementedEventStreamServer
	registry    *Registry
	metrics     *metrics.PrometheusMetrics
	taskMgr     *TaskManager
	externalMgr *ExternalCheckManager

	mu sync.RWMutex
	// A set of peer-update streams per agent id: the id is client-supplied, so a second subscriber
	// under it must not displace the agent's own stream. A stream removes only its own watcher, and a
	// broadcast reaches all of them.
	watchers map[string]map[*peerWatcher]struct{}

	gate leaderGate

	eventsEnabled bool
	eventsMu      sync.RWMutex
	eventSubs     map[string]chan *pb.Event
	eventSeq      atomic.Uint64

	// leaderCheckInterval bounds how long a demoted replica may keep streaming
	// events to already-connected subscribers. Shortened by tests.
	leaderCheckInterval time.Duration

	// stopCh is closed by Shutdown to end every open server-streaming handler.
	stopCh   chan struct{}
	stopOnce sync.Once

	// Trailing-edge coalescing of peer fan-out; see SchedulePeerBroadcast.
	broadcastMu    sync.Mutex
	pendingPeers   peerBroadcast
	broadcastArmed bool
	// peerBroadcastWindow bounds how long a coalesced FULL_SYNC may lag the registry. Shortened by
	// tests.
	peerBroadcastWindow time.Duration

	/* view is what every peer list this server hands out is cut from — the Register response, the
	   WatchPeers initial FULL_SYNC, and each broadcast's filtered list: the sparse probe plan in force
	   (nil means full mesh, the pre-M10 behavior, untouched) and the peers it was planned over. The
	   agent code needs no change: an agent just probes whatever list arrives. Replaced wholesale from
	   the controller (registry OnChange chain, presence refresh), never mutated in place. */
	view atomic.Pointer[peerView]

	// presence is what Register and Deregister keep departures with; nil is the 2.5 behaviour.
	presence atomic.Pointer[presenceSources]
	// degraded: see SetDegraded.
	degraded atomic.Bool
	// podLocks serializes Register and Deregister of one pod UID.
	podLocks keyedMutex
	// departing admits Deregister until the shutdown closes it; see closeDepartures.
	departing departureGate
	// now stamps arrivals; tests set it.
	now func() time.Time
	// presenceChanged tells the peer view that presence may have changed without a registry change;
	// set by the controller before serving, nil without one.
	presenceChanged func()
	/* departedWithoutPresence hears of every Deregister acknowledged without presence (node is the
	   agent's as the registry knew it, "" when it did not) and returns once the controller has taken
	   it in; set by the controller before serving, nil without one. */
	departedWithoutPresence func(ctx context.Context, agentID, podUID, node string, at time.Time)
	/* keptPod returns the address a registration the controller keeps without presence (its own, or
	   the previous leader's from the Lease) advertised for the pod, and whether one is kept; nil
	   without one. A new degraded leader may hear a node's Deregister before it saw that agent
	   register. */
	keptPod func(uid string) (string, bool)
	// nodeAddresses returns a node's status.addresses, every type; nil without the node watcher.
	nodeAddresses func(node string) []string
	// nodeWithAddress returns the node whose status.addresses lists an address, "" for none.
	nodeWithAddress func(a netip.Addr) string
	// nodePodCIDRs returns a node's spec.podCIDRs; nil without the node watcher.
	nodePodCIDRs func(node string) []netip.Prefix
	// binding is controller.callerBinding (config.CallerBinding*); empty is the default.
	binding string
	// legacyWarned holds the agent ids legacyRegister has logged.
	legacyWarned sync.Map

	// traceSt is the episode traces' store and reverse tracer (traces.go), built on first use.
	traceOnce sync.Once
	traceSt   *traceState
}

// DepartureStore is the part of the state store Register, Deregister and the peer view use: pod
// departures and the external agents' registry. Implemented by *StateStore.
type DepartureStore interface {
	Departure(uid string) (DepartedFact, bool)
	RecordDeparture(ctx context.Context, uid string, fact DepartedFact) error
	ClearDeparture(uid string)
	External(id string) (ExternalFact, bool)
	PutExternal(id string, fact ExternalFact)
	RefreshExternal(id string, fact ExternalFact, registered time.Time)
	RecordExternalRemoval(ctx context.Context, id string, fact ExternalFact) error
	DeleteExternal(id string)
}

type presenceSources struct {
	store DepartureStore
	pods  AgentPodLookup
	// syncedAt is when sources that can list arrived: the leader's sync the lost grace runs from.
	syncedAt time.Time
}

// What presence reads from the sources besides lookups. Implemented by *StateStore and *PodWatcher.
type (
	departureLister interface{ Snapshot() State }
	agentPodLister  interface{ Snapshot() map[string][]AgentPod }
)

func (p *presenceSources) listable() bool {
	_, store := p.store.(departureLister)
	_, pods := p.pods.(agentPodLister)
	return store && pods
}

// presenceFeed is what the peer view decides presence on.
type presenceFeed struct {
	departed departureLister
	pods     agentPodLister
	syncedAt time.Time
}

// defaultLeaderCheckInterval is how often an open server stream re-checks leadership.
const defaultLeaderCheckInterval = 5 * time.Second

// defaultPeerBroadcastWindow is the coalescing window for peer fan-out: long enough to collapse a
// registration burst (a DaemonSet rollout lands many registers within tens of milliseconds), short
// enough that peer-plan staleness is invisible next to probe intervals and reconnect backoff.
const defaultPeerBroadcastWindow = 200 * time.Millisecond

func NewGRPCServer(
	registry *Registry,
	m *metrics.PrometheusMetrics,
	leaderElection bool,
	isLeader func() bool,
	eventsEnabled bool,
) *GRPCServer {
	return &GRPCServer{
		registry:            registry,
		metrics:             m,
		taskMgr:             NewTaskManager(),
		externalMgr:         NewExternalCheckManager(),
		watchers:            make(map[string]map[*peerWatcher]struct{}),
		gate:                leaderGate{enabled: leaderElection, isLeader: isLeader},
		eventsEnabled:       eventsEnabled,
		eventSubs:           make(map[string]chan *pb.Event),
		leaderCheckInterval: defaultLeaderCheckInterval,
		peerBroadcastWindow: defaultPeerBroadcastWindow,
		stopCh:              make(chan struct{}),
		now:                 time.Now,
	}
}

/*
SetPresenceSources gives Register and Deregister the state store and the pod watcher, or takes them
away with nil (standby, degraded, a leader that has not read its state yet): without a store a
Deregister carrying a pod UID answers Unavailable unless SetDegraded is on, and without the pod
watcher the registry keeps registrations by id. A typed nil counts as nil.

Sources that can both list also feed the peer view (currentPresence), and the first call that gives
such sources is taken as the leader's sync: the lost grace runs from it, and later calls with
listable sources keep it. The pod watcher's OnChange is taken for the peer view's refresh. A call
that gives a pod watcher where there was none (the end of the leader's sync, or of degraded mode)
checks the registrations taken without one (recheckRegistrations).
*/
func (s *GRPCServer) SetPresenceSources(store DepartureStore, pods AgentPodLookup) {
	if st, ok := store.(*StateStore); ok && st == nil {
		store = nil
	}
	if pw, ok := pods.(*PodWatcher); ok && pw == nil {
		pods = nil
	}
	if pods != nil && s.podLookup() == nil {
		defer s.recheckRegistrations()
	}
	s.registry.SetPodLookup(pods)
	if store == nil && pods == nil {
		s.presence.Store(nil)
		s.notifyPresence()
		return
	}
	next := &presenceSources{store: store, pods: pods, syncedAt: s.now()}
	if prev := s.presence.Load(); prev != nil && prev.listable() && next.listable() {
		next.syncedAt = prev.syncedAt
	}
	s.presence.Store(next)
	if w, ok := pods.(interface{ OnChange(fn func()) }); ok {
		w.OnChange(s.notifyPresence)
	}
	s.notifyPresence()
}

/*
recheckRegistrations runs checkRegister over every registration with a caller once the pod watcher
is there, and drops those it refuses: until then a Register was taken from anyone, and one sent on a
hung node's behalf in that window would stay. A real agent dropped here is answered NotFound on its
next heartbeat and registers again, checked then. A registration replaced meanwhile is kept. Not
checked: one without a caller (made in process), an external one, and callerBinding off.
*/
func (s *GRPCServer) recheckRegistrations() {
	if s.bindingIs(config.CallerBindingOff) || s.podLookup() == nil {
		return
	}
	stale := map[string]time.Time{}
	agents := s.registry.GetAll()
	for i := range agents {
		a := &agents[i]
		if a.IsExternal() || a.Caller == "" {
			continue
		}
		caller, _ := netip.ParseAddr(a.Caller)
		if code, why := s.checkRegister(caller, a, a.ID); code != codes.OK {
			slog.Warn("registration dropped: taken without the pod informer, its caller does not pass the binding",
				"id", a.ID, "node", a.NodeName, "pod", a.PodUID, "caller", a.Caller, "code", code, "why", why)
			stale[a.ID] = a.JoinedAt
		}
	}
	if len(stale) > 0 {
		s.registry.DropRegistrations(stale)
	}
}

// recheckRegistration is recheckRegistrations for the one registration a Register has just made
// (Register says when); the refusal is the one bindRegister would have answered.
func (s *GRPCServer) recheckRegistration(ctx context.Context, a *model.AgentInfo) error {
	caller, inProcess := callerOf(ctx)
	if inProcess || a.IsExternal() || s.bindingIs(config.CallerBindingOff) {
		return nil
	}
	code, why := s.checkRegister(caller, a, a.ID)
	if code == codes.OK {
		return nil
	}
	slog.Warn("registration dropped: taken without the pod informer, its caller does not pass the binding",
		"id", a.ID, "node", a.NodeName, "pod", a.PodUID, "caller", a.Caller, "code", code, "why", why)
	s.registry.DropRegistrations(map[string]time.Time{a.ID: a.JoinedAt})
	if code == codes.Unavailable {
		return errAgentPodNotListed
	}
	return status.Error(codes.PermissionDenied, "register: the call does not come from the agent pod it names")
}

// currentPresence is presence for the peer view: sources that can list, on a leader that is not
// degraded. Otherwise the peer view is built from the registry.
func (s *GRPCServer) currentPresence() (presenceFeed, bool) {
	p := s.presence.Load()
	if p == nil || s.degraded.Load() || !p.listable() {
		return presenceFeed{}, false
	}
	return presenceFeed{
		departed: p.store.(departureLister),
		pods:     p.pods.(agentPodLister),
		syncedAt: p.syncedAt,
	}, true
}

func (s *GRPCServer) notifyPresence() {
	if fn := s.presenceChanged; fn != nil {
		fn()
	}
}

/*
SetDegraded says this leader runs without presence (no rights, informers not synced, no usable
store): a Deregister without a store is then acknowledged at once, the controller keeping the
departure until the state can take it, and the peer view is the registry's plus the silent nodes
the controller keeps. Not degraded and without a store, the leader has not loaded
its state yet and a Deregister carrying a pod UID answers Unavailable.
*/
func (s *GRPCServer) SetDegraded(on bool) {
	s.degraded.Store(on)
	s.notifyPresence()
}

func (s *GRPCServer) departures() DepartureStore {
	if p := s.presence.Load(); p != nil {
		return p.store
	}
	return nil
}

// externals is the store external agents are kept in: none while degraded, where they are the 2.5
// ones.
func (s *GRPCServer) externals() DepartureStore {
	if s.degraded.Load() {
		return nil
	}
	return s.departures()
}

func (s *GRPCServer) podLookup() AgentPodLookup {
	if p := s.presence.Load(); p != nil {
		return p.pods
	}
	return nil
}

// Shutdown ends every open server-streaming handler so a subsequent grpc.Server.GracefulStop can
// complete; it is idempotent and safe to call concurrently with PublishEvent and
// BroadcastPeerUpdate.
func (s *GRPCServer) Shutdown() {
	s.stopOnce.Do(func() { close(s.stopCh) })
}

// TaskManager exposes the task dispatcher so the HTTP diagnostics handler can
// dispatch on-demand tasks over the same streams agents watch.
func (s *GRPCServer) TaskManager() *TaskManager {
	return s.taskMgr
}

// ExternalCheckManager exposes the continuous external-check assignment store
// so the HTTP PUT handler can fan changes out over the same streams agents
// watch.
func (s *GRPCServer) ExternalCheckManager() *ExternalCheckManager {
	return s.externalMgr
}

// RegisterService registers the controller's gRPC services; EventStream is only registered when
// controller.events.enabled.
func (s *GRPCServer) RegisterService(srv *grpc.Server) {
	pb.RegisterAgentRegistryServer(srv, s)
	if s.eventsEnabled {
		pb.RegisterEventStreamServer(srv, s)
	}
}

// RegisterGatewayService registers only the agent-facing service on the external gateway. The
// EventStream subscription carries no identity the gateway could pin, and its events include the
// task ids a caller would need to answer another agent's diagnostics.
func (s *GRPCServer) RegisterGatewayService(srv *grpc.Server) {
	pb.RegisterAgentRegistryServer(srv, s)
}

/*
peerView is one generation of what the peer lists say: the plan (nil is full mesh), the peers it was
planned over with lost ones flagged, and every echo endpoint the lists carry, registrations the plan
leaves out included. A view without peers (fromRegistry) cuts its lists from the registry when they
are asked for: what a server without a controller, or a plan set on its own, serves.
*/
type peerView struct {
	plan         meshplan.Plan
	peers        []model.AgentInfo
	echoes       []model.AgentInfo
	fromRegistry bool
}

// SetPeerPlan installs the probe plan applied to the registry's agents in every peer list this server
// emits; nil restores full mesh. The controller installs whole views instead (setPeerView).
func (s *GRPCServer) SetPeerPlan(p meshplan.Plan) {
	s.view.Store(&peerView{plan: p, fromRegistry: true})
}

/*
setPeerView installs v and reports whether the lists it gives differ from the view in force; with
force it reports a change without comparing. Called under the registry's notifyMu, so views replace
each other in mutation order and Register's own lists below always come from a view that already
includes the agent it just accepted.
*/
func (s *GRPCServer) setPeerView(v *peerView, force bool) bool {
	prev := s.view.Swap(v)
	return force || !samePeerView(prev, v)
}

// CurrentPlan returns the probe plan in force; nil means full mesh. The returned map is shared and
// read-only by contract (a Plan is never mutated after meshplan.Build) — the topology snapshot
// reads it to render which pairs are intended to probe.
func (s *GRPCServer) CurrentPlan() meshplan.Plan {
	if v := s.view.Load(); v != nil {
		return v.plan
	}
	return nil
}

// currentPeers is the view in force with its peers and echoes in hand.
func (s *GRPCServer) currentPeers() (plan meshplan.Plan, peers, echoes []model.AgentInfo) {
	v := s.view.Load()
	if v == nil || v.fromRegistry {
		all := s.registry.GetAll()
		if v != nil {
			plan = v.plan
		}
		return plan, all, all
	}
	return v.plan, v.peers, v.echoes
}

// peerListFor cuts agentID's list from peers: everyone else, reduced to the planned subset. An agent
// MISSING from a non-nil plan gets nothing rather than everything: the plan is rebuilt on every
// registry change, so a missing entry means the agent is not in the snapshot the plan was built
// from, and its own (re-)registration is what repairs it.
func peerListFor(plan meshplan.Plan, agentID string, peers []model.AgentInfo) []*pb.AgentMeta {
	var allowed []string
	if plan != nil {
		allowed = plan[agentID]
	}
	out := make([]*pb.AgentMeta, 0, len(peers))
	for i := range peers {
		if peers[i].ID == agentID || (plan != nil && !planContains(allowed, peers[i].ID)) {
			continue
		}
		out = append(out, peerToProto(peers[i]))
	}
	return out
}

// planContains is a linear scan on purpose: a planned peer list is probersPerNode entries plus up to
// zones-1 zone repairs, where a per-lookup map build would cost more than it saves.
func planContains(allowed []string, id string) bool {
	return slices.Contains(allowed, id)
}

// Register accepts an agent into the registry; leader-only when leader election is enabled, or the
// Service round-robin would split the agents across replicas and each would plan its own mesh.
func (s *GRPCServer) Register(ctx context.Context, req *pb.RegisterRequest) (*pb.RegisterResponse, error) {
	if s.gate.lost() {
		return nil, errNotLeader
	}
	arrival := s.now()

	agentMeta := req.GetAgent()
	// GetAgent() is nil-safe, so an empty request (an agent started without the downward-API env)
	// would otherwise register AgentInfo{} and hand the fleet a peer with no address to probe.
	if err := validateAgentMeta(agentMeta); err != nil {
		return nil, status.Error(codes.InvalidArgument, err.Error())
	}

	info := model.AgentInfo{
		ID:       agentMeta.GetId(),
		NodeName: agentMeta.GetNodeName(),
		PodName:  agentMeta.GetPodName(),
		PodIP:    agentMeta.GetPodIp(),
		PodUID:   podUIDOf(ctx, agentMeta.GetPodUid()),
		Caller:   callerString(ctx),
		Zone:     agentMeta.GetZone(),
		Labels:   registrantLabels(ctx, agentMeta.GetLabels()),
		// Retained so the diagnostics handler can gate external destinations on
		// what this agent build actually supports.
		Capabilities: agentMeta.GetCapabilities(),
		// 0 = the agent predates the port fields; peers then fall back to their own configured port.
		HTTPPort:    int(agentMeta.GetHttpPort()),
		UDPPort:     int(agentMeta.GetUdpPort()),
		MetricsPort: int(agentMeta.GetMetricsPort()),
		// Optional and advisory: a value that is not a plain address is dropped, never a refusal.
		HostIP:        uplinkAddress(agentMeta.GetHostIp()),
		UplinkGateway: uplinkAddress(agentMeta.GetUplinkGateway()),
	}

	if info.PodUID != "" {
		defer s.podLocks.lock(info.PodUID)()
	}
	if info.IsExternal() {
		defer s.podLocks.lock(externalLockKey(info.ID))()
		// Its arrival, not when it got past the lock: presence lifts only a removal older than that.
		info.JoinedAt = arrival
	}
	// Under the pod's lock, so that two first uses of one pod cannot both pass.
	unchecked := false
	if !gatewayCaller(ctx) {
		unchecked = s.podLookup() == nil
		if err := s.bindRegister(ctx, &info); err != nil {
			return nil, err
		}
	}
	/* The agent cancels a registration in flight on SIGTERM before it deregisters, and on one
	   connection the cancellation arrives ahead of the Deregister; committing it now would put a
	   leaving agent back and could erase its departure. */
	if err := ctx.Err(); err != nil {
		return nil, status.FromContextError(err).Err()
	}

	info.HostIP = s.traceAddress(&info)
	resolved, err := s.registry.RegisterAgent(info)
	if err != nil {
		// ErrSuperseded, the one refusal: the agent retries it like any failed registration, until
		// its pod goes.
		return nil, status.Error(codes.FailedPrecondition, err.Error())
	}
	/* A call taken without the pod informer waits for the registry like any other, and presence may
	   come on meanwhile: recheckRegistrations then went over the registrations it found, this one not
	   among them. It is checked here as it would have been there. */
	if unchecked && s.podLookup() != nil {
		if err := s.recheckRegistration(ctx, &resolved); err != nil {
			return nil, err
		}
	}
	s.clearDeparture(info.PodUID, arrival)
	if resolved.IsExternal() {
		s.recordExternal(&resolved, arrival)
	}

	plan, peers, echoes := s.currentPeers()
	return &pb.RegisterResponse{
		AgentId:     resolved.ID,
		Peers:       peerListFor(plan, resolved.ID, peers),
		ServerTime:  timestamppb.Now(),
		Agent:       agentInfoToProto(resolved),
		FleetEchoes: fleetEchoes(echoes),
	}, nil
}

/*
clearDeparture drops the departure of uid once its agent registered again, but only a departure
older than this registration's arrival: a Register sent before the SIGTERM can be handled after the
Deregister that followed it. Clears are unconditional writes, so nothing is queued without a fact.
*/
func (s *GRPCServer) clearDeparture(uid string, arrival time.Time) {
	store := s.departures()
	if uid == "" || store == nil {
		return
	}
	if fact, ok := store.Departure(uid); ok && fact.At.Before(arrival) {
		store.ClearDeparture(uid)
	}
}

/*
recordExternal keeps an external agent's registration in the state, so a later leader can list it
and tell how long it has been silent. A removal recorded after this registration arrived stays: the
agent sent it before its Deregister, and its registration runs out on its own. A fact that still
describes the agent and was seen within the hour is left as it is (externalCurrent).
*/
func (s *GRPCServer) recordExternal(a *model.AgentInfo, arrival time.Time) {
	store := s.externals()
	if store == nil {
		return
	}
	cur, ok := store.External(a.ID)
	if ok && !cur.Removed.IsZero() && !cur.Removed.Before(arrival) {
		return
	}
	next := externalFactOf(a, arrival)
	if ok && cur.Removed.IsZero() && externalCurrent(&cur, &next, externalSeenRefresh) {
		return
	}
	store.PutExternal(a.ID, next)
}

// externalLockKey serializes Register and Deregister of one external agent; no pod UID looks like it.
func externalLockKey(id string) string { return "external\x00" + id }

// podUIDOf is the pod UID a registrant may claim: none through the gateway, whose hosts run in no
// pod and must not name, supersede or depart one.
func podUIDOf(ctx context.Context, uid string) string {
	if gatewayCaller(ctx) {
		return ""
	}
	return uid
}

func gatewayCaller(ctx context.Context) bool {
	gateway, _ := ctx.Value(gatewayCallerKey{}).(bool)
	return gateway
}

// gatewayCallerKey marks a request that came in through the external gateway's interceptor.
type gatewayCallerKey struct{}

func withGatewayCaller(ctx context.Context) context.Context {
	return context.WithValue(ctx, gatewayCallerKey{}, true)
}

// registrantLabels is labels with model.LabelExternal set by the listener, not by the agent: every
// gateway registrant runs outside the cluster, and the in-cluster listener serves pods and nodes only.
// The agent's own value is never trusted, so it can neither publish itself as a scrape target nor
// pose as a DaemonSet agent.
func registrantLabels(ctx context.Context, labels map[string]string) map[string]string {
	gateway := gatewayCaller(ctx)
	if _, claimed := labels[model.LabelExternal]; !gateway && !claimed {
		return labels
	}
	out := make(map[string]string, len(labels)+1)
	for k, v := range labels {
		if k != model.LabelExternal {
			out[k] = v
		}
	}
	if gateway {
		out[model.LabelExternal] = "true"
	}
	return out
}

// maxPort bounds the port fields of AgentMeta: they are uint32 on the wire, so a value no socket
// can bind has to be refused here rather than published to the fleet as a peer to dial.
const maxPort = 65535

// validateAgentMeta rejects a registration that cannot describe a probe target. The PodIP has to
// PARSE and be probeable: a peer with a malformed or loopback address is a checker target that can
// never connect, published to every other agent in the fleet. Ports are optional (0 = a pre-2.4.0
// agent), but never > 65535.
func validateAgentMeta(m *pb.AgentMeta) error {
	switch {
	case m == nil:
		return errors.New("register: no agent metadata")
	case m.GetId() == "":
		return errors.New("register: agent id is empty")
	case m.GetNodeName() == "":
		return errors.New("register: node name is empty")
	case m.GetPodIp() == "":
		return errors.New("register: pod IP is empty")
	case net.ParseIP(m.GetPodIp()) == nil:
		return fmt.Errorf("register: pod IP %q is not an IP address", m.GetPodIp())
	case config.UnreachableAdvertiseAddress(net.ParseIP(m.GetPodIp())) != "":
		return fmt.Errorf("register: pod IP %q is %s, which peers cannot probe; "+
			"set agent.advertiseAddress to an address they can reach",
			m.GetPodIp(), config.UnreachableAdvertiseAddress(net.ParseIP(m.GetPodIp())))
	case m.GetHttpPort() > maxPort:
		return fmt.Errorf("register: http_port %d is out of range", m.GetHttpPort())
	case m.GetUdpPort() > maxPort:
		return fmt.Errorf("register: udp_port %d is out of range", m.GetUdpPort())
	case m.GetMetricsPort() > maxPort:
		return fmt.Errorf("register: metrics_port %d is out of range", m.GetMetricsPort())
	}
	return validateAgentBounds(m)
}

/*
Bounds of what a registration may carry. The in-cluster port takes it from anyone who reaches it,
and every field lands in the registry, in the peer lists of the whole fleet, in log lines and, for
an in-cluster agent, in the election Lease. Names follow Kubernetes: a node or pod name is a DNS
subdomain, the agent id joins the two (model.AgentID), labels have the Kubernetes label limits.
*/
const (
	maxNameLen       = 253
	maxAgentIDLen    = 2*maxNameLen + 1
	maxZoneLen       = 253
	maxLabels        = 16
	maxLabelKeyLen   = 317 // a 253-byte prefix, a slash and a 63-byte name
	maxLabelValueLen = 63
	maxCapabilities  = 32
	maxCapabilityLen = 64
)

func validateAgentBounds(m *pb.AgentMeta) error {
	for _, f := range []struct {
		what  string
		value string
		limit int
	}{
		{"agent id", m.GetId(), maxAgentIDLen},
		{"node name", m.GetNodeName(), maxNameLen},
		{"pod name", m.GetPodName(), maxNameLen},
		{"pod_uid", m.GetPodUid(), maxPodUIDLen},
		{"zone", m.GetZone(), maxZoneLen},
	} {
		if err := boundedText("register: "+f.what, f.value, f.limit); err != nil {
			return err
		}
	}
	if n := len(m.GetLabels()); n > maxLabels {
		return fmt.Errorf("register: %d labels, more than %d", n, maxLabels)
	}
	for k, v := range m.GetLabels() {
		if k == "" {
			return errors.New("register: a label key is empty")
		}
		if err := boundedText("register: a label key", k, maxLabelKeyLen); err != nil {
			return err
		}
		if err := boundedText("register: label "+strconv.Quote(k)+"'s value", v, maxLabelValueLen); err != nil {
			return err
		}
	}
	if n := len(m.GetCapabilities()); n > maxCapabilities {
		return fmt.Errorf("register: %d capabilities, more than %d", n, maxCapabilities)
	}
	for _, c := range m.GetCapabilities() {
		if err := boundedText("register: a capability", c, maxCapabilityLen); err != nil {
			return err
		}
	}
	return nil
}

// boundedText refuses s longer than limit bytes or holding a control character; the error names the
// field, never the value, which may be anything.
func boundedText(what, s string, limit int) error {
	if len(s) > limit {
		return fmt.Errorf("%s is %d bytes, more than %d", what, len(s), limit)
	}
	if i := strings.IndexFunc(s, unicode.IsControl); i >= 0 {
		return fmt.Errorf("%s has a control character at byte %d", what, i)
	}
	return nil
}

// checkAgentID bounds the agent id of the calls after Register, which log it and key streams by it.
func checkAgentID(id string) error {
	if err := boundedText("agent id", id, maxAgentIDLen); err != nil {
		return status.Error(codes.InvalidArgument, err.Error())
	}
	return nil
}

/*
maxPodUIDLen bounds the pod UID a caller may name; a Kubernetes UID is 36 bytes. The in-cluster port
takes calls from anyone who reaches it, and a fact is replayed with every later state write until
it lands, so one oversized UID would otherwise fail every departure after it.
*/
const maxPodUIDLen = 64

/*
knownPod reports whether uid is a pod this leader can vouch for: one the registry holds a
registration of, one the pod watcher lists, or, degraded, one the controller keeps a registration
of. Anyone who reaches the in-cluster port can call Deregister, and a departure reads as planned, so
a UID nobody here knows records nothing: that pod then counts as lost or terminating, which errs
towards a page.
*/
func (s *GRPCServer) knownPod(uid string) bool {
	if uid == "" {
		return false
	}
	if s.registry.HasPod(uid) {
		return true
	}
	if pods := s.podLookup(); pods != nil {
		if _, ok := pods.PodByUID(uid); ok {
			return true
		}
	}
	if fn := s.keptPod; fn != nil && s.degraded.Load() {
		_, ok := fn(uid)
		return ok
	}
	return false
}

/*
callerIsPod reports whether a Deregister naming the pod uid came from that pod. For a pod the watcher
lists that is a caller podAccepts takes, or, for a hostNetwork pod and under callerBinding node, the
address its registration came from (a first use: an overlay's tunnel address that nothing lists).
For a pod the watcher does not list it is the address its registration came from, else, degraded,
the address the kept registration advertised. For a pod-network pod under strict the watcher's answer
wins over a registration because a leader without the informer takes a Register from anyone
(bindRegister). A caller on the pod's own address passes: under hostNetwork, and under node for
every process on the node outside a pod network, that is every process on the node. With
callerBinding off any caller passes, and one that fails the check is logged and counted.
*/
func (s *GRPCServer) callerIsPod(ctx context.Context, uid string) bool {
	caller, inProcess := callerOf(ctx)
	if inProcess {
		return true
	}
	if caller.IsValid() && s.deregisterCallerIsPod(uid, caller) {
		return true
	}
	if s.bindingIs(config.CallerBindingOff) {
		s.callerUnbound(callDeregister, unboundBindingOff, "", "", uid, caller)
		return true
	}
	return false
}

func (s *GRPCServer) deregisterCallerIsPod(uid string, caller netip.Addr) bool {
	if pods := s.podLookup(); pods != nil {
		if p, ok := pods.PodByUID(uid); ok {
			if s.podAccepts(&p, caller) {
				return true
			}
			addrs := s.podOwnAddresses(&p)
			if p.HostNetwork || s.bindingIs(config.CallerBindingNode) {
				addrs = append(addrs, parseAddrs(s.registry.PodCallers(uid))...)
			}
			if len(addrs) > 0 {
				return slices.Contains(addrs, caller)
			}
		}
	}
	if callers := s.registry.PodCallers(uid); len(callers) > 0 {
		return slices.Contains(parseAddrs(callers), caller)
	}
	if fn := s.keptPod; fn != nil && s.degraded.Load() {
		if ip, ok := fn(uid); ok && ip != "" {
			return slices.Contains(parseAddrs([]string{ip}), caller)
		}
	}
	return false
}

/*
podOwnAddresses is the listed agent pod p's own addresses: its IPs (every family) and, for a
hostNetwork pod or under callerBinding node, its node's status.addresses. A node with several
interfaces may send a hostNetwork agent's traffic from any of them, and kube-proxy masqueradeAll
sends a pod's call to the Service from its node's address when no tunnel is in the way.
*/
func (s *GRPCServer) podOwnAddresses(p *AgentPod) []netip.Addr {
	addrs := parseAddrs(p.PodIPs)
	if p.HostNetwork || s.bindingIs(config.CallerBindingNode) {
		addrs = append(addrs, parseAddrs(s.addressesOfNode(p.NodeName))...)
	}
	return addrs
}

/*
podAccepts reports whether caller is one of the listed pod p's own addresses or, under callerBinding
node, inside its node's spec.podCIDRs: on an overlay with host-local IPAM (flannel VXLAN, kubenet)
kube-proxy masqueradeAll sends a pod's call from the node's tunnel address, which lies there. The
podCIDRs count only while p's own IP lies in them. kube-controller-manager gives every Node a
podCIDR whatever the IPAM, and with Calico IPAM over a kubeadm podSubnet pods of other nodes hold
addresses inside it: there the range says nothing about who calls, and the call goes on to the
pod's first use. So does a hostNetwork pod's, whose addresses are its node's.
*/
func (s *GRPCServer) podAccepts(p *AgentPod, caller netip.Addr) bool {
	if !caller.IsValid() {
		return false
	}
	if slices.Contains(s.podOwnAddresses(p), caller) {
		return true
	}
	if s.bindingIs(config.CallerBindingNode) && s.nodePodCIDRs != nil {
		cidrs := s.nodePodCIDRs(p.NodeName)
		within := func(a netip.Addr) bool {
			return slices.ContainsFunc(cidrs, func(c netip.Prefix) bool { return c.Contains(a) })
		}
		return within(caller) && slices.ContainsFunc(parseAddrs(p.PodIPs), within)
	}
	return false
}

// bindingIs reports whether controller.callerBinding is mode; unset is the default, node.
func (s *GRPCServer) bindingIs(mode string) bool {
	b := s.binding
	if b == "" {
		b = config.CallerBindingNode
	}
	return b == mode
}

// The labels of controller_callers_unbound_total.
const (
	callRegister       = "register"
	callDeregister     = "deregister"
	unboundFirstUse    = "first_use"
	unboundFirstUsePod = "first_use_pod"
	unboundUnverified  = "unverified"
	unboundBindingOff  = "binding_off"
	unboundLegacy      = "legacy"
)

var errAgentPodNotListed = status.Error(codes.Unavailable, "register: the pod informer does not list this agent pod's address yet")

/*
bindRegister decides whether an in-cluster Register may come from its caller. A registration is what
presence reads as the node's agent speaking, so one sent on a hung node's behalf would hide its
NodeLost. With the pod informer:
  - a pod UID must be one the informer lists, on the node the registration names, and the caller one
    podAccepts takes for that pod;
  - without a UID (an agent older than 3.0, during the rollout) the caller must be one podAccepts
    takes for an agent pod the informer lists on that node;
  - an address no Node lists and no other node's agent pod has is taken on first use: for a
    hostNetwork pod (an overlay's tunnel device, behind kube-proxy) when no registration naming the
    node came from elsewhere, and under callerBinding node for a pod-network pod named by its UID
    (masqueradeAll on an overlay whose tunnel address lies outside the node's podCIDRs: Calico IPIP
    or VXLAN, Cilium tunnel) when no registration of that pod came from elsewhere. Logged and
    counted; while that registration lives, its calls must come from the same address;
  - under callerBinding node a Register without a UID is taken from anywhere while the informer
    lists an agent pod older than 3.0 on its node (legacyRegister): the rollout from 2.5.x.

A UID the informer does not list, or a pod listed without an address, is Unavailable: the informer
may be behind the pod's start, and the agent retries. Any other caller is PermissionDenied, or, with
callerBinding off, passes logged and counted. Without the informer (degraded, or a leader before its
sync) nothing is checked, as in 2.5; a caller that is neither the address the registration
advertises nor one of its node's is logged and counted. recheckRegistrations runs the same check
over those once the informer is there.
*/
func (s *GRPCServer) bindRegister(ctx context.Context, info *model.AgentInfo) error {
	caller, inProcess := callerOf(ctx)
	if inProcess {
		return nil
	}
	code, why := s.checkRegister(caller, info, "")
	switch {
	case code == codes.OK:
		return nil
	case s.bindingIs(config.CallerBindingOff):
		s.callerUnbound(callRegister, unboundBindingOff, info.ID, info.NodeName, info.PodUID, caller)
		return nil
	case code == codes.Unavailable:
		return errAgentPodNotListed
	}
	slog.Warn("registration refused: the call does not come from the agent pod it names",
		"id", info.ID, "node", info.NodeName, "pod", info.PodUID, "caller", caller, "why", why)
	return status.Error(codes.PermissionDenied, "register: the call does not come from the agent pod it names")
}

/*
checkRegister is bindRegister's decision for a call from caller; why explains a PermissionDenied.
self is the id of a registration being checked again (recheckRegistrations), whose own address does
not count as an earlier use; "" for a call.
*/
func (s *GRPCServer) checkRegister(caller netip.Addr, info *model.AgentInfo, self string) (code codes.Code, why string) {
	pods := s.podLookup()
	if pods == nil {
		advertised := parseAddrs(append([]string{info.PodIP}, s.addressesOfNode(info.NodeName)...))
		if !caller.IsValid() || !slices.Contains(advertised, caller) {
			s.callerUnbound(callRegister, unboundUnverified, info.ID, info.NodeName, info.PodUID, caller)
		}
		return codes.OK, ""
	}

	var candidates []AgentPod
	if info.PodUID != "" {
		p, ok := pods.PodByUID(info.PodUID)
		if !ok {
			return codes.Unavailable, ""
		}
		if p.NodeName != info.NodeName {
			return codes.PermissionDenied, "the pod runs on node " + p.NodeName
		}
		candidates = []AgentPod{p}
	} else if lister, ok := pods.(agentPodLister); ok {
		candidates = lister.Snapshot()[info.NodeName]
	}

	listed, hostNetwork := false, false
	for i := range candidates {
		p := &candidates[i]
		if s.podAccepts(p, caller) {
			return codes.OK, ""
		}
		hostNetwork = hostNetwork || p.HostNetwork
		// A pod-network pod's node addresses are known before its own IP: still unlisted.
		listed = listed || len(parseAddrs(p.PodIPs)) > 0 || (p.HostNetwork && len(s.podOwnAddresses(p)) > 0)
	}
	switch {
	case hostNetwork && caller.IsValid():
		return s.firstUse(caller, info, s.registry.CallersOf(info.NodeName, "", self), unboundFirstUse)
	case !listed:
		return codes.Unavailable, ""
	case info.PodUID != "" && caller.IsValid() && s.bindingIs(config.CallerBindingNode):
		return s.firstUse(caller, info, s.registry.CallersOf("", info.PodUID, self), unboundFirstUsePod)
	case info.PodUID == "" && s.bindingIs(config.CallerBindingNode) &&
		slices.ContainsFunc(candidates, func(p AgentPod) bool { return !p.SendsPodUID }):
		s.legacyRegister(info, caller)
		return codes.OK, ""
	}
	return codes.PermissionDenied, "not an address of the agent pod"
}

/*
legacyRegister counts a Register without a pod UID taken from an address nothing ties to its pod,
while the node runs an agent pod older than 3.0 (no pod UID env): during the DaemonSet rollout from
2.5.x behind masqueradeAll on a tunnel, such an agent has nothing else to be bound by, and refusing
it would read its node lost for a planned rollout. As 2.5 did; logged once per agent.
*/
func (s *GRPCServer) legacyRegister(info *model.AgentInfo, caller netip.Addr) {
	if _, seen := s.legacyWarned.LoadOrStore(info.ID, struct{}{}); !seen {
		slog.Warn("registration of an agent older than 3.0 accepted unbound while its node runs one",
			"id", info.ID, "node", info.NodeName, "caller", caller)
	}
	if s.metrics != nil {
		s.metrics.ControllerCallersUnbound.WithLabelValues(callRegister, unboundLegacy).Inc()
	}
}

// firstUse takes caller for info's registration when no earlier one in pinned came from elsewhere
// and the address is not another node's; a first use is logged and counted with reason.
func (s *GRPCServer) firstUse(caller netip.Addr, info *model.AgentInfo, pinned []string, reason string) (code codes.Code, why string) {
	if owner := s.addressOwner(caller); owner != "" && owner != info.NodeName {
		return codes.PermissionDenied, "the address is node " + owner + "'s"
	}
	addrs := parseAddrs(pinned)
	switch {
	case len(addrs) == 0:
		s.callerUnbound(callRegister, reason, info.ID, info.NodeName, info.PodUID, caller)
		return codes.OK, ""
	case slices.Contains(addrs, caller):
		return codes.OK, ""
	}
	return codes.PermissionDenied, "the registration came from " + addrs[0].String()
}

/*
addressOwner is the node an address belongs to by what the informers list: a Node's status.addresses
or an agent pod's IP. "" for neither. spec.podCIDRs are left out: with Calico IPAM over a kubeadm
podSubnet a node's tunnel address may lie in another node's podCIDR.
*/
func (s *GRPCServer) addressOwner(a netip.Addr) string {
	if fn := s.nodeWithAddress; fn != nil {
		if node := fn(a); node != "" {
			return node
		}
	}
	if lister, ok := s.podLookup().(agentPodLister); ok {
		for node, pods := range lister.Snapshot() {
			for i := range pods {
				if !pods[i].HostNetwork && slices.Contains(parseAddrs(pods[i].PodIPs), a) {
					return node
				}
			}
		}
	}
	return ""
}

func (s *GRPCServer) addressesOfNode(node string) []string {
	if fn := s.nodeAddresses; fn != nil {
		return fn(node)
	}
	return nil
}

// callerUnbound logs and counts a call taken from a caller not tied to the agent pod; node and id
// are empty for a Deregister, which names neither.
func (s *GRPCServer) callerUnbound(call, reason, id, node, uid string, caller netip.Addr) {
	slog.Warn("call accepted from an address that is not the agent pod's or its node's",
		"call", call, "reason", reason, "id", id, "node", node, "pod", uid, "caller", caller)
	if s.metrics != nil {
		s.metrics.ControllerCallersUnbound.WithLabelValues(call, reason).Inc()
	}
}

func (s *GRPCServer) refuseCaller(ctx context.Context, req *pb.DeregisterRequest) error {
	caller, _ := callerOf(ctx)
	slog.Warn("departure refused: the call does not come from the pod it names",
		"id", req.GetAgentId(), "pod", req.GetPodUid(), "caller", caller)
	return status.Error(codes.PermissionDenied, "deregister: the call does not come from the pod it names")
}

func parseAddrs(ips []string) []netip.Addr {
	out := make([]netip.Addr, 0, len(ips))
	for _, ip := range ips {
		if a, err := netip.ParseAddr(ip); err == nil {
			out = append(out, a.Unmap().WithZone(""))
		}
	}
	return out
}

/*
callerOf is the address a call came from, IPv4-mapped addresses unmapped. inProcess is a call made
inside this process (tests): gRPC gives every call it serves a peer, so a call over the network
never lacks one. A peer whose address does not parse returns an invalid address, which matches no
pod.
*/
func callerOf(ctx context.Context) (addr netip.Addr, inProcess bool) {
	p, ok := peer.FromContext(ctx)
	if !ok {
		return netip.Addr{}, true
	}
	if p.Addr == nil {
		return netip.Addr{}, false
	}
	ap, err := netip.ParseAddrPort(p.Addr.String())
	if err != nil {
		return netip.Addr{}, false
	}
	return ap.Addr().Unmap().WithZone(""), false
}

// callerString is callerOf for keeping on a registration: empty in process or unparsed.
func callerString(ctx context.Context) string {
	if a, _ := callerOf(ctx); a.IsValid() {
		return a.String()
	}
	return ""
}

// Heartbeat is deliberately not leader-gated: a non-leader holds no agents, so the lookup below
// already answers NotFound, which is the code that drives the agent's re-registration.
func (s *GRPCServer) Heartbeat(ctx context.Context, req *pb.HeartbeatRequest) (*emptypb.Empty, error) {
	if err := checkAgentID(req.GetAgentId()); err != nil {
		return nil, err
	}
	if !s.heartbeatFromItsAgent(ctx, req.GetAgentId()) {
		return nil, status.Errorf(codes.NotFound, "agent %s not registered", req.GetAgentId())
	}
	if !s.registry.Heartbeat(req.GetAgentId()) {
		slog.Warn("heartbeat from unknown agent", "id", req.GetAgentId())
		return nil, status.Errorf(codes.NotFound, "agent %s not registered", req.GetAgentId())
	}
	s.registry.UpdateUplinkGateway(req.GetAgentId(), uplinkAddress(req.GetUplinkGateway()))
	return &emptypb.Empty{}, nil
}

/*
heartbeatFromItsAgent reports whether a heartbeat for the registration id may come from its caller.
A heartbeat is what keeps a registration, and agent ids are node name plus pod name: sent for a hung
node's registration from anywhere, it would hide the node's NodeLost as a forged Register did. It
must come from the address its registration came from. Another caller is answered NotFound, as an
unknown agent is: an agent whose own address changed registers again and bindRegister decides.
Not checked: a registration without a caller (made in process), one from behind the gateway, and
callerBinding off.
*/
func (s *GRPCServer) heartbeatFromItsAgent(ctx context.Context, id string) bool {
	caller, inProcess := callerOf(ctx)
	if inProcess || gatewayCaller(ctx) || s.bindingIs(config.CallerBindingOff) {
		return true
	}
	a, ok := s.registry.Get(id)
	if !ok || a.IsExternal() || a.Caller == "" {
		return true
	}
	if caller.IsValid() && a.Caller == caller.String() {
		return true
	}
	slog.Warn("heartbeat refused: it does not come from where the agent registered",
		"id", id, "node", a.NodeName, "registeredFrom", a.Caller, "caller", caller)
	return false
}

/*
Deregister removes an agent from the registry on graceful shutdown, so peers stop probing its dead pod
IP immediately instead of waiting for TTL eviction. Leader-only: the answer is the promise that the
departure is on record, and only the leader keeps that record. With a state store and a pod UID the
fact is written first and the call answers only once it is; a failed write, or no store yet on a
leader that is not degraded, answers Unavailable so the agent retries, and the registration stays
until then. Without a pod UID, or degraded without a store, it is the 2.5 Deregister. Unknown agent
IDs are not an error. A pod UID no one here knows (knownPod) is the 2.5 Deregister too, with nothing
recorded. A known pod UID from a caller that is not that pod (callerIsPod) is refused with
PermissionDenied and changes nothing. A host behind the gateway has its removal recorded the same way
(deregisterExternal).
*/
func (s *GRPCServer) Deregister(ctx context.Context, req *pb.DeregisterRequest) (*emptypb.Empty, error) {
	if s.gate.lost() {
		return nil, errNotLeader
	}
	if n := len(req.GetPodUid()); n > maxPodUIDLen {
		return nil, status.Errorf(codes.InvalidArgument, "deregister: pod_uid is %d bytes, more than %d", n, maxPodUIDLen)
	}
	if err := checkAgentID(req.GetAgentId()); err != nil {
		return nil, err
	}
	at := s.now()
	if gatewayCaller(ctx) {
		return s.deregisterExternal(ctx, req.GetAgentId(), at)
	}
	uid := podUIDOf(ctx, req.GetPodUid())
	if uid != "" {
		if !s.departing.enter() {
			return nil, errNotLeader
		}
		defer s.departing.leave()
	}
	store := s.departures()
	switch {
	case uid == "" || (store == nil && s.degraded.Load()):
		// Asked before DeregisterPod, which takes the registration away.
		known := s.knownPod(uid)
		if known && !s.callerIsPod(ctx, uid) {
			return nil, s.refuseCaller(ctx, req)
		}
		node := s.departedNode(req.GetAgentId(), uid)
		s.registry.DeregisterPod(req.GetAgentId(), uid)
		if fn := s.departedWithoutPresence; fn != nil && store == nil {
			if !known {
				uid = ""
			}
			fn(ctx, req.GetAgentId(), uid, node, at)
		}
		return &emptypb.Empty{}, nil
	case store == nil:
		return nil, errStateNotLoaded
	}

	defer s.podLocks.lock(uid)()
	if !s.knownPod(uid) {
		slog.Warn("departure not recorded: no registration or agent pod has this UID", "id", req.GetAgentId(), "pod", uid)
		s.registry.DeregisterPod(req.GetAgentId(), uid)
		return &emptypb.Empty{}, nil
	}
	if !s.callerIsPod(ctx, uid) {
		return nil, s.refuseCaller(ctx, req)
	}
	fact := DepartedFact{Node: s.departedNode(req.GetAgentId(), uid), At: at}
	if err := store.RecordDeparture(ctx, uid, fact); err != nil {
		slog.Warn("departure not recorded, the agent will retry", "id", req.GetAgentId(), "pod", uid, "error", err)
		return nil, status.Errorf(codes.Unavailable, "departure not recorded: %v", err)
	}
	s.registry.DeregisterPod(req.GetAgentId(), uid)
	// The fact alone changes presence when this leader holds no registration of the pod.
	s.notifyPresence()
	return &emptypb.Empty{}, nil
}

/*
deregisterExternal is Deregister for a host behind the gateway: its removal is written before the
answer, so a later leader reads it departed rather than lost. Degraded it is the 2.5 Deregister; a
leader that has not loaded its state yet answers Unavailable, as for a pod. After a failover the
agent is known by its stored fact only; an agent neither the state nor the registry knows has
nothing to record.
*/
func (s *GRPCServer) deregisterExternal(ctx context.Context, id string, at time.Time) (*emptypb.Empty, error) {
	if !s.departing.enter() {
		return nil, errNotLeader
	}
	defer s.departing.leave()
	store := s.externals()
	switch {
	case store == nil && s.degraded.Load():
		s.registry.Deregister(id)
		return &emptypb.Empty{}, nil
	case store == nil:
		return nil, errStateNotLoaded
	}

	defer s.podLocks.lock(externalLockKey(id))()
	fact, known := store.External(id)
	if a, ok := s.registry.Get(id); ok && a.IsExternal() {
		fact, known = externalFactOf(&a, at), true
	}
	if known {
		fact.Removed = at
		if err := store.RecordExternalRemoval(ctx, id, fact); err != nil {
			slog.Warn("external agent removal not recorded, the agent will retry", "id", id, "error", err)
			return nil, status.Errorf(codes.Unavailable, "departure not recorded: %v", err)
		}
	}
	s.registry.Deregister(id)
	// The removal alone changes presence when this leader holds no registration of the agent.
	s.notifyPresence()
	return &emptypb.Empty{}, nil
}

/*
closeDepartures makes every later Deregister that names its pod, or comes through the gateway,
answer "not the leader", so the agent takes it to the next leader, and returns a channel closed once
the ones in progress have returned. A 2.x in-cluster agent's (no pod UID) records nothing and keeps
the 2.5 answer. The shutdown calls it after its last state write.
*/
func (s *GRPCServer) closeDepartures() <-chan struct{} { return s.departing.close() }

// departureGate counts the Deregisters in progress and, once closed, admits no more.
type departureGate struct {
	mu       sync.Mutex
	closed   bool
	inflight int
	idle     chan struct{}
}

func (g *departureGate) enter() bool {
	g.mu.Lock()
	defer g.mu.Unlock()
	if g.closed {
		return false
	}
	g.inflight++
	return true
}

func (g *departureGate) leave() {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.inflight--
	if g.closed && g.inflight == 0 && g.idle != nil {
		close(g.idle)
		g.idle = nil
	}
}

func (g *departureGate) close() <-chan struct{} {
	g.mu.Lock()
	defer g.mu.Unlock()
	g.closed = true
	if g.idle == nil {
		g.idle = make(chan struct{})
		if g.inflight == 0 {
			close(g.idle)
			ch := g.idle
			g.idle = nil
			return ch
		}
	}
	return g.idle
}

// departedNode is the node a leaving pod was on: its registration's, else the pod watcher's (a new
// leader may never have seen the agent id). Presence reads facts by UID; the node is for people.
func (s *GRPCServer) departedNode(agentID, uid string) string {
	if a, ok := s.registry.Get(agentID); ok && (a.PodUID == "" || a.PodUID == uid) {
		return a.NodeName
	}
	if pods := s.podLookup(); pods != nil {
		if p, ok := pods.PodByUID(uid); ok {
			return p.NodeName
		}
	}
	return ""
}

// WatchPeers server-streams an agent's peer list, which is the probe plan; leader-only when leader
// election is enabled.
func (s *GRPCServer) WatchPeers(req *pb.WatchPeersRequest, stream pb.AgentRegistry_WatchPeersServer) error {
	if s.gate.lost() {
		return errNotLeader
	}
	if err := checkAgentID(req.GetAgentId()); err != nil {
		return err
	}

	agentID := req.GetAgentId()

	w := &peerWatcher{ch: make(chan *pb.PeerUpdate, peerWatcherBuffer), desynced: make(chan struct{})}
	s.mu.Lock()
	if s.watchers[agentID] == nil {
		s.watchers[agentID] = make(map[*peerWatcher]struct{}, 1)
	}
	s.watchers[agentID][w] = struct{}{}
	s.metrics.ControllerGRPCConnections.WithLabelValues().Inc()
	s.mu.Unlock()

	defer func() {
		s.mu.Lock()
		// Only this handler's own watcher, never the id: a reconnecting agent (or any other caller)
		// may hold another stream under the same id, and removing the id would unsubscribe it —
		// that agent's peer list would then freeze with nothing said anywhere.
		if set, ok := s.watchers[agentID]; ok {
			delete(set, w)
			if len(set) == 0 {
				delete(s.watchers, agentID)
			}
		}
		s.metrics.ControllerGRPCConnections.WithLabelValues().Dec()
		s.mu.Unlock()
		close(w.ch)
	}()

	plan, peers, echoes := s.currentPeers()
	// Through the same bounded write as every later update: the FIRST send is the one a subscriber
	// that never reads blocks on.
	initial := &pb.PeerUpdate{
		Type:        pb.PeerUpdate_FULL_SYNC,
		Peers:       peerListFor(plan, agentID, peers),
		Timestamp:   timestamppb.Now(),
		FleetEchoes: fleetEchoes(echoes),
	}
	if err := s.boundedSend(stream.Context(), w.desynced, func() error { return stream.Send(initial) }); err != nil {
		return err
	}

	// A desynced stream ends so that the agent resubscribes: every update is a FULL_SYNC applied by
	// wholesale replacement, so a dropped one would leave the agent on a stale mesh indefinitely.
	return pumpStream(stream.Context(), s, w.ch, w.desynced, stream.Send)
}

var (
	errNotLeader      = status.Error(codes.Unavailable, notLeaderMsg)
	errStateNotLoaded = status.Error(codes.Unavailable, "departure not recorded: the leader has not loaded its state yet")
	errLeadershipLost = status.Error(codes.Unavailable, "leadership lost")
	errShuttingDown   = status.Error(codes.Unavailable, "controller shutting down")
	errDesynced       = status.Error(codes.Unavailable, "peer update dropped: resubscribe for a full sync")
	errNotReading     = status.Error(codes.Unavailable,
		"stream update could not be written: the subscriber is not reading its stream")
)

// pumpStream sends what ch delivers until the client leaves, the controller shuts down, desynced
// fires (a nil one never does) or this replica loses the lease. kube-proxy leaves established
// connections alone, so a demoted replica has to end its streams itself for the client's reconnect
// loop to reach the new leader.
func pumpStream[T any](
	ctx context.Context, s *GRPCServer, ch <-chan T, desynced <-chan struct{}, send func(T) error,
) error {
	leaderCheck := time.NewTicker(s.leaderCheckInterval)
	defer leaderCheck.Stop()

	for {
		select {
		// No manager closes a subscription channel while its stream runs; the check only keeps a
		// closed one from spinning.
		case msg, ok := <-ch:
			if !ok {
				return nil
			}
			if err := s.boundedSend(ctx, desynced, func() error { return send(msg) }); err != nil {
				return err
			}
		case <-desynced:
			return errDesynced
		case <-leaderCheck.C:
			if s.gate.lost() {
				return errLeadershipLost
			}
		case <-s.stopCh:
			return errShuttingDown
		case <-ctx.Done():
			return ctx.Err()
		}
	}
}

/*
boundedSend performs ONE stream.Send with a bound on how long it may block. Send parks on the HTTP/2
flow-control window, so a subscriber that stops reading while keeping its connection alive would
hold the handler inside Send, where it observes neither desynced, the leader check nor Shutdown.

A Send that makes no progress within peerSendTimeout counts as the subscriber being gone: the
handler returns, which closes the stream and unblocks the goroutine below (it writes to a buffered
channel and exits). Only one Send is ever in flight, so the one-writer rule holds. desynced may be
nil.
*/
func (s *GRPCServer) boundedSend(ctx context.Context, desynced <-chan struct{}, send func() error) error {
	done := make(chan error, 1)
	go func() { done <- send() }()

	timer := time.NewTimer(peerSendTimeout)
	defer timer.Stop()

	select {
	case err := <-done:
		return err
	case <-timer.C:
		return errNotReading
	case <-desynced:
		return errDesynced
	case <-s.stopCh:
		return errShuttingDown
	case <-ctx.Done():
		return ctx.Err()
	}
}

// peerSendTimeout bounds ONE write to any server stream. It is generous next to a healthy client's
// read loop (microseconds) and short next to the interval at which topology changes arrive.
const peerSendTimeout = 10 * time.Second

// WatchTasks server-streams on-demand diagnostic tasks to an agent. It mirrors
// the WatchPeers lifecycle: register a subscription, count the connection, and
// clean up on stream close. Task fan-out is owned by the TaskManager.
func (s *GRPCServer) WatchTasks(req *pb.WatchTasksRequest, stream pb.AgentRegistry_WatchTasksServer) error {
	if s.gate.lost() {
		return errNotLeader
	}
	if err := checkAgentID(req.GetAgentId()); err != nil {
		return err
	}

	tasks, cleanup := s.taskMgr.Subscribe(req.GetAgentId())
	s.metrics.ControllerGRPCConnections.WithLabelValues().Inc()

	defer func() {
		cleanup()
		s.metrics.ControllerGRPCConnections.WithLabelValues().Dec()
	}()

	return pumpStream(stream.Context(), s, tasks, nil, stream.Send)
}

// WatchExternalChecks server-streams an agent's CONTINUOUS external-check assignment; a change
// landing in between is delivered twice.
func (s *GRPCServer) WatchExternalChecks(
	req *pb.WatchExternalChecksRequest,
	stream pb.AgentRegistry_WatchExternalChecksServer,
) error {
	if s.gate.lost() {
		return errNotLeader
	}
	if err := checkAgentID(req.GetAgentId()); err != nil {
		return err
	}

	agentID := req.GetAgentId()

	updates, cleanup := s.externalMgr.Subscribe(agentID)
	s.metrics.ControllerExternalSubscribers.WithLabelValues().Inc()
	s.metrics.ControllerGRPCConnections.WithLabelValues().Inc()

	defer func() {
		cleanup()
		s.metrics.ControllerExternalSubscribers.WithLabelValues().Dec()
		s.metrics.ControllerGRPCConnections.WithLabelValues().Dec()
	}()

	initial := s.externalMgr.Assignment(agentID)
	if err := s.boundedSend(stream.Context(), nil, func() error { return stream.Send(initial) }); err != nil {
		return err
	}

	return pumpStream(stream.Context(), s, updates, nil, stream.Send)
}

// ReportTaskResult delivers a task outcome from an agent back to the waiting
// Dispatch caller. Unknown task IDs are dropped by the TaskManager and are not
// an error.
func (s *GRPCServer) ReportTaskResult(_ context.Context, res *pb.TaskResult) (*emptypb.Empty, error) {
	if err := checkAgentID(res.GetAgentId()); err != nil {
		return nil, err
	}
	s.taskMgr.Report(res)
	return &emptypb.Empty{}, nil
}

// WatchEvents server-streams controller domain events to the Console; leader-only when leader
// election is enabled.
func (s *GRPCServer) WatchEvents(_ *pb.WatchEventsRequest, stream pb.EventStream_WatchEventsServer) error {
	if s.gate.lost() {
		return errNotLeader
	}

	id := uuid.NewString()
	ch := make(chan *pb.Event, 64)
	s.eventsMu.Lock()
	s.eventSubs[id] = ch
	s.metrics.ControllerEventSubscribers.WithLabelValues().Inc()
	s.metrics.ControllerGRPCConnections.WithLabelValues().Inc()
	s.eventsMu.Unlock()

	defer func() {
		s.eventsMu.Lock()
		delete(s.eventSubs, id)
		s.metrics.ControllerEventSubscribers.WithLabelValues().Dec()
		s.metrics.ControllerGRPCConnections.WithLabelValues().Dec()
		s.eventsMu.Unlock()
		close(ch)
	}()

	return pumpStream(stream.Context(), s, ch, nil, stream.Send)
}

// PublishEvent assigns a sequence number and timestamp; callers construct ev with only the oneof
// Payload field set.
func (s *GRPCServer) PublishEvent(ev *pb.Event) {
	if !s.eventsEnabled {
		return
	}

	ev.Seq = s.eventSeq.Add(1)
	ev.Timestamp = timestamppb.Now()

	s.eventsMu.RLock()
	defer s.eventsMu.RUnlock()
	for id, ch := range s.eventSubs {
		select {
		case ch <- ev:
		default:
			slog.Warn("dropping event, subscriber channel full", "subscriber", id)
		}
	}
	s.metrics.ControllerEventsPublished.WithLabelValues(eventType(ev)).Inc()
}

// EventSubscriberCount reports the number of active WatchEvents streams.
// Intended for tests and diagnostics.
func (s *GRPCServer) EventSubscriberCount() int {
	s.eventsMu.RLock()
	defer s.eventsMu.RUnlock()
	return len(s.eventSubs)
}

// eventType returns a bounded-cardinality label for ControllerEventsPublished.
func eventType(ev *pb.Event) string {
	switch ev.GetPayload().(type) {
	case *pb.Event_TopologyChanged:
		return "topology_changed"
	case *pb.Event_CheckObserved:
		return "check_observed"
	case *pb.Event_MtrTriggered:
		return "mtr_triggered"
	case *pb.Event_MtrCompleted:
		return "mtr_completed"
	case *pb.Event_DiagnosticProgress:
		return "diagnostic_progress"
	case *pb.Event_TraceCompleted:
		return "trace_completed"
	default:
		return "unknown"
	}
}

/*
 * peerWatcher is ONE WatchPeers stream's mailbox, plus the signal that it fell behind.
 *
 * The buffer is not a queue to be trimmed: every PeerUpdate is a FULL_SYNC that the agent applies by
 * wholesale replacement, so a dropped one is not a missed increment, it is a permanently wrong probe
 * mesh. When the mailbox is full the stream is marked desynced and torn down, and the agent's
 * reconnect gets it a fresh full sync.
 */
type peerWatcher struct {
	ch       chan *pb.PeerUpdate
	desynced chan struct{}
	once     sync.Once
}

// peerWatcherBuffer is how many topology changes one stream may fall behind before the stream is
// declared desynced. A DaemonSet rollout on a large fleet is the burst this has to absorb.
const peerWatcherBuffer = 16

func (w *peerWatcher) markDesynced() {
	w.once.Do(func() { close(w.desynced) })
}

/*
SchedulePeerBroadcast coalesces peer fan-out: it records the newest snapshot and arms ONE
trailing-edge flush per window instead of broadcasting on every registry change.

A rollout lands N changes in a burst, and a broadcast per change would send O(N²) messages,
overflow peerWatcherBuffer and desync every stream. Collapsing is safe because every update is a
FULL_SYNC applied by wholesale replacement: the newest list supersedes anything a suppressed
broadcast would have said. The armed timer is deliberately NOT reset by later arrivals — a resetting debounce never
fires under sustained churn — so staleness is bounded by one window.

Callers arrive in mutation order (the registry publishes under notifyMu), so "newest snapshot
wins" here preserves the ordering that lock exists to provide.
*/
func (s *GRPCServer) SchedulePeerBroadcast(agents []model.AgentInfo) {
	s.scheduleBroadcast(peerBroadcast{peers: agents, echoes: agents})
}

// schedulePeerView is SchedulePeerBroadcast for a view the controller built.
func (s *GRPCServer) schedulePeerView(v *peerView) {
	s.scheduleBroadcast(peerBroadcast{peers: v.peers, echoes: v.echoes})
}

// peerBroadcast is what one coalesced FULL_SYNC fans out: the peers to cut the lists from and the
// echo endpoints every list carries.
type peerBroadcast struct {
	peers, echoes []model.AgentInfo
}

func (s *GRPCServer) scheduleBroadcast(b peerBroadcast) {
	s.broadcastMu.Lock()
	s.pendingPeers = b
	if s.broadcastArmed {
		s.broadcastMu.Unlock()
		return
	}
	s.broadcastArmed = true
	s.broadcastMu.Unlock()

	time.AfterFunc(s.peerBroadcastWindow, s.flushPeerBroadcast)
}

func (s *GRPCServer) flushPeerBroadcast() {
	s.broadcastMu.Lock()
	pending := s.pendingPeers
	s.pendingPeers = peerBroadcast{}
	s.broadcastArmed = false
	s.broadcastMu.Unlock()

	select {
	case <-s.stopCh:
		// Shutdown outran the window; every stream is ending, nobody needs this snapshot.
		return
	default:
	}
	// A replica demoted inside the window has nothing to announce about a fleet it no longer owns
	// (ResetQuiet's reasoning); the new leader's own FULL_SYNC replaces the plan.
	if s.gate.lost() {
		return
	}
	s.broadcastPeers(pending.peers, pending.echoes)
}

// BroadcastPeerUpdate fans agents out as both the peers and the echo endpoints.
func (s *GRPCServer) BroadcastPeerUpdate(agents []model.AgentInfo) {
	s.broadcastPeers(agents, agents)
}

func (s *GRPCServer) broadcastPeers(agents, echoAgents []model.AgentInfo) {
	s.mu.RLock()
	defer s.mu.RUnlock()

	if len(s.watchers) == 0 {
		return
	}

	// Each agent's proto is built ONCE per broadcast and shared by every watcher's filtered list;
	// stream.Send only marshals, so sharing across streams is safe. Building inside the watcher
	// loop made one broadcast cost O(watchers × agents) conversions.
	protos := make([]*pb.AgentMeta, len(agents))
	for i := range agents {
		protos[i] = peerToProto(agents[i])
	}
	echoes := fleetEchoes(echoAgents)
	now := timestamppb.Now()

	// Read once per broadcast, not per watcher: a plan swap mid-loop must not hand half the fleet
	// the old mesh and half the new one within a single FULL_SYNC generation.
	plan := s.CurrentPlan()

	for watcherID, set := range s.watchers {
		var allowed []string
		if plan != nil {
			allowed = plan[watcherID]
		}
		filtered := make([]*pb.AgentMeta, 0, len(protos))
		for i := range agents {
			if agents[i].ID == watcherID {
				continue
			}
			if plan != nil && !planContains(allowed, agents[i].ID) {
				continue
			}
			filtered = append(filtered, protos[i])
		}
		// One update per id, shared by every stream open for that id.
		update := &pb.PeerUpdate{
			Type:        pb.PeerUpdate_FULL_SYNC,
			Peers:       filtered,
			Timestamp:   now,
			FleetEchoes: echoes,
		}

		for w := range set {
			select {
			case w.ch <- update:
				s.metrics.ControllerPeerUpdates.WithLabelValues().Inc()
			default:
				// Not a drop: a desync. See peerWatcher.
				// Marked, not ended: the stream's own handler is what observes this and returns.
				slog.Warn("peer update could not be queued; marking the stream desynced so the agent resubscribes",
					"agent", watcherID, "buffer", peerWatcherBuffer)
				w.markDesynced()
			}
		}
	}
}

func agentInfoToProto(a model.AgentInfo) *pb.AgentMeta { //nolint:gocritic // hugeParam: value copy is intentional for proto conversion
	return &pb.AgentMeta{
		Id:           a.ID,
		NodeName:     a.NodeName,
		PodName:      a.PodName,
		PodIp:        a.PodIP,
		Zone:         a.Zone,
		Labels:       a.Labels,
		Capabilities: a.Capabilities,
		HttpPort:     portToProto(a.HTTPPort),
		UdpPort:      portToProto(a.UDPPort),
		MetricsPort:  portToProto(a.MetricsPort),
		HostIp:       a.HostIP,
	}
}

// peerToProto is the NARROW projection for peer LISTS: exactly what the agent's protoToTargets
// reads — id, node_name, pod_ip, zone, http_port (TCP probe target), udp_port (echo target) and lost.
// metrics_port is for scrape discovery, not for peers: no agent dials it, and at FULL_SYNC it would
// be one more varint per peer for nothing. PodName, Labels and Capabilities are controller-side
// concerns; in proto3 omitting them removes them from the wire entirely (an old agent decodes them
// as empty, which is what it ignored anyway), and the labels map is the dominant term of a
// FULL_SYNC's size at 100+ nodes. Anything that is NOT a peer list — RegisterResponse.Agent,
// TaskRequest.Target — keeps agentInfoToProto.
func peerToProto(a model.AgentInfo) *pb.AgentMeta { //nolint:gocritic // hugeParam: value copy is intentional for proto conversion
	return &pb.AgentMeta{
		Id:       a.ID,
		NodeName: a.NodeName,
		PodIp:    a.PodIP,
		Zone:     a.Zone,
		HttpPort: portToProto(a.HTTPPort),
		UdpPort:  portToProto(a.UDPPort),
		Lost:     a.Lost,
		// The uplink checker's near/far buckets and the trace destination; see AgentMeta.
		HostIp:        a.HostIP,
		UplinkGateway: a.UplinkGateway,
	}
}

// fleetEchoes is every agent's echo endpoint. A sparse plan hides most of the fleet from an agent's
// peer list, and an echo that knows only its peers answers a stranger's echo: one forged datagram
// then bounces between the two until the echo limiter drops it.
func fleetEchoes(agents []model.AgentInfo) []*pb.EchoEndpoint {
	out := make([]*pb.EchoEndpoint, len(agents))
	for i := range agents {
		out[i] = &pb.EchoEndpoint{Address: agents[i].PodIP, Port: portToProto(agents[i].UDPPort)}
	}
	return out
}

// portToProto narrows a stored port for the wire. Registration already refused anything above
// maxPort, so an out-of-range value here can only come from controller-side code; it is sent as 0
// ("unknown") rather than wrapped into a port that does not exist.
func portToProto(p int) uint32 {
	if p < 0 || p > maxPort {
		return 0
	}
	return uint32(p) //nolint:gosec // G115: range-checked above
}

// keyedMutex is one mutex per key, held only while in use.
type keyedMutex struct {
	mu    sync.Mutex
	locks map[string]*keyedLock
}

type keyedLock struct {
	mu   sync.Mutex
	refs int
}

// lock takes key's mutex and returns its unlock.
func (k *keyedMutex) lock(key string) func() {
	k.mu.Lock()
	if k.locks == nil {
		k.locks = make(map[string]*keyedLock)
	}
	l := k.locks[key]
	if l == nil {
		l = &keyedLock{}
		k.locks[key] = l
	}
	l.refs++
	k.mu.Unlock()

	l.mu.Lock()
	return func() {
		l.mu.Unlock()
		k.mu.Lock()
		l.refs--
		if l.refs == 0 {
			delete(k.locks, key)
		}
		k.mu.Unlock()
	}
}

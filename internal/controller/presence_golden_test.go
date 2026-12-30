package controller

import (
	"encoding/json"
	"flag"
	"fmt"
	"os"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/config"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
	corev1 "k8s.io/api/core/v1"
)

/*
The presence golden, hack/alert-sim/testdata/presence-golden.json, which the simulator checks too.

Its "cases" are the presence lines of cards/presence.md section 2, one case each
(TestPresenceGolden/<id>): a tick timeline of one node "n" replayed through Presence,
publishNodeState and the plan. They are written with -update-golden, and the test fails when the file
and the cases disagree; test_sim.py replays the same ticks through the simulator's presence.

Its "sim" part is the simulator's: per event sequence, what its leader decided for one node at every
change (hack/alert-sim/presence_golden.py writes it). The test replays those ticks here
(TestPresenceGolden/sim/<id>), so the simulator cannot do what the controller does not.

Times are seconds from the scenario's start. A pod is the sim's pod dict (hack/alert-sim/sim.py); a
tick's want is the exported node_agent state ("-" when withheld), the reason presence decided it on,
the pod state and whether the node is in the plan.
*/

var updateGolden = flag.Bool("update-golden", false, "rewrite the cases of the presence golden (its sim part stays)")

const goldenFile = "../../hack/alert-sim/testdata/presence-golden.json"

var goldenT0 = time.Date(2026, 11, 15, 12, 0, 0, 0, time.UTC)

type gPod struct {
	UID           string   `json:"uid"`
	Name          string   `json:"name"`
	Created       float64  `json:"created"`
	Deletion      *float64 `json:"deletion"`
	StartedAt     *float64 `json:"started_at"`
	LastStartedAt *float64 `json:"last_started_at"`
	RestartCount  int32    `json:"restart_count"`
	Phase         string   `json:"phase"`
	WaitingReason string   `json:"waiting_reason"`
	Ready         bool     `json:"ready"`
	IP            string   `json:"ip,omitempty"`
	// StartSeen and PrevStartSeen are the controller's stamps of the latest and the previous run's
	// start (PodWatcher.stampStarts); nil leaves presence on the node's clock.
	StartSeen     *float64 `json:"start_seen,omitempty"`
	PrevStartSeen *float64 `json:"prev_start_seen,omitempty"`
}

// seen is p with the controller's stamps of its starts.
func (p gPod) seen(start float64, prev *float64) gPod {
	p.StartSeen, p.PrevStartSeen = fp(start), prev
	return p
}

type gNode struct {
	Ready       bool `json:"ready"`
	Silent      bool `json:"silent"`
	Schedulable bool `json:"schedulable"`
	// CordonReady and CordonFirstSight are what the node object said when the watcher first saw the
	// cordon (PresenceNode.Cordon).
	CordonReady      bool `json:"cordon_ready,omitempty"`
	CordonFirstSight bool `json:"cordon_first_sight,omitempty"`
}

// cordon is n cordoned, the cordon first seen on an object that was Ready or not.
func (n gNode) cordon(readyAtCordon bool) gNode {
	n.Schedulable, n.CordonReady = false, readyAtCordon
	return n
}

// firstSeenCordoned is n as a watcher lists it already cordoned.
func (n gNode) firstSeenCordoned() gNode {
	n.Schedulable, n.CordonReady, n.CordonFirstSight = false, n.Ready, true
	return n
}

type gWant struct {
	Agent   string `json:"agent"`
	Reason  string `json:"reason"`
	Pod     string `json:"pod"`
	Planned bool   `json:"planned"`
	// DepartedSince is node_agent_departed_since_seconds, nil without the series.
	DepartedSince *float64 `json:"departed_since,omitempty"`
	// Maintenance is node_maintenance; Cordon the order stored after the tick ("" for none).
	Maintenance bool   `json:"maintenance"`
	Cordon      string `json:"cordon,omitempty"`
}

func (w gWant) maint(on bool, order string) gWant { w.Maintenance, w.Cordon = on, order; return w }

func (w gWant) since(at float64) gWant { w.DepartedSince = fp(at); return w }

func sameWant(a, b gWant) bool {
	return a.Agent == b.Agent && a.Reason == b.Reason && a.Pod == b.Pod && a.Planned == b.Planned &&
		reflect.DeepEqual(a.DepartedSince, b.DepartedSince) && a.Maintenance == b.Maintenance && a.Cordon == b.Cordon
}

type gTick struct {
	T float64 `json:"t"`
	// Failover: a new leader takes over at this tick, synced then; the state (facts, cordons) stays.
	Failover bool   `json:"failover,omitempty"`
	Node     gNode  `json:"node"`
	Pods     []gPod `json:"pods"`
	// Registered is the pod UID the node's registration names, "" for none.
	Registered string `json:"registered,omitempty"`
	// Facts are the departure facts by pod UID, when each was taken.
	Facts map[string]float64 `json:"facts,omitempty"`
	Want  gWant              `json:"want"`
}

type gCase struct {
	ID       string  `json:"id"`
	Row      string  `json:"row"`
	Doc      string  `json:"doc"`
	SyncedAt float64 `json:"synced_at"`
	// BoundS is controller.presence.departureBound in seconds; 0 is the default.
	BoundS float64 `json:"bound_s,omitempty"`
	Ticks  []gTick `json:"ticks"`
}

type goldenDoc struct {
	Doc           string  `json:"doc"`
	GraceS        float64 `json:"grace_s"`
	AgentTT       float64 `json:"agent_ttl_s"`
	DefaultBoundS float64 `json:"default_bound_s"`
	Cases         []gCase `json:"cases"`
	// Sim is presence_golden.py's part, kept as it is when the cases are rewritten.
	Sim json.RawMessage `json:"sim,omitempty"`
}

type goldenSim struct {
	GraceS float64 `json:"grace_s"`
	BoundS float64 `json:"bound_s"`
	Cases  []gCase `json:"cases"`
}

func fp(v float64) *float64 { return new(v) }

func secs(v float64) time.Duration { return time.Duration(v * float64(time.Second)) }

// gRun is a running, ready agent pod, created and started as given, at its own address.
func gRun(uid string, created, started float64) gPod {
	return gPod{UID: uid, Name: "agent-" + uid, Created: created, StartedAt: fp(started), Phase: "Running",
		Ready: true, IP: "10.0.0." + fmt.Sprint(len(uid)+10)}
}

// gPending is a pod whose container has not started.
func gPending(uid string, created float64) gPod {
	return gPod{UID: uid, Name: "agent-" + uid, Created: created, Phase: "Pending", WaitingReason: "ContainerCreating"}
}

// restart is p after the kubelet restarted its container in place at start.
func (p gPod) restart(start float64) gPod {
	if p.StartedAt != nil {
		p.LastStartedAt = p.StartedAt
	}
	p.StartedAt = fp(start)
	p.RestartCount++
	p.WaitingReason = ""
	p.Ready = false
	return p
}

// crashed is p waiting in CrashLoopBackOff after its run ended.
func (p gPod) crashed() gPod {
	p.LastStartedAt, p.StartedAt = p.StartedAt, nil
	p.WaitingReason, p.Ready = crashLoopBackOff, false
	return p
}

func (p gPod) notReady() gPod { p.Ready = false; return p }

func (p gPod) deleting(at float64) gPod { p.Deletion = fp(at); return p }

func (p gPod) started(at float64) gPod {
	p.StartedAt, p.Phase, p.WaitingReason, p.Ready = fp(at), "Running", "", false
	return p
}

var (
	nReady    = gNode{Ready: true, Schedulable: true}
	nNotReady = gNode{Schedulable: true}
	nSilent   = gNode{Silent: true, Schedulable: true}
)

func pods(p ...gPod) []gPod { return p }

func want(agent, reason, pod string, planned bool) gWant {
	return gWant{Agent: agent, Reason: reason, Pod: pod, Planned: planned}
}

func (p *gPod) agentPod() AgentPod {
	ts := func(v *float64) time.Time {
		if v == nil {
			return time.Time{}
		}
		return goldenT0.Add(secs(*v))
	}
	ap := AgentPod{
		UID: p.UID, Name: p.Name, NodeName: "n", Phase: corev1.PodPhase(p.Phase), Ready: p.Ready,
		WaitingReason: p.WaitingReason, RestartCount: p.RestartCount, StartedAt: ts(p.StartedAt),
		LastStartedAt: ts(p.LastStartedAt), CreationTimestamp: ts(&p.Created), DeletionTimestamp: ts(p.Deletion),
		StartSeen: ts(p.StartSeen), PrevStartSeen: ts(p.PrevStartSeen),
		Ports: map[string]int{agentHTTPPortName: 8080, agentEchoPortName: 9090, agentMetricsPortName: 9091},
	}
	if p.IP != "" {
		ap.PodIPs = []string{p.IP}
	}
	return ap
}

// goldenReplay runs gc's ticks through one leader and returns what it exported at each.
func goldenReplay(t *testing.T, gc *gCase) []gWant {
	t.Helper()
	cfg := &config.Config{MetricsPrefix: "test"}
	cfg.Controller.AgentTTL = time.Minute
	c := New(cfg)
	c.SetLeader(true)
	synced := goldenT0.Add(secs(gc.SyncedAt))
	// cordons is the stored state's cordon orders, which a failover keeps.
	var cordons map[string]CordonFact
	got := make([]gWant, 0, len(gc.Ticks))
	for i := range gc.Ticks {
		tk := &gc.Ticks[i]
		if tk.Failover {
			c = New(cfg)
			c.SetLeader(true)
			synced = goldenT0.Add(secs(tk.T))
		}
		in := &PresenceInput{
			Nodes: []PresenceNode{{Name: "n", Zone: "z", Ready: tk.Node.Ready, Silent: tk.Node.Silent,
				Schedulable: tk.Node.Schedulable,
				Cordon:      CordonSight{Ready: tk.Node.CordonReady, FirstSight: tk.Node.CordonFirstSight}}},
			Cordons:        cordons,
			Pods:           map[string][]AgentPod{},
			Departed:       map[string]DepartedFact{},
			AgentTTL:       time.Minute,
			LeaderSyncedAt: synced,
			Now:            goldenT0.Add(secs(tk.T)),
			DepartureBound: secs(gc.BoundS),
		}
		for j := range tk.Pods {
			in.Pods["n"] = append(in.Pods["n"], tk.Pods[j].agentPod())
		}
		for uid, at := range tk.Facts {
			in.Departed[uid] = DepartedFact{Node: "n", At: goldenT0.Add(secs(at))}
		}
		if uid := tk.Registered; uid != "" {
			in.Agents = []model.AgentInfo{{ID: "n-agent-" + uid, NodeName: "n", PodName: "agent-" + uid,
				PodIP: "10.0.9.9", PodUID: uid, Zone: "z", JoinedAt: goldenT0}}
		}
		pres := Presence(in)
		if c.keepCordons(in, pres) {
			pres = Presence(in)
		}
		cordons = in.Cordons
		c.publishNodeState(in.Nodes, pres, nil)
		peers, _ := c.presencePeers(in, pres, nil)

		w := gWant{Agent: "-", Reason: string(pres["n"].Reason), Pod: string(pres["n"].PodState)}
		for k, v := range seriesOfNode(exportedSeries(t, c, "test_node_agent"), "n") {
			if v == 1 {
				for l := range strings.SplitSeq(k, ",") {
					if s, ok := strings.CutPrefix(l, "state="); ok {
						w.Agent = s
					}
				}
			}
		}
		w.Planned = slices.ContainsFunc(peers, func(a model.AgentInfo) bool { return a.NodeName == "n" })
		for _, v := range exportedSeries(t, c, "test_node_agent_departed_since_seconds") {
			w.DepartedSince = fp(v - float64(goldenT0.Unix()))
		}
		w.Maintenance = exportedSeries(t, c, "test_node_maintenance")["node=n"] == 1
		w.Cordon = cordons["n"].Order
		got = append(got, w)
	}
	return got
}

func TestPresenceGolden(t *testing.T) {
	cases := goldenCases()
	for i := range cases {
		gc := &cases[i]
		t.Run(gc.ID, func(t *testing.T) { checkGolden(t, gc) })
	}

	disk, err := os.ReadFile(goldenFile)
	if err != nil && (!*updateGolden || !os.IsNotExist(err)) {
		t.Fatalf("%v (run with -update-golden)", err)
	}
	var onDisk goldenDoc
	if len(disk) > 0 {
		if err := json.Unmarshal(disk, &onDisk); err != nil {
			t.Fatalf("%s: %v", goldenFile, err)
		}
	}
	doc := goldenDoc{
		Doc: "cases: cards/presence.md section 2, written by TestPresenceGolden (go test ./internal/controller " +
			"-run TestPresenceGolden -update-golden); sim: written by hack/alert-sim/presence_golden.py; " +
			"node n, times in seconds from the scenario start",
		GraceS: PresenceGrace.Seconds(), AgentTT: time.Minute.Seconds(),
		DefaultBoundS: config.DefaultDepartureBound.Seconds(), Cases: cases, Sim: onDisk.Sim,
	}
	if *updateGolden {
		b, mErr := json.MarshalIndent(doc, "", " ")
		if mErr != nil {
			t.Fatal(mErr)
		}
		if wErr := os.WriteFile(goldenFile, append(b, '\n'), 0o600); wErr != nil {
			t.Fatal(wErr)
		}
		return
	}
	onDisk.Sim, doc.Sim = nil, nil
	if !reflect.DeepEqual(onDisk, doc) {
		t.Errorf("the cases of %s are not what the cases here say (run with -update-golden)", goldenFile)
	}

	var sim goldenSim
	if err := json.Unmarshal(disk, &struct {
		Sim *goldenSim `json:"sim"`
	}{&sim}); err != nil {
		t.Fatalf("%s sim: %v", goldenFile, err)
	}
	if len(sim.Cases) == 0 || sim.GraceS != PresenceGrace.Seconds() ||
		sim.BoundS != config.DefaultDepartureBound.Seconds() {
		t.Fatalf("%s: the sim part has no cases, or another grace or bound (run presence_golden.py)", goldenFile)
	}
	for i := range sim.Cases {
		gc := &sim.Cases[i]
		t.Run("sim/"+gc.ID, func(t *testing.T) { checkGolden(t, gc) })
	}
}

func checkGolden(t *testing.T, gc *gCase) {
	t.Helper()
	got := goldenReplay(t, gc)
	for j, w := range got {
		if tk := &gc.Ticks[j]; !sameWant(w, tk.Want) {
			t.Errorf("t=%gs: got %+v, want %+v", tk.T, w, tk.Want)
		}
	}
}

// old is the pod of the steady-state cases: created and started two hours before the scenario.
func old(uid string) gPod { return gRun(uid, -7200, -7195) }

func goldenCases() []gCase {
	p1 := old("p1")
	return []gCase{
		{ID: "A1", Row: "F1a", SyncedAt: -600,
			Doc: "T1: a lost agent restarts in place and cannot register; lost throughout, planned throughout",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 120, Node: nReady, Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 727, Node: nReady, Pods: pods(p1.restart(720)), Want: want("lost", "restart", "not_ready", true)},
				{T: 749, Node: nReady, Pods: pods(p1.restart(720)), Want: want("lost", "restart", "not_ready", true)},
				{T: 750, Node: nReady, Pods: pods(p1.restart(720)), Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A2", Row: "F1a", SyncedAt: -600,
			Doc: "T2: liveness loop on a dead pod net, runs of 40s, never registers: every start lost (restart)",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 25, Node: nReady, Pods: pods(p1.restart(20)), Want: want("lost", "restart", "not_ready", true)},
				{T: 55, Node: nReady, Pods: pods(p1.restart(20)), Want: want("lost", "silent", "not_ready", true)},
				{T: 62, Node: nReady, Pods: pods(p1.restart(20).crashed()), Want: want("lost", "silent", "crashloop", true)},
				{T: 75, Node: nReady, Pods: pods(p1.restart(20).restart(70)), Want: want("lost", "restart", "not_ready", true)},
				{T: 101, Node: nReady, Pods: pods(p1.restart(20).restart(70)), Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A3", Row: "F1a", SyncedAt: -600,
			Doc: "crashloop on a healthy node from a new pod, never registers: first run withheld, then lost",
			Ticks: []gTick{
				{T: 10, Node: nReady, Pods: pods(gRun("p1", 0, 5).notReady()), Want: want("-", "grace", "not_ready", false)},
				{T: 36, Node: nReady, Pods: pods(gRun("p1", 0, 5).notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 40, Node: nReady, Pods: pods(gRun("p1", 0, 5).crashed()), Want: want("lost", "silent", "crashloop", true)},
				{T: 50, Node: nReady, Pods: pods(gRun("p1", 0, 5).restart(45)), Want: want("lost", "restart", "not_ready", true)},
				{T: 80, Node: nReady, Pods: pods(gRun("p1", 0, 5).restart(45)), Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A4", Row: "F1a", SyncedAt: -600,
			Doc: "a registered agent crashes and restarts in place inside the TTL, then registers again",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 32, Node: nReady, Pods: pods(p1.restart(30)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
				{T: 40, Node: nReady, Pods: pods(p1.restart(30)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
			}},
		{ID: "A5", Row: "F1a", SyncedAt: -600,
			Doc: "graceful reboot of 3m, uncordoned, returns and registers: departed until it registers",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 6, Node: nReady, Pods: pods(p1), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "ready", false).since(5)},
				{T: 60, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "not_ready", false).since(5)},
				{T: 192, Node: nReady, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 5}, Want: want("departed", "restart", "not_ready", false).since(5)},
				{T: 200, Node: nReady, Pods: pods(p1.restart(185)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
			}},
		{ID: "A6", Row: "F1a", SyncedAt: -600,
			Doc: "T5: graceful reboot into a dead pod net: departed, departed (restart) until start+30s, lost",
			Ticks: []gTick{
				{T: 6, Node: nReady, Pods: pods(p1), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "ready", false).since(5)},
				{T: 192, Node: nReady, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 5}, Want: want("departed", "restart", "not_ready", false).since(5)},
				{T: 214, Node: nReady, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 5}, Want: want("departed", "restart", "not_ready", false).since(5)},
				{T: 215, Node: nReady, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 5}, Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A7", Row: "F1a", SyncedAt: -600,
			Doc: "panic reboot (no Deregister) 0-3m into a dead pod net: never departed",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 60, Node: nSilent, Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 187, Node: nReady, Pods: pods(p1.restart(185)), Want: want("lost", "restart", "not_ready", true)},
				{T: 215, Node: nReady, Pods: pods(p1.restart(185)), Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A8", Row: "F1a", SyncedAt: -600,
			Doc: "T3: pod replaced during an ingress cut, the new pod up 20s later",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 11, Node: nReady, Pods: pods(p1.deleting(40)), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "ready", false).since(10)},
				{T: 45, Node: nReady, Pods: pods(gPending("p2", 45)), Facts: map[string]float64{"p1": 10}, Want: want("-", "grace", "pending", false)},
				{T: 66, Node: nReady, Pods: pods(gPending("p2", 45).started(65)), Facts: map[string]float64{"p1": 10}, Want: want("-", "grace", "not_ready", false)},
				{T: 70, Node: nReady, Pods: pods(gPending("p2", 45).started(65)), Registered: "p2", Want: want("registered", "registered", "not_ready", true)},
			}},
		{ID: "A9", Row: "F1a", SyncedAt: -600,
			Doc: "pod replaced under an egress cut on a Ready node: lost before and after",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 11, Node: nReady, Pods: pods(p1.notReady().deleting(40)), Want: want("departed", "terminating", "not_ready", false).since(40)},
				{T: 45, Node: nReady, Pods: pods(gPending("p2", 45)), Want: want("-", "grace", "pending", false)},
				{T: 51, Node: nReady, Pods: pods(gRun("p2", 45, 50).notReady()), Want: want("-", "grace", "not_ready", false)},
				{T: 80, Node: nReady, Pods: pods(gRun("p2", 45, 50).notReady()), Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A10-pull2s", Row: "F1a", SyncedAt: -600,
			Doc: "DaemonSet rollout on a healthy node, image pull 2s",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 11, Node: nReady, Pods: pods(p1.deleting(40)), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "ready", false).since(10)},
				{T: 15, Node: nReady, Pods: pods(gPending("p2", 15)), Facts: map[string]float64{"p1": 10}, Want: want("-", "grace", "pending", false)},
				{T: 18, Node: nReady, Pods: pods(gRun("p2", 15, 17).notReady()), Facts: map[string]float64{"p1": 10}, Want: want("-", "grace", "not_ready", false)},
				{T: 20, Node: nReady, Pods: pods(gRun("p2", 15, 17)), Registered: "p2", Want: want("registered", "registered", "ready", true)},
			}},
		{ID: "A10-pull60s", Row: "F1a", SyncedAt: -600,
			Doc: "DaemonSet rollout on a healthy node, image pull 60s: absent (never_started) between the graces",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 11, Node: nReady, Pods: pods(p1.deleting(40)), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "ready", false).since(10)},
				{T: 15, Node: nReady, Pods: pods(gPending("p2", 15)), Want: want("-", "grace", "pending", false)},
				{T: 46, Node: nReady, Pods: pods(gPending("p2", 15)), Want: want("absent", "never_started", "pending", false)},
				{T: 76, Node: nReady, Pods: pods(gRun("p2", 15, 75).notReady()), Want: want("-", "grace", "not_ready", false)},
				{T: 80, Node: nReady, Pods: pods(gRun("p2", 15, 75)), Registered: "p2", Want: want("registered", "registered", "ready", true)},
			}},
		{ID: "A11-cni60s", Row: "F1a", SyncedAt: -600,
			Doc: "a new node whose CNI comes up after 60s: never departed, never lost",
			Ticks: []gTick{
				{T: 1, Node: nNotReady, Pods: pods(gPending("p1", 0)), Want: want("-", "grace", "pending", false)},
				{T: 31, Node: nNotReady, Pods: pods(gPending("p1", 0)), Want: want("absent", "never_started", "pending", false)},
				{T: 63, Node: nReady, Pods: pods(gPending("p1", 0).started(62)), Want: want("-", "grace", "not_ready", false)},
				{T: 70, Node: nReady, Pods: pods(gPending("p1", 0).started(62)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
			}},
		{ID: "A11-cni4m", Row: "F1a", SyncedAt: -600,
			Doc: "a new node whose CNI comes up after 4m: its own NotReady is the join window, not silence",
			Ticks: []gTick{
				{T: 1, Node: nNotReady, Pods: pods(gPending("p1", 0)), Want: want("-", "grace", "pending", false)},
				{T: 240, Node: nNotReady, Pods: pods(gPending("p1", 0)), Want: want("absent", "never_started", "pending", false)},
				{T: 243, Node: nReady, Pods: pods(gPending("p1", 0).started(242)), Want: want("-", "grace", "not_ready", false)},
				{T: 250, Node: nReady, Pods: pods(gPending("p1", 0).started(242)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
			}},
		{ID: "A12", Row: "F1a", SyncedAt: -600,
			Doc: "T4: hang, the pod force-deleted at 10m, the replacement Pending: lost and planned at the last registration",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 60, Node: nSilent, Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 600, Node: nSilent, Pods: nil, Want: want("lost", "node_silent", "none", true)},
				{T: 601, Node: nSilent, Pods: pods(gPending("p2", 601)), Want: want("lost", "node_silent", "pending", true)},
				{T: 900, Node: nSilent, Pods: pods(gPending("p2", 601)), Want: want("lost", "node_silent", "pending", true)},
			}},
		{ID: "A13", Row: "F1a", SyncedAt: -600,
			Doc: "a rollout deletes the old pod (Deregister), the node hangs before the new container starts",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 11, Node: nReady, Pods: pods(p1.deleting(40)), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "ready", false).since(10)},
				{T: 20, Node: nReady, Pods: pods(gPending("p2", 20)), Want: want("-", "grace", "pending", false)},
				{T: 51, Node: nReady, Pods: pods(gPending("p2", 20)), Want: want("absent", "never_started", "pending", false)},
				{T: 70, Node: nSilent, Pods: pods(gPending("p2", 20)), Want: want("lost", "node_silent", "pending", true)},
			}},
		{ID: "A14", Row: "F1a", SyncedAt: -600,
			Doc: "a hung node that a rollout reaches: its pod terminating on a NotReady node stays lost",
			Ticks: []gTick{
				{T: 60, Node: nSilent, Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 300, Node: nSilent, Pods: pods(p1.notReady().deleting(330)), Want: want("lost", "silent", "not_ready", true)},
				{T: 400, Node: nSilent, Pods: pods(p1.notReady().deleting(330)), Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A33", Row: "F1a", SyncedAt: -600,
			Doc: "control: a 60s stall, then a 12m graceful reboot (fb-stall-then-reboot)",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 70, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 101, Node: nReady, Pods: pods(p1), Facts: map[string]float64{"p1": 100}, Want: want("departed", "deregistered", "ready", false).since(100)},
				{T: 830, Node: nReady, Pods: pods(p1.restart(820)), Facts: map[string]float64{"p1": 100}, Want: want("departed", "restart", "not_ready", false).since(100)},
				{T: 840, Node: nReady, Pods: pods(p1.restart(820)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
			}},
		{ID: "A15", Row: "bound", SyncedAt: -600,
			Doc: "T6a: liveness kill with Deregister, the node hangs before the restart: departed until fact+bound, then lost",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 11, Node: nReady, Pods: pods(p1.crashed()), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "crashloop", false).since(10)},
				{T: 60, Node: nSilent, Pods: pods(p1.crashed()), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "crashloop", false).since(10)},
				{T: 1809, Node: nSilent, Pods: pods(p1.crashed()), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "crashloop", false).since(10)},
				{T: 1810, Node: nSilent, Pods: pods(p1.crashed()), Facts: map[string]float64{"p1": 10}, Want: want("lost", "departure_expired", "crashloop", true)},
			}},
		{ID: "A16", Row: "bound", SyncedAt: -600,
			Doc: "T6b: graceful reboot, uncordoned, never returns: lost at fact+bound",
			Ticks: []gTick{
				{T: 6, Node: nReady, Pods: pods(p1), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "ready", false).since(5)},
				{T: 60, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "not_ready", false).since(5)},
				{T: 1804, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "not_ready", false).since(5)},
				{T: 1805, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("lost", "departure_expired", "not_ready", true)},
			}},
		{ID: "A16-failover", Row: "bound", SyncedAt: 900,
			Doc: "A16 under a leader that synced at 15m: the bound counts from the fact, not from the sync",
			Ticks: []gTick{
				{T: 905, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "not_ready", false).since(5)},
				{T: 1805, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("lost", "departure_expired", "not_ready", true)},
			}},
		{ID: "A16-bound-min", Row: "bound", SyncedAt: -600, BoundS: 1230,
			Doc: "A16 with the bound at its minimum, 20m30s",
			Ticks: []gTick{
				{T: 1234, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "not_ready", false).since(5)},
				{T: 1235, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("lost", "departure_expired", "not_ready", true)},
			}},
		{ID: "O12-A15-twice", Row: "bound", SyncedAt: -600,
			Doc: "A15, the agent returns and registers, a second Deregister at 10m starts a new bound",
			Ticks: []gTick{
				{T: 11, Node: nReady, Pods: pods(p1.crashed()), Facts: map[string]float64{"p1": 10}, Want: want("departed", "deregistered", "crashloop", false).since(10)},
				{T: 190, Node: nReady, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 10}, Want: want("departed", "restart", "not_ready", false).since(10)},
				{T: 200, Node: nReady, Pods: pods(p1.restart(185)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
				{T: 601, Node: nSilent, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 600}, Want: want("departed", "deregistered", "not_ready", false).since(600)},
				{T: 1810, Node: nSilent, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 600}, Want: want("departed", "deregistered", "not_ready", false).since(600)},
				{T: 2400, Node: nSilent, Pods: pods(p1.restart(185)), Facts: map[string]float64{"p1": 600}, Want: want("lost", "departure_expired", "not_ready", true)},
			}},
		{ID: "A6-expired", Row: "bound", SyncedAt: -600,
			Doc: "a node back from a graceful reboot after the bound ran out: its restart reads lost, not departed",
			Ticks: []gTick{
				{T: 1900, Node: nSilent, Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("lost", "departure_expired", "not_ready", true)},
				{T: 2005, Node: nReady, Pods: pods(p1.restart(2000)), Facts: map[string]float64{"p1": 5}, Want: want("lost", "restart", "not_ready", true)},
			}},
		{ID: "A25", Row: "clock", SyncedAt: -600,
			Doc: "T10: the node's clock 2h ahead when the container starts, a hang 10m later: lost at the eviction",
			Ticks: []gTick{
				{T: 5, Node: nReady, Pods: pods(gRun("p1", 0, 7200).seen(2, nil).notReady()), Want: want("-", "grace", "not_ready", false)},
				{T: 20, Node: nReady, Pods: pods(gRun("p1", 0, 7200).seen(2, nil)), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 680, Node: nSilent, Pods: pods(gRun("p1", 0, 7200).seen(2, nil).notReady()), Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A26", Row: "clock", SyncedAt: -600,
			Doc: "the node's clock 2m behind: Deregister, a restart 60s later seen live, then silence: lost 30s after the seen start",
			Ticks: []gTick{
				{T: 101, Node: nReady, Pods: pods(gRun("p1", -7200, -7320).seen(-7195, nil)), Facts: map[string]float64{"p1": 100}, Want: want("departed", "deregistered", "ready", false).since(100)},
				{T: 165, Node: nReady, Pods: pods(gRun("p1", -7200, -7320).restart(40).seen(160, fp(-7195))), Facts: map[string]float64{"p1": 100}, Want: want("departed", "restart", "not_ready", false).since(100)},
				{T: 189, Node: nReady, Pods: pods(gRun("p1", -7200, -7320).restart(40).seen(160, fp(-7195))), Facts: map[string]float64{"p1": 100}, Want: want("departed", "restart", "not_ready", false).since(100)},
				{T: 190, Node: nReady, Pods: pods(gRun("p1", -7200, -7320).restart(40).seen(160, fp(-7195))), Facts: map[string]float64{"p1": 100}, Want: want("lost", "silent", "not_ready", true)},
			}},
		{ID: "A17", Row: "C1", SyncedAt: -600,
			Doc: "cordon, drain, shutdown for 4h, return: departed throughout, no bound, maintenance from the departure",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 10, Node: nReady.cordon(true), Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true).maint(false, "before")},
				{T: 21, Node: nReady.cordon(true), Pods: pods(p1), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "ready", false).since(20).maint(true, "before")},
				{T: 80, Node: nSilent.cordon(true), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "not_ready", false).since(20).maint(true, "before")},
				{T: 14400, Node: nSilent.cordon(true), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "not_ready", false).since(20).maint(true, "before")},
				{T: 14460, Node: nReady.cordon(true), Pods: pods(p1.restart(14455)), Facts: map[string]float64{"p1": 20}, Want: want("departed", "restart", "not_ready", false).since(20).maint(true, "before")},
				{T: 14470, Node: nReady.cordon(true), Pods: pods(p1.restart(14455)), Registered: "p1", Want: want("registered", "registered", "not_ready", true).maint(false, "before")},
				{T: 14500, Node: nReady, Pods: pods(p1.restart(14455)), Registered: "p1", Want: want("registered", "registered", "not_ready", true)},
			}},
		{ID: "A17-reboot20m", Row: "C1", SyncedAt: -600,
			Doc: "cordon, then a 20m reboot without a drain: maintenance from NotReady",
			Ticks: []gTick{
				{T: 10, Node: nReady.cordon(true), Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true).maint(false, "before")},
				{T: 21, Node: nReady.cordon(true), Pods: pods(p1), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "ready", false).since(20).maint(true, "before")},
				{T: 1260, Node: nSilent.cordon(true), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "not_ready", false).since(20).maint(true, "before")},
			}},
		{ID: "A18", Row: "C1", SyncedAt: -600,
			Doc: "cordon on a Ready node, then it hangs (no Deregister): lost, maintenance from NotReady",
			Ticks: []gTick{
				{T: 10, Node: nReady.cordon(true), Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true).maint(false, "before")},
				{T: 75, Node: nSilent.cordon(true), Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true).maint(true, "before")},
			}},
		{ID: "A19", Row: "C1", SyncedAt: -600,
			Doc: "T7: hang, cordon at 10m; then the node returns and hangs again still cordoned: the order stays after",
			Ticks: []gTick{
				{T: 0, Node: nReady, Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true)},
				{T: 60, Node: nSilent, Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true)},
				{T: 600, Node: nSilent.cordon(false), Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true).maint(false, "after")},
				{T: 900, Node: nSilent.cordon(false), Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true).maint(false, "after")},
				{T: 1000, Node: nReady.cordon(false), Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true).maint(false, "after")},
				{T: 1100, Node: nSilent.cordon(false), Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true).maint(false, "after")},
			}},
		{ID: "A21", Row: "C1", SyncedAt: -600,
			Doc: "a cordoned live node whose pod net dies: agent lost, node Ready, no maintenance",
			Ticks: []gTick{
				{T: 10, Node: nReady.cordon(true), Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true).maint(false, "before")},
				{T: 120, Node: nReady.cordon(true), Pods: pods(p1.notReady()), Want: want("lost", "silent", "not_ready", true).maint(false, "before")},
			}},
		{ID: "A22", Row: "C1", SyncedAt: -600,
			Doc: "a cordon placed during an uncordoned graceful reboot: not maintenance, the bound runs",
			Ticks: []gTick{
				{T: 6, Node: nReady, Pods: pods(p1), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "ready", false).since(5)},
				{T: 120, Node: nSilent.cordon(false), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("departed", "deregistered", "not_ready", false).since(5).maint(false, "after")},
				{T: 1805, Node: nSilent.cordon(false), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 5}, Want: want("lost", "departure_expired", "not_ready", true).maint(false, "after")},
			}},
		{ID: "A23", Row: "C1", SyncedAt: -600,
			Doc: "A17 with a leader failover at 5m and a controller rollout at 30m: the order is read back from the state",
			Ticks: []gTick{
				{T: 10, Node: nReady.cordon(true), Pods: pods(p1), Registered: "p1", Want: want("registered", "registered", "ready", true).maint(false, "before")},
				{T: 21, Node: nReady.cordon(true), Pods: pods(p1), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "ready", false).since(20).maint(true, "before")},
				{T: 300, Failover: true, Node: nSilent.cordon(false), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "not_ready", false).since(20).maint(true, "before")},
				{T: 1800, Failover: true, Node: nSilent.firstSeenCordoned(), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "not_ready", false).since(20).maint(true, "before")},
				{T: 7200, Node: nSilent.firstSeenCordoned(), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": 20}, Want: want("departed", "deregistered", "not_ready", false).since(20).maint(true, "before")},
			}},
		{ID: "A24", Row: "C1", SyncedAt: -600,
			Doc: "a node already cordoned and NotReady when the leader first sees it, nothing stored: maintenance, order assumed",
			Ticks: []gTick{
				{T: 0, Node: nSilent.firstSeenCordoned(), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": -100}, Want: want("departed", "deregistered", "not_ready", false).since(-100).maint(true, "assumed")},
				{T: 3600, Node: nSilent.firstSeenCordoned(), Pods: pods(p1.notReady()), Facts: map[string]float64{"p1": -100}, Want: want("departed", "deregistered", "not_ready", false).since(-100).maint(true, "assumed")},
			}},
		{ID: "O9-A1-phase", Row: "F1a", SyncedAt: -600,
			Doc: "A1 sampled at every second of the restart's grace: no departed sample at any scrape phase",
			Ticks: phaseTicks(720, func(ts float64) gTick {
				return gTick{T: ts, Node: nReady, Pods: pods(p1.restart(720)), Want: want("lost", "restart", "not_ready", true)}
			}),
		},
	}
}

// phaseTicks is one tick a second through a grace that starts at start.
func phaseTicks(start float64, tick func(ts float64) gTick) []gTick {
	out := make([]gTick, 0, int(PresenceGrace.Seconds()))
	for s := 0.0; s < PresenceGrace.Seconds(); s++ {
		out = append(out, tick(start+s))
	}
	return out
}

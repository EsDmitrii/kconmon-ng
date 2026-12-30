package controller

import (
	"reflect"
	"slices"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
	corev1 "k8s.io/api/core/v1"
)

var presenceNow = time.Date(2026, 10, 25, 12, 0, 0, 0, time.UTC)

func at(d time.Duration) time.Time { return presenceNow.Add(d) }

// longAgo is when the pods of the steady-state cases were created; their containers started 5s later.
var longAgo = at(-2 * time.Hour)

func pnode(name string, mods ...func(*PresenceNode)) PresenceNode {
	n := PresenceNode{Name: name, Zone: "zone-a", Ready: true, Schedulable: true}
	for _, m := range mods {
		m(&n)
	}
	return n
}

func cordoned(n *PresenceNode) { n.Schedulable = false }

func notReady(n *PresenceNode) { n.Ready = false }

func labelled(kv ...string) func(*PresenceNode) {
	return func(n *PresenceNode) {
		n.Labels = map[string]string{}
		for i := 0; i+1 < len(kv); i += 2 {
			n.Labels[kv[i]] = kv[i+1]
		}
	}
}

func tainted(key string, effect corev1.TaintEffect) func(*PresenceNode) {
	return func(n *PresenceNode) {
		n.Taints = append(n.Taints, corev1.Taint{Key: key, Value: "x", Effect: effect})
	}
}

// runningPod is a ready agent pod whose container has run since started.
func runningPod(uid, node string, created, started time.Time) AgentPod {
	return AgentPod{
		UID: uid, Name: "agent-" + uid, NodeName: node, PodIPs: []string{"10.0.0.1"},
		Ports: map[string]int{"http": 8080, "grpc": 9090, "metrics": 9091},
		Phase: corev1.PodRunning, Ready: true, StartedAt: started, CreationTimestamp: created,
	}
}

func steadyPod(uid, node string) AgentPod {
	return runningPod(uid, node, longAgo, longAgo.Add(5*time.Second))
}

// pendingPod is an agent pod on node a whose container never started.
func pendingPod(uid string, created time.Time) AgentPod {
	return AgentPod{
		UID: uid, Name: "agent-" + uid, NodeName: "a", Phase: corev1.PodPending,
		WaitingReason: "ContainerCreating", CreationTimestamp: created,
	}
}

// crashLoopPod, on node a, waits in CrashLoopBackOff after restarts runs, the last of which started at lastStart.
func crashLoopPod(uid string, lastStart time.Time, restarts int32) AgentPod {
	return AgentPod{
		UID: uid, Name: "agent-" + uid, NodeName: "a", PodIPs: []string{"10.0.0.1"}, Phase: corev1.PodRunning,
		WaitingReason: "CrashLoopBackOff", RestartCount: restarts, LastStartedAt: lastStart, CreationTimestamp: longAgo,
	}
}

// deleting marks p terminating; the apiserver sets deletionTimestamp to the deletion request plus the
// pod's grace period, so a fresh deletion has one in the future.
func deleting(p AgentPod, deletionTimestamp time.Time) AgentPod {
	p.DeletionTimestamp = deletionTimestamp
	return p
}

func notReadyPod(p AgentPod) AgentPod { p.Ready = false; return p }

// restartedIn is p after the kubelet restarted its container in place: the run before started at prev.
func restartedIn(p AgentPod, prev time.Time) AgentPod {
	p.RestartCount++
	p.LastStartedAt = prev
	return p
}

func withIP(p AgentPod, ip string) AgentPod { p.PodIPs = []string{ip}; return p }

func agentOn(node, uid string) model.AgentInfo {
	return model.AgentInfo{ID: node + "-agent-" + uid, NodeName: node, PodName: "agent-" + uid, PodIP: "10.0.0.1", PodUID: uid}
}

func bareHostOn(node string) model.AgentInfo {
	return model.AgentInfo{ID: node + "-" + node, NodeName: node, PodIP: "192.0.2.10",
		Labels: map[string]string{model.LabelExternal: "true"}}
}

func departedAt(node string, t time.Time) DepartedFact { return DepartedFact{Node: node, At: t} }

func byNode(pods ...AgentPod) map[string][]AgentPod {
	out := map[string][]AgentPod{}
	for _, p := range pods {
		out[p.NodeName] = append(out[p.NodeName], p)
	}
	return out
}

type wantPresence struct {
	state PresenceState
	pod   AgentPodState
	why   PresenceReason
}

func mustScheduling(t *testing.T, raw string) *AgentScheduling {
	t.Helper()
	s, err := ParseAgentScheduling(raw)
	if err != nil {
		t.Fatalf("ParseAgentScheduling(%s): %v", raw, err)
	}
	return s
}

func checkPresence(t *testing.T, got map[string]NodePresence, want map[string]wantPresence) {
	t.Helper()
	for name, w := range want {
		g, ok := got[name]
		if !ok {
			t.Errorf("node %s: missing from the result", name)
			continue
		}
		if g.State != w.state || g.PodState != w.pod || (w.why != "" && g.Reason != w.why) {
			t.Errorf("node %s: got %s/%s (%s), want %s/%s (%s)", name, g.State, g.PodState, g.Reason, w.state, w.pod, w.why)
		}
	}
	for name := range got {
		if _, ok := want[name]; !ok {
			t.Errorf("node %s: in the result, want it absent from it", name)
		}
	}
}

// Every row of spec 3.1 and the presence rows of the scenario catalogue, one snapshot each.
func TestPresenceStates(t *testing.T) {
	const hybrid = ""
	const tolerateAll = `{"nodeSelector":{},"affinity":{},"tolerations":[{"operator":"Exists"}],"hostNetwork":false}`
	const tolerateNone = `{"nodeSelector":{},"affinity":{},"tolerations":[],"hostNetwork":false}`
	const tolerateNoneHostNet = `{"nodeSelector":{},"affinity":{},"tolerations":[],"hostNetwork":true}`
	const selectWorkers = `{"nodeSelector":{"role":"worker"},"affinity":{},"tolerations":[{"operator":"Exists"}],"hostNetwork":false}`
	const affinityNotGPU = `{"nodeSelector":{},"affinity":{"nodeAffinity":{"requiredDuringSchedulingIgnoredDuringExecution":` +
		`{"nodeSelectorTerms":[{"matchExpressions":[{"key":"gpu","operator":"DoesNotExist"}]}]}}},` +
		`"tolerations":[{"operator":"Exists"}],"hostNetwork":false}`

	started := longAgo.Add(5 * time.Second)
	cases := []struct {
		name     string
		nodes    []PresenceNode
		pods     []AgentPod
		agents   []model.AgentInfo
		departed map[string]DepartedFact
		sched    string
		synced   time.Time
		want     map[string]wantPresence
	}{
		{
			name:   "registered",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{steadyPod("uid-a", "a")},
			agents: []model.AgentInfo{agentOn("a", "uid-a")},
			want:   map[string]wantPresence{"a": {PresenceRegistered, AgentPodReady, whyRegistered}},
		},
		{
			name:   "registered before the pod watcher delivered the pod",
			nodes:  []PresenceNode{pnode("a")},
			agents: []model.AgentInfo{agentOn("a", "uid-a")},
			want:   map[string]wantPresence{"a": {PresenceRegistered, AgentPodNone, whyRegistered}},
		},
		{
			name:   "registered on a cordoned node",
			nodes:  []PresenceNode{pnode("a", cordoned)},
			pods:   []AgentPod{steadyPod("uid-a", "a")},
			agents: []model.AgentInfo{agentOn("a", "uid-a")},
			want:   map[string]wantPresence{"a": {PresenceRegistered, AgentPodReady, whyRegistered}},
		},
		{
			name:   "registered by a 2.x agent that sends no pod_uid",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{steadyPod("uid-a", "a")},
			agents: []model.AgentInfo{agentOn("a", "")},
			want:   map[string]wantPresence{"a": {PresenceRegistered, AgentPodReady, whyRegistered}},
		},
		{
			name:   "an external agent under a node's name does not register that node",
			nodes:  []PresenceNode{pnode("a")},
			agents: []model.AgentInfo{bareHostOn("a")},
			want:   map[string]wantPresence{"a": {PresenceAbsent, AgentPodNone, whyNoPod}},
		},
		{
			name:  "no agent pod on a schedulable node",
			nodes: []PresenceNode{pnode("a")},
			want:  map[string]wantPresence{"a": {PresenceAbsent, AgentPodNone, whyNoPod}},
		},
		{
			name:  "no agent pod on a cordoned node (drained, powered off)",
			nodes: []PresenceNode{pnode("a", cordoned)},
			want:  map[string]wantPresence{"a": {PresenceNotExpected, AgentPodNone, whyNotEligible}},
		},
		{
			name:     "planned departure: the fact is newer than the container start",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{steadyPod("uid-a", "a")},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-time.Minute))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyDeregistered}},
		},
		{
			// startedAt has one-second resolution: a container restarted in the second of the
			// Deregister (a liveness kill) reads as started before the fact.
			name:     "a fact in the same second as the start is void",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{steadyPod("uid-a", "a")},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", started.Add(999*time.Millisecond))},
			want:     map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:     "a fact at the start instant is void",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{steadyPod("uid-a", "a")},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", started)},
			want:     map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:     "a fact one second after the start holds",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{steadyPod("uid-a", "a")},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", started.Add(time.Second))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyDeregistered}},
		},
		{
			name:     "crash loop: a fact in the second the last run started is void",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{crashLoopPod("uid-a", at(-2*time.Minute), 2)},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-2*time.Minute+500*time.Millisecond))},
			want:     map[string]wantPresence{"a": {PresenceLost, AgentPodCrashLoop, whySilent}},
		},
		{
			name:     "crash loop: a fact one second after the last run started holds",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{crashLoopPod("uid-a", at(-2*time.Minute), 2)},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-2*time.Minute+time.Second))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodCrashLoop, whyDeregistered}},
		},
		{
			name:     "planned departure while the node is down and the pod not ready",
			nodes:    []PresenceNode{pnode("a", notReady)},
			pods:     []AgentPod{notReadyPod(steadyPod("uid-a", "a"))},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-time.Hour))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodNotReady, whyDeregistered}},
		},
		{
			name:     "a fact older than the start is void; inside the restart's grace the node stays departed",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{restartedIn(runningPod("uid-a", "a", longAgo, at(-10*time.Second)), longAgo.Add(5*time.Second))},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-5*time.Minute))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyRestart}},
		},
		{
			name:     "a fact older than the start is void; past the grace the node is lost",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{runningPod("uid-a", "a", longAgo, at(-31*time.Second))},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-5*time.Minute))},
			want:     map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:     "the fact of an older pod on the node does not cover the current one",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{steadyPod("uid-new", "a")},
			departed: map[string]DepartedFact{"uid-old": departedAt("a", at(-time.Minute))},
			want:     map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:  "hang without reboot: registration gone, the pod status frozen as running",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{steadyPod("uid-a", "a")},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:  "hang seen by the node lifecycle controller: node NotReady, pod not ready",
			nodes: []PresenceNode{pnode("a", notReady)},
			pods:  []AgentPod{notReadyPod(steadyPod("uid-a", "a"))},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodNotReady, whySilent}},
		},
		{
			name:  "reboot without Deregister: container restarted 10s ago, not registered yet, stays lost",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{restartedIn(runningPod("uid-a", "a", longAgo, at(-10*time.Second)), longAgo.Add(5*time.Second))},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whyRestart}},
		},
		{
			name:  "reboot without Deregister: lost exactly at startedAt + 30s",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{runningPod("uid-a", "a", longAgo, at(-PresenceGrace))},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:  "a first run: a nanosecond before the grace ends the state is withheld",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{runningPod("uid-a", "a", longAgo, at(-PresenceGrace+time.Nanosecond))},
			want:  map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyGrace}},
		},
		{
			name:   "new leader inside its first 30s after sync marks nothing lost",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{steadyPod("uid-a", "a")},
			synced: at(-10 * time.Second),
			want:   map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyLeaderSync}},
		},
		{
			name:   "a container that started after the new leader's sync is in its own grace",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{runningPod("uid-a", "a", longAgo, at(-5*time.Second))},
			synced: at(-10 * time.Second),
			want:   map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyGrace}},
		},
		{
			name:   "a container that started before the new leader's sync is in the leader's grace",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{runningPod("uid-a", "a", longAgo, at(-15*time.Second))},
			synced: at(-10 * time.Second),
			want:   map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyLeaderSync}},
		},
		{
			name:   "new leader 30s after sync: a silent agent is lost",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{steadyPod("uid-a", "a")},
			synced: at(-PresenceGrace),
			want:   map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:  "terminating, not registered, no fact (a 2.x agent deregistered without pod_uid)",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{deleting(steadyPod("uid-a", "a"), at(20*time.Second))},
			want:  map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyTerminating}},
		},
		{
			name:  "terminating without a fact, a nanosecond before deletionTimestamp + grace",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{deleting(steadyPod("uid-a", "a"), at(-PresenceGrace+time.Nanosecond))},
			want:  map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyTerminating}},
		},
		{
			// A deletion on a hung node: the kubelet that would confirm it is dead.
			name:  "terminating without a fact, stuck past deletionTimestamp + grace",
			nodes: []PresenceNode{pnode("a", notReady)},
			pods:  []AgentPod{deleting(steadyPod("uid-a", "a"), at(-PresenceGrace))},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			// The kubelet of a NotReady node is not processing the deletion, and a healthy agent
			// would have deregistered.
			name:  "terminating without a fact on a NotReady node, inside the deadline",
			nodes: []PresenceNode{pnode("a", notReady)},
			pods:  []AgentPod{deleting(steadyPod("uid-a", "a"), at(20*time.Second))},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:     "terminating with a fact on a NotReady node (cordon, planned power-off)",
			nodes:    []PresenceNode{pnode("a", notReady, cordoned)},
			pods:     []AgentPod{notReadyPod(deleting(steadyPod("uid-a", "a"), at(20*time.Second)))},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-10*time.Second))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodNotReady, whyDeregistered}},
		},
		{
			name:     "terminating with a fact stays departed past the deadline",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{deleting(steadyPod("uid-a", "a"), at(-time.Hour))},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-time.Hour-time.Minute))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyDeregistered}},
		},
		{
			name:   "stuck terminating, but a new leader inside its first 30s",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{deleting(steadyPod("uid-a", "a"), at(-time.Hour))},
			synced: at(-10 * time.Second),
			want:   map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyLeaderSync}},
		},
		{
			name:   "terminating and still registered",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{deleting(steadyPod("uid-a", "a"), at(-time.Second))},
			agents: []model.AgentInfo{agentOn("a", "uid-a")},
			want:   map[string]wantPresence{"a": {PresenceRegistered, AgentPodReady, whyRegistered}},
		},
		{
			name:     "terminating with a fact",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{deleting(steadyPod("uid-a", "a"), at(-time.Second))},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-2*time.Second))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyDeregistered}},
		},
		{
			name:  "pod Pending past the grace: nothing was there to lose",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{pendingPod("uid-a", at(-5*time.Minute))},
			want:  map[string]wantPresence{"a": {PresenceAbsent, AgentPodPending, whyNeverStarted}},
		},
		{
			name:  "pod Pending inside the grace has not arrived yet",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{pendingPod("uid-a", at(-10*time.Second))},
			want:  map[string]wantPresence{"a": {PresenceDeparted, AgentPodPending, whyGrace}},
		},
		{
			name:  "pod Pending on a cordoned node is still the node's agent",
			nodes: []PresenceNode{pnode("a", cordoned)},
			pods:  []AgentPod{pendingPod("uid-a", at(-5*time.Minute))},
			want:  map[string]wantPresence{"a": {PresenceAbsent, AgentPodPending, whyNeverStarted}},
		},
		{
			name:  "CrashLoopBackOff without a registration",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{crashLoopPod("uid-a", at(-2*time.Minute), 5)},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodCrashLoop, whySilent}},
		},
		{
			name:  "CrashLoopBackOff: the last run started inside the grace, a lost agent stays lost",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{crashLoopPod("uid-a", at(-10*time.Second), 5)},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodCrashLoop, whyRestart}},
		},
		{
			name:   "CrashLoopBackOff with a registration between the crashes",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{crashLoopPod("uid-a", at(-20*time.Second), 5)},
			agents: []model.AgentInfo{agentOn("a", "uid-a")},
			want:   map[string]wantPresence{"a": {PresenceRegistered, AgentPodCrashLoop, whyRegistered}},
		},
		{
			name:     "CrashLoopBackOff after a planned departure: the crashing run voids the fact",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{crashLoopPod("uid-a", at(-2*time.Minute), 1)},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-10*time.Minute))},
			want:     map[string]wantPresence{"a": {PresenceLost, AgentPodCrashLoop, whySilent}},
		},
		{
			name:  "back from a planned reboot, container being created: the fact still holds",
			nodes: []PresenceNode{pnode("a")},
			pods: []AgentPod{{
				UID: "uid-a", Name: "agent-uid-a", NodeName: "a", Phase: corev1.PodRunning,
				WaitingReason: "ContainerCreating", RestartCount: 0, LastStartedAt: started, CreationTimestamp: longAgo,
			}},
			departed: map[string]DepartedFact{"uid-a": departedAt("a", at(-3*time.Minute))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodNotReady, whyDeregistered}},
		},
		{
			name:   "maxSurge: the old pod's agent is registered, the new pod is pending",
			nodes:  []PresenceNode{pnode("a")},
			pods:   []AgentPod{steadyPod("uid-old", "a"), pendingPod("uid-new", at(-5*time.Second))},
			agents: []model.AgentInfo{agentOn("a", "uid-old")},
			want:   map[string]wantPresence{"a": {PresenceRegistered, AgentPodReady, whyRegistered}},
		},
		{
			name:  "maxSurge: a pending surge pod does not hide the running old one on a node that hangs",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{steadyPod("uid-old", "a"), pendingPod("uid-new", at(-5*time.Minute))},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:  "maxSurge: the same, the surge pod created a moment ago",
			nodes: []PresenceNode{pnode("a")},
			pods:  []AgentPod{steadyPod("uid-old", "a"), pendingPod("uid-new", at(-5*time.Second))},
			want:  map[string]wantPresence{"a": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:  "only pods that never started: the newest decides",
			nodes: []PresenceNode{pnode("a")},
			pods: []AgentPod{pendingPod("uid-1", at(-10*time.Minute)), pendingPod("uid-2", at(-5*time.Minute)),
				deleting(steadyPod("uid-gone", "a"), at(-time.Hour))},
			want: map[string]wantPresence{"a": {PresenceAbsent, AgentPodPending, whyNeverStarted}},
		},
		{
			name:  "maxSurge: old pod terminating, new pod starting, nobody registered",
			nodes: []PresenceNode{pnode("a")},
			pods: []AgentPod{
				deleting(steadyPod("uid-old", "a"), at(-3*time.Second)),
				runningPod("uid-new", "a", at(-20*time.Second), at(-5*time.Second)),
			},
			want: map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyGrace}},
		},
		{
			name:  "IP reuse: a new pod on another node holds the lost node's old IP",
			nodes: []PresenceNode{pnode("a"), pnode("b")},
			pods: []AgentPod{
				withIP(steadyPod("uid-a", "a"), "10.0.0.7"),
				withIP(runningPod("uid-b", "b", at(-time.Minute), at(-55*time.Second)), "10.0.0.7"),
			},
			agents: []model.AgentInfo{func() model.AgentInfo { a := agentOn("b", "uid-b"); a.PodIP = "10.0.0.7"; return a }()},
			want: map[string]wantPresence{
				"a": {PresenceLost, AgentPodReady, whySilent},
				"b": {PresenceRegistered, AgentPodReady, whyRegistered},
			},
		},
		{
			name:   "a deleted node leaves the result with its pods and registrations",
			nodes:  []PresenceNode{pnode("b")},
			pods:   []AgentPod{steadyPod("uid-a", "a"), steadyPod("uid-b", "b")},
			agents: []model.AgentInfo{agentOn("a", "uid-a"), agentOn("b", "uid-b")},
			want:   map[string]wantPresence{"b": {PresenceRegistered, AgentPodReady, whyRegistered}},
		},
		{
			name:     "a re-added node: the new pod is inside its grace, the old pod's fact is irrelevant",
			nodes:    []PresenceNode{pnode("a")},
			pods:     []AgentPod{runningPod("uid-new", "a", at(-5*time.Second), at(-2*time.Second))},
			departed: map[string]DepartedFact{"uid-old": departedAt("a", at(-time.Hour))},
			want:     map[string]wantPresence{"a": {PresenceDeparted, AgentPodReady, whyGrace}},
		},
		{
			name:   "a renamed node: the old name is gone, the new one has its own state",
			nodes:  []PresenceNode{pnode("node-new")},
			pods:   []AgentPod{steadyPod("uid-1", "node-old"), runningPod("uid-2", "node-new", at(-time.Minute), at(-50*time.Second))},
			agents: []model.AgentInfo{agentOn("node-old", "uid-1"), agentOn("node-new", "uid-2")},
			want:   map[string]wantPresence{"node-new": {PresenceRegistered, AgentPodReady, whyRegistered}},
		},
		{
			name:  "tolerate-all agent: a tainted schedulable node without a pod is expected",
			nodes: []PresenceNode{pnode("a", tainted("dedicated", corev1.TaintEffectNoSchedule))},
			sched: tolerateAll,
			want:  map[string]wantPresence{"a": {PresenceAbsent, AgentPodNone, whyNoPod}},
		},
		{
			name:  "cordoned node without a pod is not expected under explicit constraints either",
			nodes: []PresenceNode{pnode("a", cordoned)},
			sched: tolerateAll,
			want:  map[string]wantPresence{"a": {PresenceNotExpected, AgentPodNone, whyNotEligible}},
		},
		{
			name: "taints the agent does not tolerate",
			nodes: []PresenceNode{
				pnode("noschedule", tainted("dedicated", corev1.TaintEffectNoSchedule)),
				pnode("noexecute", tainted("dedicated", corev1.TaintEffectNoExecute)),
				pnode("prefer", tainted("dedicated", corev1.TaintEffectPreferNoSchedule)),
			},
			sched: tolerateNone,
			want: map[string]wantPresence{
				"noschedule": {PresenceNotExpected, AgentPodNone, whyNotEligible},
				"noexecute":  {PresenceNotExpected, AgentPodNone, whyNotEligible},
				"prefer":     {PresenceAbsent, AgentPodNone, whyNoPod},
			},
		},
		{
			name: "the DaemonSet controller's own tolerations",
			nodes: []PresenceNode{
				pnode("not-ready", tainted(corev1.TaintNodeNotReady, corev1.TaintEffectNoExecute)),
				pnode("unreachable", tainted(corev1.TaintNodeUnreachable, corev1.TaintEffectNoExecute)),
				pnode("disk", tainted(corev1.TaintNodeDiskPressure, corev1.TaintEffectNoSchedule)),
				pnode("memory", tainted(corev1.TaintNodeMemoryPressure, corev1.TaintEffectNoSchedule)),
				pnode("pid", tainted(corev1.TaintNodePIDPressure, corev1.TaintEffectNoSchedule)),
				pnode("unschedulable", tainted(corev1.TaintNodeUnschedulable, corev1.TaintEffectNoSchedule)),
				pnode("network", tainted(corev1.TaintNodeNetworkUnavailable, corev1.TaintEffectNoSchedule)),
			},
			sched: tolerateNone,
			want: map[string]wantPresence{
				"not-ready":     {PresenceAbsent, AgentPodNone, whyNoPod},
				"unreachable":   {PresenceAbsent, AgentPodNone, whyNoPod},
				"disk":          {PresenceAbsent, AgentPodNone, whyNoPod},
				"memory":        {PresenceAbsent, AgentPodNone, whyNoPod},
				"pid":           {PresenceAbsent, AgentPodNone, whyNoPod},
				"unschedulable": {PresenceAbsent, AgentPodNone, whyNoPod},
				// Only a hostNetwork pod tolerates network-unavailable.
				"network": {PresenceNotExpected, AgentPodNone, whyNotEligible},
			},
		},
		{
			name:  "network-unavailable is tolerated for a hostNetwork agent",
			nodes: []PresenceNode{pnode("network", tainted(corev1.TaintNodeNetworkUnavailable, corev1.TaintEffectNoSchedule))},
			sched: tolerateNoneHostNet,
			want:  map[string]wantPresence{"network": {PresenceAbsent, AgentPodNone, whyNoPod}},
		},
		{
			name:  "nodeSelector",
			nodes: []PresenceNode{pnode("worker", labelled("role", "worker")), pnode("infra", labelled("role", "infra")), pnode("bare")},
			sched: selectWorkers,
			want: map[string]wantPresence{
				"worker": {PresenceAbsent, AgentPodNone, whyNoPod},
				"infra":  {PresenceNotExpected, AgentPodNone, whyNotEligible},
				"bare":   {PresenceNotExpected, AgentPodNone, whyNotEligible},
			},
		},
		{
			name:  "required node affinity",
			nodes: []PresenceNode{pnode("cpu"), pnode("gpu", labelled("gpu", "a100"))},
			sched: affinityNotGPU,
			want: map[string]wantPresence{
				"cpu": {PresenceAbsent, AgentPodNone, whyNoPod},
				"gpu": {PresenceNotExpected, AgentPodNone, whyNotEligible},
			},
		},
		{
			name:  "a pod on a node the constraints exclude is still that node's agent",
			nodes: []PresenceNode{pnode("infra", labelled("role", "infra"))},
			pods:  []AgentPod{steadyPod("uid-i", "infra")},
			sched: selectWorkers,
			want:  map[string]wantPresence{"infra": {PresenceLost, AgentPodReady, whySilent}},
		},
		{
			name:  "without constraints (2.5.2 hybrid) taints and labels do not matter",
			nodes: []PresenceNode{pnode("a", tainted("dedicated", corev1.TaintEffectNoExecute), labelled("role", "infra"))},
			sched: hybrid,
			want:  map[string]wantPresence{"a": {PresenceAbsent, AgentPodNone, whyNoPod}},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			synced := tc.synced
			if synced.IsZero() {
				synced = at(-time.Hour)
			}
			in := &PresenceInput{
				Nodes:          tc.nodes,
				Pods:           byNode(tc.pods...),
				Agents:         tc.agents,
				Departed:       tc.departed,
				Scheduling:     mustScheduling(t, tc.sched),
				LeaderSyncedAt: synced,
				Now:            presenceNow,
				// The facts here are hours old; the bound has its own cases (TestPresenceGolden).
				DepartureBound: 24 * time.Hour,
			}
			checkPresence(t, Presence(in), tc.want)
		})
	}
}

// The fields T3.4 and T3.6 read besides the state.
func TestPresenceCarriesTheNodeThePodAndTheRegistration(t *testing.T) {
	old := steadyPod("uid-old", "a")
	surge := runningPod("uid-new", "a", at(-20*time.Second), at(-10*time.Second))
	reg := agentOn("a", "uid-old")
	got := Presence(&PresenceInput{
		Nodes:          []PresenceNode{pnode("a", cordoned, notReady), pnode("b")},
		Pods:           byNode(old, surge, steadyPod("uid-b", "b")),
		Agents:         []model.AgentInfo{reg},
		LeaderSyncedAt: at(-24 * time.Hour),
		Now:            presenceNow,
	})
	a := got["a"]
	if a.Zone != "zone-a" || a.Ready || a.Schedulable {
		t.Errorf("a: zone/ready/schedulable = %q/%v/%v, want zone-a/false/false", a.Zone, a.Ready, a.Schedulable)
	}
	if !a.HasPod || a.Pod.UID != "uid-new" {
		t.Errorf("a: pod = %q (has %v), want the surge pod uid-new", a.Pod.UID, a.HasPod)
	}
	if a.Agent.ID != reg.ID {
		t.Errorf("a: agent = %q, want %q", a.Agent.ID, reg.ID)
	}
	if !a.GraceEnds.IsZero() {
		t.Errorf("a: GraceEnds = %v for a registered node, want zero", a.GraceEnds)
	}
	b := got["b"]
	if b.State != PresenceLost || !b.HasPod || b.Pod.UID != "uid-b" || b.Agent.ID != "" {
		t.Errorf("b: %s pod %q agent %q, want lost with pod uid-b and no agent", b.State, b.Pod.UID, b.Agent.ID)
	}
	if want := longAgo.Add(5 * time.Second).Add(PresenceGrace); !slices.Equal(b.Pod.PodIPs, []string{"10.0.0.1"}) || !b.GraceEnds.Equal(want) {
		t.Errorf("b: ips %v GraceEnds %v, want 10.0.0.1 and %v", b.Pod.PodIPs, b.GraceEnds, want)
	}
}

// The pod a pending surge pod stands beside is the one presence reports, addresses included.
func TestPresenceReportsTheStartedPodBesideAPendingSurgePod(t *testing.T) {
	old := withIP(steadyPod("uid-old", "a"), "10.0.0.9")
	got := Presence(&PresenceInput{
		Nodes:          []PresenceNode{pnode("a")},
		Pods:           byNode(old, pendingPod("uid-new", at(-time.Minute))),
		LeaderSyncedAt: at(-time.Hour),
		Now:            presenceNow,
	})["a"]
	if !got.HasPod || got.Pod.UID != "uid-old" || !slices.Equal(got.Pod.PodIPs, []string{"10.0.0.9"}) {
		t.Errorf("pod = %q %v, want the started old pod and its address", got.Pod.UID, got.Pod.PodIPs)
	}
}

// Several registrations on one node (a 2.x agent beside a 3.0 one): the current pod's wins.
func TestPresencePicksTheCurrentPodsRegistration(t *testing.T) {
	legacy := agentOn("a", "")
	legacy.ID = "a-legacy"
	legacy.JoinedAt = at(-time.Second)
	current := agentOn("a", "uid-a")
	current.JoinedAt = at(-time.Minute)
	got := Presence(&PresenceInput{
		Nodes:          []PresenceNode{pnode("a")},
		Pods:           byNode(steadyPod("uid-a", "a")),
		Agents:         []model.AgentInfo{legacy, current},
		LeaderSyncedAt: at(-time.Hour),
		Now:            presenceNow,
	})
	if got["a"].Agent.ID != current.ID {
		t.Errorf("agent = %q, want the current pod's registration %q", got["a"].Agent.ID, current.ID)
	}
}

func TestPresenceGraceDefaultsTo30sAndCanBeSet(t *testing.T) {
	in := &PresenceInput{
		Nodes:          []PresenceNode{pnode("a")},
		Pods:           byNode(runningPod("uid-a", "a", longAgo, at(-45*time.Second))),
		LeaderSyncedAt: at(-time.Hour),
		Now:            presenceNow,
	}
	if got := Presence(in)["a"].State; got != PresenceLost {
		t.Errorf("default grace: %s 45s after the start, want lost", got)
	}
	in.Grace = time.Minute
	if got := Presence(in)["a"].State; got != PresenceDeparted {
		t.Errorf("grace 1m: %s 45s after the start, want departed", got)
	}
}

// presenceTimeline evaluates the node "a" at every second of [from, to] and returns the states seen.
func presenceTimeline(from, to time.Time, input func(now time.Time) *PresenceInput) []timedState {
	var out []timedState
	for now := from; !now.After(to); now = now.Add(time.Second) {
		in := input(now)
		in.Now = now
		out = append(out, timedState{now, Presence(in)["a"].State})
	}
	return out
}

type timedState struct {
	at    time.Time
	state PresenceState
}

func firstState(seen []timedState, s PresenceState) (time.Time, bool) {
	for _, ts := range seen {
		if ts.state == s {
			return ts.at, true
		}
	}
	return time.Time{}, false
}

/*
plannedReboot is a graceful reboot of node a: the agent is registered until sigterm, where it
deregisters (the fact is written, the registration goes); until back the informer holds the status the
kubelet last reported, then the container is being created, starts at restarted and the agent
registers registerAfter later (never, when negative). keepFact keeps the fact past that registration,
as when its clear never reached the ConfigMap.
*/
func plannedReboot(sigterm, back, restarted time.Time, registerAfter time.Duration, keepFact bool) func(time.Time) *PresenceInput {
	firstStart := longAgo.Add(5 * time.Second)
	return func(now time.Time) *PresenceInput {
		in := &PresenceInput{Nodes: []PresenceNode{pnode("a")}, LeaderSyncedAt: at(-24 * time.Hour)}
		pod := steadyPod("uid-a", "a")
		registered := now.Before(sigterm)
		if !now.Before(sigterm) {
			in.Departed = map[string]DepartedFact{"uid-a": departedAt("a", sigterm)}
		}
		switch {
		case now.Before(back):
			// The status the kubelet last reported: running since firstStart.
		case now.Before(restarted):
			pod.StartedAt = time.Time{}
			pod.Ready = false
			pod.WaitingReason = "ContainerCreating"
			pod.LastStartedAt = firstStart
		default:
			pod.StartedAt = restarted
			pod.LastStartedAt = firstStart
			pod.RestartCount = 1
			if registerAfter >= 0 && !now.Before(restarted.Add(registerAfter)) {
				registered = true
				if !keepFact {
					in.Departed = nil
				}
			}
		}
		in.Pods = byNode(pod)
		if registered {
			in.Agents = []model.AgentInfo{agentOn("a", "uid-a")}
		}
		return in
	}
}

func TestPresencePlannedRebootNeverPassesThroughLost(t *testing.T) {
	sigterm := at(0)
	back := sigterm.Add(3 * time.Minute)
	restarted := back.Add(20 * time.Second)
	for _, registerAfter := range []time.Duration{2 * time.Second, 8 * time.Second, PresenceGrace - time.Second} {
		seen := presenceTimeline(sigterm.Add(-time.Minute), restarted.Add(10*time.Minute),
			plannedReboot(sigterm, back, restarted, registerAfter, false))
		if when, ok := firstState(seen, PresenceLost); ok {
			t.Errorf("agent registering %v after the restart: lost at %v", registerAfter, when.Sub(sigterm))
		}
		if when, ok := firstState(seen, PresenceDeparted); !ok || !when.Equal(sigterm) {
			t.Errorf("agent registering %v after the restart: departed first at %v, want at the SIGTERM", registerAfter, when)
		}
	}
}

// Scenario 43: reboot, then the same node hangs.
func TestPresenceRebootThenHang(t *testing.T) {
	sigterm := at(0)
	back := sigterm.Add(3 * time.Minute)
	restarted := back.Add(20 * time.Second)

	t.Run("the agent never registers after the reboot", func(t *testing.T) {
		seen := presenceTimeline(sigterm, restarted.Add(2*time.Minute), plannedReboot(sigterm, back, restarted, -1, true))
		when, ok := firstState(seen, PresenceLost)
		if !ok || !when.Equal(restarted.Add(PresenceGrace)) {
			t.Fatalf("lost first at %v (seen %v), want exactly startedAt+30s = %v", when, ok, restarted.Add(PresenceGrace))
		}
		for _, ts := range seen {
			if ts.at.Before(when) && ts.state != PresenceDeparted {
				t.Errorf("at %v: %s, want departed until the grace ends", ts.at.Sub(sigterm), ts.state)
			}
			if !ts.at.Before(when) && ts.state != PresenceLost {
				t.Errorf("at %v: %s, want lost from the grace end on", ts.at.Sub(sigterm), ts.state)
			}
		}
	})

	// An hour after the reboot the node hangs: the registration is evicted at TTL and nothing about
	// the reboot may make that look planned, whether or not the fact was cleared.
	for _, keepFact := range []bool{false, true} {
		in := plannedReboot(sigterm, back, restarted, 5*time.Second, keepFact)(restarted.Add(time.Hour))
		in.Agents = nil
		in.Now = restarted.Add(time.Hour)
		if got := Presence(in)["a"]; got.State != PresenceLost {
			t.Errorf("hang an hour after the reboot (fact kept %v): %s (%s), want lost", keepFact, got.State, got.Reason)
		}
	}
}

func TestPresenceHangWithoutRebootIsLostAsSoonAsTheRegistrationGoes(t *testing.T) {
	evicted := at(0)
	seen := presenceTimeline(evicted.Add(-10*time.Second), evicted.Add(time.Minute), func(now time.Time) *PresenceInput {
		in := &PresenceInput{
			Nodes:          []PresenceNode{pnode("a")},
			Pods:           byNode(steadyPod("uid-a", "a")),
			LeaderSyncedAt: at(-time.Hour),
		}
		if now.Before(evicted) {
			in.Agents = []model.AgentInfo{agentOn("a", "uid-a")}
		}
		return in
	})
	when, ok := firstState(seen, PresenceLost)
	if !ok || !when.Equal(evicted) {
		t.Fatalf("lost first at %v (seen %v), want at the eviction %v", when, ok, evicted)
	}
	if _, ok := firstState(seen, PresenceDeparted); ok {
		t.Error("a hang without a reboot passed through departed")
	}
}

// Scenario 10: the leader was on the node that hung; the new leader syncs and the fleet re-registers.
func TestPresenceNewLeaderOnlyMarksTheSilentNodeLost(t *testing.T) {
	synced := at(0)
	nodes := []PresenceNode{pnode("a"), pnode("b"), pnode("c")}
	pods := byNode(steadyPod("uid-a", "a"), steadyPod("uid-b", "b"), steadyPod("uid-c", "c"))
	rejoin := map[string]time.Duration{"b": 3 * time.Second, "c": 25 * time.Second}
	for now := synced; !now.After(synced.Add(time.Minute)); now = now.Add(time.Second) {
		var agents []model.AgentInfo
		for name, after := range rejoin {
			if !now.Before(synced.Add(after)) {
				agents = append(agents, agentOn(name, "uid-"+name))
			}
		}
		got := Presence(&PresenceInput{Nodes: nodes, Pods: pods, Agents: agents, LeaderSyncedAt: synced, Now: now})
		for name, np := range got {
			hung := name == "a"
			switch {
			case np.State == PresenceLost && (!hung || now.Before(synced.Add(PresenceGrace))):
				t.Errorf("%v after sync: node %s lost", now.Sub(synced), name)
			case hung && !now.Before(synced.Add(PresenceGrace)) && np.State != PresenceLost:
				t.Errorf("%v after sync: the hung node is %s, want lost", now.Sub(synced), np.State)
			}
		}
	}
}

/*
An agent pod marked terminating (a rollout, a kubectl delete) while its agent is silent. On a
NotReady node (a hang) the kubelet that would carry the deletion out is dead and a healthy agent would
have deregistered: lost throughout, so NodeLost does not resolve mid-outage. On a Ready node the
deletion gets until its deletionTimestamp plus the grace before the silence counts as lost.
*/
func TestPresenceTerminatingWithoutAFact(t *testing.T) {
	for _, ready := range []bool{false, true} {
		evicted := at(0)
		deleted := evicted.Add(2 * time.Minute)
		deletionTimestamp := deleted.Add(30 * time.Second) // the request plus the pod's grace period
		seen := presenceTimeline(evicted, deleted.Add(5*time.Minute), func(now time.Time) *PresenceInput {
			pod := steadyPod("uid-a", "a")
			if !now.Before(deleted) {
				pod = deleting(pod, deletionTimestamp)
			}
			n := pnode("a")
			n.Ready = ready
			return &PresenceInput{Nodes: []PresenceNode{n}, Pods: byNode(pod), LeaderSyncedAt: at(-time.Hour)}
		})
		deadline := deletionTimestamp.Add(PresenceGrace)
		for _, ts := range seen {
			want := PresenceLost
			if ready && !ts.at.Before(deleted) && ts.at.Before(deadline) {
				want = PresenceDeparted
			}
			if ts.state != want {
				t.Errorf("node ready %v, %v after the eviction: %s, want %s", ready, ts.at.Sub(evicted), ts.state, want)
			}
		}
	}
}

// A rollout that goes as planned: the pod is terminating, then gone, then replaced, all before the
// deadline. A 3.0 agent leaves a fact; a 2.x one leaves none.
func TestPresenceRolloutTerminatingNeverLost(t *testing.T) {
	for _, withFact := range []bool{true, false} {
		sigterm := at(0)
		deletionTimestamp := sigterm.Add(30 * time.Second)
		gone := sigterm.Add(4 * time.Second)
		created := gone.Add(time.Second)
		started := created.Add(20 * time.Second) // a slow pull
		registered := started.Add(3 * time.Second)
		seen := presenceTimeline(sigterm.Add(-5*time.Second), registered.Add(time.Minute), func(now time.Time) *PresenceInput {
			in := &PresenceInput{Nodes: []PresenceNode{pnode("a")}, LeaderSyncedAt: at(-time.Hour)}
			var pods []AgentPod
			switch {
			case now.Before(sigterm):
				pods = append(pods, steadyPod("uid-old", "a"))
				in.Agents = []model.AgentInfo{agentOn("a", "uid-old")}
			case now.Before(gone):
				pods = append(pods, deleting(steadyPod("uid-old", "a"), deletionTimestamp))
				if withFact {
					in.Departed = map[string]DepartedFact{"uid-old": departedAt("a", sigterm)}
				}
			}
			switch {
			case now.Before(created):
			case now.Before(started):
				pods = append(pods, pendingPod("uid-new", created))
			default:
				pods = append(pods, runningPod("uid-new", "a", created, started))
				if !now.Before(registered) {
					in.Agents = []model.AgentInfo{agentOn("a", "uid-new")}
				}
			}
			in.Pods = byNode(pods...)
			return in
		})
		if when, ok := firstState(seen, PresenceLost); ok {
			t.Errorf("fact %v: lost %v after the SIGTERM", withFact, when.Sub(sigterm))
		}
		if seen[len(seen)-1].state != PresenceRegistered {
			t.Errorf("fact %v: ends %s, want registered", withFact, seen[len(seen)-1].state)
		}
	}
}

func TestAgentPodState(t *testing.T) {
	cases := []struct {
		name string
		pod  *AgentPod
		want AgentPodState
	}{
		{"none", nil, AgentPodNone},
		{"ready", func() *AgentPod { p := steadyPod("u", "a"); return &p }(), AgentPodReady},
		{"running, not ready", func() *AgentPod { p := notReadyPod(steadyPod("u", "a")); return &p }(), AgentPodNotReady},
		{"pending", func() *AgentPod { p := pendingPod("u", longAgo); return &p }(), AgentPodPending},
		{"image pull backoff before the first start", func() *AgentPod {
			p := pendingPod("u", longAgo)
			p.WaitingReason = "ImagePullBackOff"
			return &p
		}(), AgentPodPending},
		{"crashloop", func() *AgentPod { p := crashLoopPod("u", longAgo, 3); return &p }(), AgentPodCrashLoop},
		{"crashloop wins over a ready condition left from the last run", func() *AgentPod {
			p := crashLoopPod("u", longAgo, 3)
			p.Ready = true
			return &p
		}(), AgentPodCrashLoop},
	}
	for _, tc := range cases {
		if got := agentPodState(tc.pod); got != tc.want {
			t.Errorf("%s: %s, want %s", tc.name, got, tc.want)
		}
	}
}

// storedEdge is bareHostOn("edge")'s agent as the state keeps it, last seen at seen.
func storedEdge(seen time.Time) ExternalFact {
	return ExternalFact{
		Node: "edge", Zone: "external", Address: "192.0.2.10",
		Ports:    map[string]int{"http": 8080, "udp": 8081, "metrics": 9091},
		Labels:   map[string]string{model.LabelExternal: "true"},
		LastSeen: seen,
	}
}

var edgeID = bareHostOn("edge").ID

type wantExternal struct {
	state  PresenceState
	reason PresenceReason
	listed bool
	forget bool
}

/*
External agents have no pod to decide on: a live registration is registered, a stored removal is
departed, and a stored agent that stays unregistered past the grace (from the leader's sync, or from
when its registration would have run out) is lost. A lost agent stays listed for a day and is
forgotten after a week, as is a departed one; both clocks run from the stored facts, so a new leader
keeps them.
*/
func TestExternalPresence(t *testing.T) {
	const ttl = time.Minute
	synced := at(-time.Hour)
	cases := []struct {
		name     string
		agents   []model.AgentInfo
		external map[string]ExternalFact
		syncedAt time.Time
		want     wantExternal
	}{
		{
			name:     "a live registration",
			agents:   []model.AgentInfo{bareHostOn("edge")},
			external: map[string]ExternalFact{edgeID: storedEdge(at(-2 * time.Hour))},
			want:     wantExternal{PresenceRegistered, whyRegistered, true, false},
		},
		{
			name:   "a live registration the state does not have yet",
			agents: []model.AgentInfo{bareHostOn("edge")},
			want:   wantExternal{PresenceRegistered, whyRegistered, true, false},
		},
		{
			name:   "a live registration beats a stored removal",
			agents: []model.AgentInfo{bareHostOn("edge")},
			external: map[string]ExternalFact{edgeID: func() ExternalFact {
				f := storedEdge(at(-time.Hour))
				f.Removed = at(-time.Minute)
				return f
			}()},
			want: wantExternal{PresenceRegistered, whyRegistered, true, false},
		},
		{
			name: "removed",
			external: map[string]ExternalFact{edgeID: func() ExternalFact {
				f := storedEdge(at(-time.Hour))
				f.Removed = at(-time.Minute)
				return f
			}()},
			want: wantExternal{PresenceDeparted, whyDeregistered, false, false},
		},
		{
			name: "removed a week ago",
			external: map[string]ExternalFact{edgeID: func() ExternalFact {
				f := storedEdge(at(-8 * 24 * time.Hour))
				f.Removed = at(-7 * 24 * time.Hour)
				return f
			}()},
			want: wantExternal{PresenceDeparted, whyDeregistered, false, true},
		},
		{
			name:     "silent, but the leader synced inside the grace",
			external: map[string]ExternalFact{edgeID: storedEdge(at(-2 * time.Hour))},
			syncedAt: at(-20 * time.Second),
			want:     wantExternal{PresenceDeparted, whyGrace, false, false},
		},
		{
			name:     "silent, but its registration ran out inside the grace",
			external: map[string]ExternalFact{edgeID: storedEdge(at(-ttl - 20*time.Second))},
			want:     wantExternal{PresenceDeparted, whyGrace, false, false},
		},
		{
			name:     "silent past the grace",
			external: map[string]ExternalFact{edgeID: storedEdge(at(-ttl - 31*time.Second))},
			want:     wantExternal{PresenceLost, whySilent, true, false},
		},
		{
			name:     "lost for almost a day",
			external: map[string]ExternalFact{edgeID: storedEdge(at(-24*time.Hour - ttl - PresenceGrace + time.Second))},
			want:     wantExternal{PresenceLost, whySilent, true, false},
		},
		{
			name:     "lost for a day",
			external: map[string]ExternalFact{edgeID: storedEdge(at(-24*time.Hour - ttl - PresenceGrace))},
			want:     wantExternal{PresenceLost, whySilent, false, false},
		},
		{
			name:     "lost for a week",
			external: map[string]ExternalFact{edgeID: storedEdge(at(-7*24*time.Hour - ttl - PresenceGrace))},
			want:     wantExternal{PresenceLost, whySilent, false, true},
		},
		{
			name: "lost without an address",
			external: map[string]ExternalFact{edgeID: func() ExternalFact {
				f := storedEdge(at(-2 * time.Hour))
				f.Address = ""
				return f
			}()},
			want: wantExternal{PresenceLost, whySilent, false, false},
		},
		{
			name:     "a fact never seen counts from the leader's sync",
			external: map[string]ExternalFact{edgeID: storedEdge(time.Time{})},
			syncedAt: at(-25 * time.Hour),
			want:     wantExternal{PresenceLost, whySilent, false, false},
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			syncedAt := tc.syncedAt
			if syncedAt.IsZero() {
				syncedAt = synced
			}
			in := &PresenceInput{
				Nodes:          []PresenceNode{pnode("edge")},
				Agents:         append([]model.AgentInfo{agentOn("edge", "uid-1")}, tc.agents...),
				External:       tc.external,
				AgentTTL:       ttl,
				LeaderSyncedAt: syncedAt,
				Now:            presenceNow,
			}
			got := ExternalPresence(in)
			if len(got) != 1 {
				t.Fatalf("ExternalPresence = %v, want exactly %s", got, edgeID)
			}
			p := got[edgeID]
			if w := (wantExternal{p.State, p.Reason, p.Listed, p.Forget}); w != tc.want {
				t.Errorf("got %+v, want %+v", w, tc.want)
			}
			if (p.State == PresenceLost) != p.Agent.Lost {
				t.Errorf("Agent.Lost = %v in state %s", p.Agent.Lost, p.State)
			}
			if got := Presence(in)["edge"].State; got != PresenceRegistered {
				t.Errorf("the node edge reads %s: an external agent changed the cluster node's presence", got)
			}
		})
	}
}

// A lost external agent is listed with what the state says about it, and its lost clock runs from its
// last sighting plus the registration's TTL and the grace, not from the leader's sync.
func TestExternalPresenceCarriesTheStoredAgent(t *testing.T) {
	seen := at(-3 * time.Hour)
	in := &PresenceInput{
		External:       map[string]ExternalFact{edgeID: storedEdge(seen)},
		AgentTTL:       time.Minute,
		LeaderSyncedAt: at(-time.Minute),
		Now:            presenceNow,
	}
	p := ExternalPresence(in)[edgeID]
	want := model.AgentInfo{
		ID: edgeID, NodeName: "edge", PodIP: "192.0.2.10", Zone: "external",
		Labels:   map[string]string{model.LabelExternal: "true"},
		HTTPPort: 8080, UDPPort: 8081, MetricsPort: 9091, Lost: true,
	}
	if !reflect.DeepEqual(p.Agent, want) {
		t.Errorf("Agent = %+v\nwant %+v", p.Agent, want)
	}
	if !p.Agent.IsExternal() {
		t.Error("the stored agent is not external")
	}
	if want := seen.Add(time.Minute + PresenceGrace); !p.Since.Equal(want) {
		t.Errorf("Since = %v, want %v", p.Since, want)
	}

	in.Agents = []model.AgentInfo{bareHostOn("edge")}
	if p := ExternalPresence(in)[edgeID]; !reflect.DeepEqual(p.Agent, bareHostOn("edge")) {
		t.Errorf("registered Agent = %+v, want the registration", p.Agent)
	}
}

package controller

import (
	"context"
	"slices"
	"sync/atomic"
	"testing"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/types"
	"k8s.io/client-go/kubernetes/fake"
	"k8s.io/client-go/tools/cache"
)

const (
	testAgentNamespace = "kconmon"
	testAgentSelector  = "app.kubernetes.io/name=kconmon-ng,app.kubernetes.io/component=agent"
)

var (
	testAgentLabels = map[string]string{"app.kubernetes.io/name": "kconmon-ng", "app.kubernetes.io/component": "agent"}
	podEpoch        = time.Date(2026, 10, 25, 9, 0, 0, 0, time.UTC)
)

// agentPodObject is a running, ready agent pod on node, created at podEpoch+age.
func agentPodObject(name, uid, node string, age time.Duration) *corev1.Pod {
	return &corev1.Pod{
		ObjectMeta: metav1.ObjectMeta{
			Name:              name,
			Namespace:         testAgentNamespace,
			UID:               types.UID(uid),
			Labels:            testAgentLabels,
			CreationTimestamp: metav1.NewTime(podEpoch.Add(age)),
		},
		Spec: corev1.PodSpec{
			NodeName: node,
			Containers: []corev1.Container{{
				Name: AgentContainerName,
				Env: []corev1.EnvVar{{Name: podUIDEnv, ValueFrom: &corev1.EnvVarSource{
					FieldRef: &corev1.ObjectFieldSelector{FieldPath: "metadata.uid"},
				}}},
				Ports: []corev1.ContainerPort{
					{Name: "http", ContainerPort: 8080, Protocol: corev1.ProtocolTCP},
					{Name: "metrics", ContainerPort: 9091, Protocol: corev1.ProtocolTCP},
					{Name: "grpc", ContainerPort: 9090, Protocol: corev1.ProtocolUDP},
				},
			}},
		},
		Status: corev1.PodStatus{
			Phase:      corev1.PodRunning,
			PodIPs:     []corev1.PodIP{{IP: "10.0.0.1"}, {IP: "fd00::1"}},
			Conditions: []corev1.PodCondition{{Type: corev1.PodReady, Status: corev1.ConditionTrue}},
			ContainerStatuses: []corev1.ContainerStatus{{
				Name:  AgentContainerName,
				Ready: true,
				State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
					StartedAt: metav1.NewTime(podEpoch.Add(age + 2*time.Second)),
				}},
			}},
		},
	}
}

func newTestPodWatcher(t *testing.T) *PodWatcher {
	t.Helper()
	pw, err := NewPodWatcher(fake.NewClientset(), testAgentNamespace, testAgentSelector, AgentContainerName)
	if err != nil {
		t.Fatal(err)
	}
	return pw
}

func waitUntil(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.After(5 * time.Second)
	for !cond() {
		select {
		case <-deadline:
			t.Fatalf("timed out waiting until %s", what)
		case <-time.After(5 * time.Millisecond):
		}
	}
}

func podUIDs(pods []AgentPod) []string {
	uids := make([]string, 0, len(pods))
	for i := range pods {
		uids = append(uids, pods[i].UID)
	}
	return uids
}

func TestNewPodWatcherRefusesAnUnscopedWatch(t *testing.T) {
	client := fake.NewClientset()
	cases := []struct{ name, namespace, selector, container string }{
		{"no namespace", "", testAgentSelector, AgentContainerName},
		{"no selector", testAgentNamespace, "", AgentContainerName},
		{"selector of every pod", testAgentNamespace, " ", AgentContainerName},
		{"bad selector", testAgentNamespace, "app=(", AgentContainerName},
		{"no container", testAgentNamespace, testAgentSelector, ""},
	}
	for _, tc := range cases {
		if _, err := NewPodWatcher(client, tc.namespace, tc.selector, tc.container); err == nil {
			t.Errorf("%s: NewPodWatcher accepted it", tc.name)
		}
	}
}

// The watch is namespaced and filtered by the agent selector: a pod of another release or another
// app in the namespace is not an agent.
func TestPodWatcherSyncsOnlyTheAgentPodsOfItsNamespace(t *testing.T) {
	foreign := agentPodObject("web-1", "uid-web", "node-a", 0)
	foreign.Labels = map[string]string{"app.kubernetes.io/name": "web"}
	elsewhere := agentPodObject("agent-x", "uid-x", "node-a", 0)
	elsewhere.Namespace = "other"
	client := fake.NewClientset(agentPodObject("agent-a", "uid-a", "node-a", 0), foreign, elsewhere)

	pw, err := NewPodWatcher(client, testAgentNamespace, testAgentSelector, AgentContainerName)
	if err != nil {
		t.Fatal(err)
	}
	if pw.HasSynced() {
		t.Fatal("HasSynced before Start")
	}
	if _, synced := pw.LiveUIDs(); synced {
		t.Fatal("LiveUIDs reports synced before Start")
	}

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pw.Start(ctx)
	if !pw.WaitForSync(ctx) {
		t.Fatal("WaitForSync returned false")
	}
	if !pw.HasSynced() {
		t.Fatal("HasSynced false after WaitForSync")
	}

	snap := pw.Snapshot()
	if len(snap) != 1 || !slices.Equal(podUIDs(snap["node-a"]), []string{"uid-a"}) {
		t.Fatalf("Snapshot = %v, want node-a with uid-a only", snap)
	}
	live, synced := pw.LiveUIDs()
	if !synced || len(live) != 1 {
		t.Fatalf("LiveUIDs = %v, %v; want {uid-a}, true", live, synced)
	}
	if _, ok := live["uid-a"]; !ok {
		t.Fatalf("LiveUIDs = %v, want uid-a", live)
	}
}

func TestPodWatcherWaitForSyncGivesUpWithItsContext(t *testing.T) {
	pw := newTestPodWatcher(t)
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if pw.WaitForSync(ctx) {
		t.Fatal("WaitForSync reported a sync on a watcher that was never started")
	}
}

func TestPodWatcherFollowsAddUpdateDelete(t *testing.T) {
	client := fake.NewClientset()
	pw, err := NewPodWatcher(client, testAgentNamespace, testAgentSelector, AgentContainerName)
	if err != nil {
		t.Fatal(err)
	}
	var changes atomic.Int32
	pw.OnChange(func() { changes.Add(1) })

	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	pw.Start(ctx)
	if !pw.WaitForSync(ctx) {
		t.Fatal("WaitForSync returned false")
	}

	pods := client.CoreV1().Pods(testAgentNamespace)
	pod := agentPodObject("agent-b", "uid-b", "node-b", 0)
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	if _, err := pods.Create(ctx, pod, metav1.CreateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the pod is added", func() bool { return len(pw.Snapshot()["node-b"]) == 1 })
	if pw.Snapshot()["node-b"][0].Ready {
		t.Fatal("pod reported ready before its Ready condition is true")
	}
	// The callback runs after the pod is stored, so it may trail the snapshot by a moment.
	waitUntil(t, "the change callback on add", func() bool { return changes.Load() > 0 })

	pod.Status.Conditions[0].Status = corev1.ConditionTrue
	if _, err := pods.UpdateStatus(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the pod turns ready", func() bool {
		p := pw.Snapshot()["node-b"]
		return len(p) == 1 && p[0].Ready
	})

	// A pod relabelled out of the selector is no agent any more.
	pod.Labels = map[string]string{"app.kubernetes.io/name": "kconmon-ng"}
	if _, err := pods.Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the relabelled pod is dropped", func() bool { return len(pw.Snapshot()) == 0 })

	pod.Labels = testAgentLabels
	if _, err := pods.Update(ctx, pod, metav1.UpdateOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the pod is back", func() bool { return len(pw.Snapshot()["node-b"]) == 1 })

	if err := pods.Delete(ctx, "agent-b", metav1.DeleteOptions{}); err != nil {
		t.Fatal(err)
	}
	waitUntil(t, "the pod is deleted", func() bool { return len(pw.Snapshot()) == 0 })
	if _, ok := mustLive(t, pw)["uid-b"]; ok {
		t.Fatal("a deleted pod is still live")
	}
}

func mustLive(t *testing.T, pw *PodWatcher) map[string]struct{} {
	t.Helper()
	live, _ := pw.LiveUIDs()
	return live
}

func TestPodWatcherReadsTheAgentContainerOnly(t *testing.T) {
	pw := newTestPodWatcher(t)
	pod := agentPodObject("agent-a", "uid-a", "node-a", 0)
	// A sidecar listed first, running and with ports of its own, must not stand in for the agent.
	pod.Spec.Containers = append([]corev1.Container{{
		Name:  "sidecar",
		Ports: []corev1.ContainerPort{{Name: "http", ContainerPort: 1234}},
	}}, pod.Spec.Containers...)
	pod.Status.Phase = corev1.PodRunning
	pod.Status.Conditions[0].Status = corev1.ConditionFalse
	pod.Status.ContainerStatuses = []corev1.ContainerStatus{
		{
			Name:         "sidecar",
			RestartCount: 9,
			State: corev1.ContainerState{Running: &corev1.ContainerStateRunning{
				StartedAt: metav1.NewTime(podEpoch.Add(time.Hour)),
			}},
		},
		{
			Name:         AgentContainerName,
			RestartCount: 3,
			State: corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{
				Reason: "CrashLoopBackOff",
			}},
		},
	}
	pw.onPodEvent(pod)

	got := pw.Snapshot()["node-a"]
	if len(got) != 1 {
		t.Fatalf("node-a has %d pods, want 1", len(got))
	}
	p := got[0]
	if p.UID != "uid-a" || p.Name != "agent-a" || p.NodeName != "node-a" {
		t.Errorf("identity = %q %q %q", p.UID, p.Name, p.NodeName)
	}
	if !slices.Equal(p.PodIPs, []string{"10.0.0.1", "fd00::1"}) {
		t.Errorf("PodIPs = %v", p.PodIPs)
	}
	if want := map[string]int{"http": 8080, "metrics": 9091, "grpc": 9090}; !mapsEqual(p.Ports, want) {
		t.Errorf("Ports = %v, want %v", p.Ports, want)
	}
	if p.Phase != corev1.PodRunning || p.Ready {
		t.Errorf("phase/ready = %s/%v, want Running/false", p.Phase, p.Ready)
	}
	if p.WaitingReason != "CrashLoopBackOff" || p.RestartCount != 3 {
		t.Errorf("waiting/restarts = %q/%d, want CrashLoopBackOff/3", p.WaitingReason, p.RestartCount)
	}
	if !p.StartedAt.IsZero() {
		t.Errorf("StartedAt = %v for a container that is not running", p.StartedAt)
	}
	if !p.CreationTimestamp.Equal(podEpoch) || p.Terminating() {
		t.Errorf("created/terminating = %v/%v", p.CreationTimestamp, p.Terminating())
	}

	pod = pod.DeepCopy()
	pod.Status.ContainerStatuses[1].State = corev1.ContainerState{Running: &corev1.ContainerStateRunning{
		StartedAt: metav1.NewTime(podEpoch.Add(time.Minute)),
	}}
	deleted := metav1.NewTime(podEpoch.Add(2 * time.Minute))
	pod.DeletionTimestamp = &deleted
	pw.onPodEvent(pod)
	p = pw.Snapshot()["node-a"][0]
	if !p.StartedAt.Equal(podEpoch.Add(time.Minute)) || p.WaitingReason != "" {
		t.Errorf("running agent: StartedAt %v, waiting %q", p.StartedAt, p.WaitingReason)
	}
	if !p.Terminating() || !p.DeletionTimestamp.Equal(deleted.Time) {
		t.Errorf("terminating = %v, DeletionTimestamp %v", p.Terminating(), p.DeletionTimestamp)
	}
}

func mapsEqual(a, b map[string]int) bool {
	if len(a) != len(b) {
		return false
	}
	for k, v := range a {
		if bv, ok := b[k]; !ok || bv != v {
			return false
		}
	}
	return true
}

// A DaemonSet with maxSurge runs the old and the new pod on one node for a while; both are kept.
func TestPodWatcherKeepsEveryPodOfANode(t *testing.T) {
	pw := newTestPodWatcher(t)
	pw.onPodEvent(agentPodObject("agent-old", "uid-old", "node-a", 0))
	pw.onPodEvent(agentPodObject("agent-new", "uid-new", "node-a", time.Minute))
	pw.onPodEvent(agentPodObject("agent-b", "uid-b", "node-b", 0))

	snap := pw.Snapshot()
	if got := podUIDs(snap["node-a"]); !slices.Equal(got, []string{"uid-new", "uid-old"}) {
		t.Fatalf("node-a pods = %v, want newest first [uid-new uid-old]", got)
	}
	if got := podUIDs(snap["node-b"]); !slices.Equal(got, []string{"uid-b"}) {
		t.Fatalf("node-b pods = %v", got)
	}

	pw.onPodDelete(agentPodObject("agent-old", "uid-old", "node-a", 0))
	if got := podUIDs(pw.Snapshot()["node-a"]); !slices.Equal(got, []string{"uid-new"}) {
		t.Fatalf("node-a pods after deleting the old one = %v", got)
	}
}

// The informer hands a missed delete over as a tombstone.
func TestPodWatcherHandlesATombstone(t *testing.T) {
	pw := newTestPodWatcher(t)
	pod := agentPodObject("agent-a", "uid-a", "node-a", 0)
	pw.onPodEvent(pod)
	pw.onPodDelete(cache.DeletedFinalStateUnknown{Key: "kconmon/agent-a", Obj: pod})
	if len(pw.Snapshot()) != 0 {
		t.Fatalf("tombstone left %v", pw.Snapshot())
	}
}

// A DaemonSet pod waiting for the scheduler has no spec.nodeName yet, and that wait (no room on the
// node) is the pending state; the DaemonSet controller pins the target node in its affinity.
func TestPodWatcherPlacesAnUnscheduledDaemonSetPodOnItsNode(t *testing.T) {
	pw := newTestPodWatcher(t)
	pod := agentPodObject("agent-a", "uid-a", "", 0)
	pod.Status = corev1.PodStatus{Phase: corev1.PodPending}
	pod.Spec.Affinity = &corev1.Affinity{NodeAffinity: &corev1.NodeAffinity{
		RequiredDuringSchedulingIgnoredDuringExecution: &corev1.NodeSelector{
			NodeSelectorTerms: []corev1.NodeSelectorTerm{{
				MatchFields: []corev1.NodeSelectorRequirement{{
					Key: "metadata.name", Operator: corev1.NodeSelectorOpIn, Values: []string{"node-a"},
				}},
			}},
		},
	}}
	pw.onPodEvent(pod)

	got := pw.Snapshot()["node-a"]
	if len(got) != 1 || got[0].Phase != corev1.PodPending || got[0].NodeName != "node-a" {
		t.Fatalf("node-a pods = %+v, want the pending pod", got)
	}

	// Without a node of its own it belongs to no node, yet it is a live pod object.
	pod = pod.DeepCopy()
	pod.UID = "uid-loose"
	pod.Name = "agent-loose"
	pod.Spec.Affinity = nil
	pw.onPodEvent(pod)
	if _, ok := pw.Snapshot()[""]; ok {
		t.Fatal("a pod without a node is listed under the empty node name")
	}
	if _, ok := mustLive(t, pw)["uid-loose"]; !ok {
		t.Fatal("a pod without a node is missing from LiveUIDs")
	}
}

func TestPodWatcherSnapshotIsACopy(t *testing.T) {
	pw := newTestPodWatcher(t)
	pw.onPodEvent(agentPodObject("agent-a", "uid-a", "node-a", 0))

	snap := pw.Snapshot()
	snap["node-a"][0].Ports["http"] = 1
	snap["node-a"][0].PodIPs[0] = "192.0.2.1"
	snap["node-a"] = nil
	live, _ := pw.LiveUIDs()
	delete(live, "uid-a")

	p := pw.Snapshot()["node-a"]
	if len(p) != 1 || p[0].Ports["http"] != 8080 || p[0].PodIPs[0] != "10.0.0.1" {
		t.Fatalf("watcher state changed through a snapshot: %+v", p)
	}
	if _, ok := mustLive(t, pw)["uid-a"]; !ok {
		t.Fatal("watcher state changed through LiveUIDs")
	}
}

// Presence only reads the fields above; a pod update that moves none of them is no change.
func TestPodWatcherCallsBackOnlyOnAChangeItTracks(t *testing.T) {
	pw := newTestPodWatcher(t)
	var changes int
	pw.OnChange(func() { changes++ })

	pod := agentPodObject("agent-a", "uid-a", "node-a", 0)
	pw.onPodEvent(pod)
	if changes != 1 {
		t.Fatalf("add: %d callbacks, want 1", changes)
	}
	pod = pod.DeepCopy()
	pod.Annotations = map[string]string{"x": "y"}
	pw.onPodEvent(pod)
	if changes != 1 {
		t.Fatalf("annotation-only update: %d callbacks, want 1", changes)
	}
	pod = pod.DeepCopy()
	pod.Status.ContainerStatuses[0].RestartCount = 1
	pw.onPodEvent(pod)
	if changes != 2 {
		t.Fatalf("restart count update: %d callbacks, want 2", changes)
	}
	pw.onPodDelete(pod)
	pw.onPodDelete(pod)
	if changes != 3 {
		t.Fatalf("delete twice: %d callbacks, want 3", changes)
	}
}

func TestCurrentPod(t *testing.T) {
	pod := func(uid string, age time.Duration, terminating bool) AgentPod {
		p := AgentPod{UID: uid, Name: "agent-" + uid, CreationTimestamp: podEpoch.Add(age)}
		if terminating {
			p.DeletionTimestamp = podEpoch.Add(time.Hour)
		}
		return p
	}
	cases := []struct {
		name string
		pods []AgentPod
		want string
	}{
		{"none", nil, ""},
		{"one", []AgentPod{pod("a", 0, false)}, "a"},
		{"newest of two live", []AgentPod{pod("old", 0, false), pod("new", time.Minute, false)}, "new"},
		{"live beats a newer terminating one", []AgentPod{pod("live", 0, false), pod("dying", time.Minute, true)}, "live"},
		{"newest terminating when none is live", []AgentPod{pod("t1", 0, true), pod("t2", time.Minute, true)}, "t2"},
		// creationTimestamp has one-second resolution; the choice must not depend on input order.
		{"same second, by name", []AgentPod{pod("b", 0, false), pod("a", 0, false)}, "b"},
		{"same second, by name, reversed", []AgentPod{pod("a", 0, false), pod("b", 0, false)}, "b"},
	}
	for _, tc := range cases {
		got, ok := CurrentPod(tc.pods)
		if ok != (tc.want != "") || got.UID != tc.want {
			t.Errorf("%s: CurrentPod = %q, %v; want %q", tc.name, got.UID, ok, tc.want)
		}
	}
}

// A pod reported with status.podIP alone (an older kubelet, a single-stack status) still has its address.
func TestPodWatcherFallsBackToPodIP(t *testing.T) {
	pw := newTestPodWatcher(t)
	pod := agentPodObject("agent-a", "uid-a", "node-a", 0)
	pod.Status.PodIPs = nil
	pod.Status.PodIP = "10.0.0.9"
	pw.onPodEvent(pod)
	if got := pw.Snapshot()["node-a"][0].PodIPs; !slices.Equal(got, []string{"10.0.0.9"}) {
		t.Fatalf("PodIPs = %v, want [10.0.0.9]", got)
	}
}

// A relist after a watch gap delivers a pod deleted and recreated under the same name as one update.
func TestPodWatcherDropsTheOldUIDOfARecreatedPod(t *testing.T) {
	pw := newTestPodWatcher(t)
	old := agentPodObject("agent-a", "uid-1", "node-a", 0)
	pw.onPodEvent(old)
	pw.onPodUpdate(old, agentPodObject("agent-a", "uid-2", "node-a", time.Minute))

	if got := podUIDs(pw.Snapshot()["node-a"]); !slices.Equal(got, []string{"uid-2"}) {
		t.Fatalf("node-a pods = %v, want [uid-2]", got)
	}
	if _, ok := mustLive(t, pw)["uid-1"]; ok {
		t.Fatal("the replaced pod's UID is still live")
	}
}

// LastStartedAt is what voids a departure fact while the container waits between runs: StartedAt is
// zero then, and a crash loop that began after a planned departure must not look planned.
func TestPodWatcherReadsTheLastRunsStart(t *testing.T) {
	pw := newTestPodWatcher(t)
	pod := agentPodObject("agent-a", "uid-a", "node-a", 0)
	pod.Status.ContainerStatuses[0].RestartCount = 4
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Waiting: &corev1.ContainerStateWaiting{Reason: "CrashLoopBackOff"}}
	pod.Status.ContainerStatuses[0].LastTerminationState = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		StartedAt: metav1.NewTime(podEpoch.Add(time.Hour)), FinishedAt: metav1.NewTime(podEpoch.Add(time.Hour + time.Second)),
	}}
	pw.onPodEvent(pod)
	p := pw.Snapshot()["node-a"][0]
	if !p.StartedAt.IsZero() || !p.LastStartedAt.Equal(podEpoch.Add(time.Hour)) {
		t.Errorf("waiting: StartedAt %v LastStartedAt %v, want zero and the last run's start", p.StartedAt, p.LastStartedAt)
	}

	// Terminated now, about to restart: the run that just ended is the latest.
	pod = pod.DeepCopy()
	pod.Status.ContainerStatuses[0].State = corev1.ContainerState{Terminated: &corev1.ContainerStateTerminated{
		StartedAt: metav1.NewTime(podEpoch.Add(2 * time.Hour)),
	}}
	pw.onPodEvent(pod)
	if p = pw.Snapshot()["node-a"][0]; !p.LastStartedAt.Equal(podEpoch.Add(2 * time.Hour)) {
		t.Errorf("terminated: LastStartedAt %v, want the current state's start", p.LastStartedAt)
	}
}

func TestPodWatcherPodByUID(t *testing.T) {
	pw := newTestPodWatcher(t)
	pw.onPodEvent(agentPodObject("agent-a", "uid-a", "node-a", 0))
	p, ok := pw.PodByUID("uid-a")
	if !ok || p.Name != "agent-a" || p.NodeName != "node-a" {
		t.Fatalf("PodByUID(uid-a) = %+v, %v", p, ok)
	}
	p.PodIPs[0] = "changed"
	if again, _ := pw.PodByUID("uid-a"); again.PodIPs[0] != "10.0.0.1" {
		t.Error("PodByUID returned the watcher's own slice")
	}
	if _, ok := pw.PodByUID("uid-b"); ok {
		t.Error("PodByUID found a pod that does not exist")
	}
	if _, ok := pw.PodByUID(""); ok {
		t.Error("PodByUID found a pod for an empty UID")
	}
}

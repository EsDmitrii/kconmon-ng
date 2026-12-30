package controller

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"maps"
	"reflect"
	"slices"
	"strings"
	"sync"
	"time"

	corev1 "k8s.io/api/core/v1"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/apimachinery/pkg/labels"
	"k8s.io/client-go/informers"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/cache"
)

// AgentContainerName is the agent's container in the chart's DaemonSet.
const AgentContainerName = "agent"

// agentZoneAnnotation carries the chart's agent.zone on every agent pod; the agent reads it as its
// configured zone (KCONMON_NG_ZONE).
const agentZoneAnnotation = "kconmon-ng.zone"

// AgentPod is what presence needs from one agent pod. Container fields are the agent container's.
type AgentPod struct {
	UID      string
	Name     string
	NodeName string
	PodIPs   []string
	// HostNetwork is spec.hostNetwork: the pod sends from its node's addresses.
	HostNetwork bool
	// SendsPodUID is an agent container given its pod UID (podUIDEnv): a 3.0 agent, which registers
	// with it. A pod without it runs an agent older than 3.0 (the DaemonSet rollout from 2.5.x).
	SendsPodUID bool
	// Ports are the agent container's containerPorts by port name.
	Ports         map[string]int
	Phase         corev1.PodPhase
	Ready         bool
	WaitingReason string
	RestartCount  int32
	// StartedAt is state.running.startedAt; zero while the container is not running.
	StartedAt time.Time
	// LastStartedAt is when the last run that ended had started (state.terminated, else
	// lastState.terminated); zero before any run ended.
	LastStartedAt time.Time
	// StartSeen is the latest run's start on the controller's clock (PodWatcher stamps it), PrevStartSeen
	// the run's before it while the latest one runs; zero when unknown. StartedAt and LastStartedAt are
	// the node's clock, which may be off by hours.
	StartSeen         time.Time
	PrevStartSeen     time.Time
	CreationTimestamp time.Time
	// DeletionTimestamp is zero unless the pod is terminating.
	DeletionTimestamp time.Time
	// ConfiguredZone is the zone the agent is configured with (agentZoneAnnotation); empty when the
	// controller resolves it.
	ConfiguredZone string
}

func (p *AgentPod) Terminating() bool { return !p.DeletionTimestamp.IsZero() }

func (p *AgentPod) clone() AgentPod {
	c := *p
	c.PodIPs = slices.Clone(p.PodIPs)
	c.Ports = maps.Clone(p.Ports)
	return c
}

/*
CurrentPod picks the pod that speaks for a node: the newest non-terminating one by creation time, or
the newest terminating one when all are going. A DaemonSet with maxSurge runs the old and the new pod
side by side, and the new one is the node's agent from its creation on.
*/
func CurrentPod(pods []AgentPod) (AgentPod, bool) {
	best := -1
	for i := range pods {
		if best < 0 || newerPod(&pods[i], &pods[best]) {
			best = i
		}
	}
	if best < 0 {
		return AgentPod{}, false
	}
	return pods[best].clone(), true
}

// newerPod orders a before b: live before terminating, then by age.
func newerPod(a, b *AgentPod) bool {
	if a.Terminating() != b.Terminating() {
		return !a.Terminating()
	}
	return comparePodAge(a, b) < 0
}

// comparePodAge orders newer first, then by name: creationTimestamp has one-second resolution, and
// the order must not depend on how the pods were listed.
func comparePodAge(a, b *AgentPod) int {
	if c := b.CreationTimestamp.Compare(a.CreationTimestamp); c != 0 {
		return c
	}
	return strings.Compare(b.Name, a.Name)
}

// PodWatcher follows the agent pods of the controller's namespace. It keeps every pod, several per
// node during a surge rollout; CurrentPod picks one.
type PodWatcher struct {
	mu       sync.RWMutex
	pods     map[string]*AgentPod // by UID; an entry is replaced, never changed in place
	onChange func()
	// starts stamps each run of each pod by its node-clock start: see stampStarts.
	starts map[string]map[int64]time.Time
	now    func() time.Time

	selector  labels.Selector
	container string
	factory   informers.SharedInformerFactory
	synced    cache.InformerSynced
	access    listAccess
}

func NewPodWatcher(clientset kubernetes.Interface, namespace, selector, container string) (*PodWatcher, error) {
	if namespace == "" {
		return nil, errors.New("pod watcher: no namespace")
	}
	if container == "" {
		return nil, errors.New("pod watcher: no agent container name")
	}
	sel, err := labels.Parse(selector)
	if err != nil {
		return nil, fmt.Errorf("pod watcher: agent pod selector %q: %w", selector, err)
	}
	if sel.Empty() {
		return nil, fmt.Errorf("pod watcher: agent pod selector %q selects every pod in %s", selector, namespace)
	}

	pw := &PodWatcher{
		pods:      make(map[string]*AgentPod),
		starts:    make(map[string]map[int64]time.Time),
		now:       time.Now,
		selector:  sel,
		container: container,
	}
	pw.factory = informers.NewSharedInformerFactoryWithOptions(clientset, 0,
		informers.WithNamespace(namespace),
		informers.WithTweakListOptions(func(o *metav1.ListOptions) { o.LabelSelector = sel.String() }))
	informer := pw.factory.Core().V1().Pods().Informer()
	if herr := informer.SetWatchErrorHandlerWithContext(pw.access.observe); herr != nil {
		return nil, fmt.Errorf("pod watcher: %w", herr)
	}
	reg, err := informer.AddEventHandler(cache.ResourceEventHandlerFuncs{
		AddFunc:    pw.onPodEvent,
		UpdateFunc: pw.onPodUpdate,
		DeleteFunc: pw.onPodDelete,
	})
	if err != nil {
		return nil, fmt.Errorf("pod watcher: %w", err)
	}
	// The handler's own sync, not the informer's: true once the initial list has reached pw.pods.
	pw.synced = reg.HasSynced
	return pw, nil
}

// Start runs the informer until ctx is done. It does not wait for the sync; see WaitForSync.
func (pw *PodWatcher) Start(ctx context.Context) {
	pw.factory.Start(ctx.Done())
}

func (pw *PodWatcher) HasSynced() bool { return pw.synced() }

func (pw *PodWatcher) forbidden() bool { return pw.access.forbidden() }

// WaitForSync blocks until the initial list is in, or ctx is done; it reports whether it synced.
func (pw *PodWatcher) WaitForSync(ctx context.Context) bool {
	return cache.WaitForCacheSync(ctx.Done(), pw.synced)
}

// OnChange registers a callback invoked after any AgentPod field of any pod changes. It is called
// synchronously from the informer, without pw.mu held, once per event: coalescing is the caller's.
func (pw *PodWatcher) OnChange(fn func()) {
	pw.mu.Lock()
	pw.onChange = fn
	pw.mu.Unlock()
}

// Snapshot returns the pods by node, newest first, as a copy. A pod whose node is unknown (see
// podNode) is left out.
func (pw *PodWatcher) Snapshot() map[string][]AgentPod {
	pw.mu.RLock()
	defer pw.mu.RUnlock()

	byNode := make(map[string][]AgentPod)
	for _, p := range pw.pods {
		if p.NodeName == "" {
			continue
		}
		byNode[p.NodeName] = append(byNode[p.NodeName], p.clone())
	}
	for _, pods := range byNode {
		slices.SortFunc(pods, func(a, b AgentPod) int { return comparePodAge(&a, &b) })
	}
	return byNode
}

// PodByUID returns the agent pod with this UID, as a copy.
func (pw *PodWatcher) PodByUID(uid string) (AgentPod, bool) {
	pw.mu.RLock()
	defer pw.mu.RUnlock()
	p, ok := pw.pods[uid]
	if !ok {
		return AgentPod{}, false
	}
	return p.clone(), true
}

/*
LiveUIDs returns the UIDs of every agent pod object, bound to a node or not, and whether the initial
list was in when they were taken. Before the sync the set is partial, and a caller that deletes what
is missing from it would delete facts of pods that exist.
*/
func (pw *PodWatcher) LiveUIDs() (map[string]struct{}, bool) {
	// Read first: sync only ever turns true, so true here means the map below holds the list.
	synced := pw.synced()
	pw.mu.RLock()
	defer pw.mu.RUnlock()
	live := make(map[string]struct{}, len(pw.pods))
	for uid := range pw.pods {
		live[uid] = struct{}{}
	}
	return live, synced
}

func (pw *PodWatcher) onPodEvent(obj any) {
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		return
	}
	pw.access.heard()
	// The apiserver filters by the selector; this keeps a relabelled pod out of the map either way.
	if !pw.selector.Matches(labels.Set(pod.Labels)) {
		pw.onPodDelete(pod)
		return
	}
	next := pw.agentPod(pod)

	pw.mu.Lock()
	pw.stampStarts(next)
	prev, existed := pw.pods[next.UID]
	changed := !existed || !reflect.DeepEqual(prev, next)
	pw.pods[next.UID] = next
	pw.mu.Unlock()

	if changed {
		slog.Debug("agent pod updated", "pod", next.Name, "uid", next.UID, "node", next.NodeName,
			"phase", next.Phase, "ready", next.Ready, "waiting", next.WaitingReason)
		pw.notify()
	}
}

// onPodUpdate drops the old object's entry when the UID changed: a relist after a watch gap delivers
// a pod deleted and recreated under the same name as one update.
func (pw *PodWatcher) onPodUpdate(oldObj, newObj any) {
	if prev, ok := oldObj.(*corev1.Pod); ok {
		if pod, ok := newObj.(*corev1.Pod); ok && prev.UID != pod.UID {
			pw.onPodDelete(prev)
		}
	}
	pw.onPodEvent(newObj)
}

func (pw *PodWatcher) onPodDelete(obj any) {
	pw.access.heard()
	pod, ok := obj.(*corev1.Pod)
	if !ok {
		tombstone, ok := obj.(cache.DeletedFinalStateUnknown)
		if !ok {
			return
		}
		if pod, ok = tombstone.Obj.(*corev1.Pod); !ok {
			return
		}
	}

	uid := string(pod.UID)
	pw.mu.Lock()
	_, existed := pw.pods[uid]
	delete(pw.pods, uid)
	delete(pw.starts, uid)
	pw.mu.Unlock()

	if existed {
		slog.Debug("agent pod removed", "pod", pod.Name, "uid", uid)
		pw.notify()
	}
}

func (pw *PodWatcher) notify() {
	pw.mu.RLock()
	fn := pw.onChange
	pw.mu.RUnlock()
	if fn != nil {
		fn()
	}
}

// podUIDEnv is the agent's env var for its pod UID (Downward API), which agents older than 3.0 lack.
const podUIDEnv = "KCONMON_NG_POD_UID"

func (pw *PodWatcher) agentPod(pod *corev1.Pod) *AgentPod {
	p := &AgentPod{
		UID:               string(pod.UID),
		Name:              pod.Name,
		NodeName:          podNode(pod),
		Phase:             pod.Status.Phase,
		ConfiguredZone:    pod.Annotations[agentZoneAnnotation],
		CreationTimestamp: pod.CreationTimestamp.Time,
		HostNetwork:       pod.Spec.HostNetwork,
	}
	if pod.DeletionTimestamp != nil {
		p.DeletionTimestamp = pod.DeletionTimestamp.Time
	}
	for _, ip := range pod.Status.PodIPs {
		p.PodIPs = append(p.PodIPs, ip.IP)
	}
	if len(p.PodIPs) == 0 && pod.Status.PodIP != "" {
		p.PodIPs = []string{pod.Status.PodIP}
	}
	for i := range pod.Status.Conditions {
		if c := &pod.Status.Conditions[i]; c.Type == corev1.PodReady {
			p.Ready = c.Status == corev1.ConditionTrue
		}
	}
	for i := range pod.Spec.Containers {
		c := &pod.Spec.Containers[i]
		if c.Name != pw.container {
			continue
		}
		p.SendsPodUID = slices.ContainsFunc(c.Env, func(e corev1.EnvVar) bool { return e.Name == podUIDEnv })
		for _, port := range c.Ports {
			if port.Name != "" {
				if p.Ports == nil {
					p.Ports = make(map[string]int, len(c.Ports))
				}
				p.Ports[port.Name] = int(port.ContainerPort)
			}
		}
	}
	for i := range pod.Status.ContainerStatuses {
		cs := &pod.Status.ContainerStatuses[i]
		if cs.Name != pw.container {
			continue
		}
		p.RestartCount = cs.RestartCount
		if w := cs.State.Waiting; w != nil {
			p.WaitingReason = w.Reason
		}
		if r := cs.State.Running; r != nil {
			p.StartedAt = r.StartedAt.Time
		}
		if t := cs.State.Terminated; t != nil {
			p.LastStartedAt = t.StartedAt.Time
		} else if t := cs.LastTerminationState.Terminated; t != nil {
			p.LastStartedAt = t.StartedAt.Time
		}
	}
	return p
}

/*
stampStarts sets p.StartSeen and p.PrevStartSeen from the controller's clock. A start is stamped once,
the first time this replica sees it: with the time it saw it when it saw the container running after
the initial list (live), else with the earlier of the node's startedAt and that first sight (a list
inherits starts that may be hours old). Every replica runs the watcher, so a new leader has the live
stamps of the old one's term. Caller holds pw.mu.
*/
func (pw *PodWatcher) stampStarts(p *AgentPod) {
	runs := pw.starts[p.UID]
	if runs == nil {
		runs = make(map[int64]time.Time, 2)
		pw.starts[p.UID] = runs
	}
	now := pw.now()
	live := pw.synced != nil && pw.synced()
	stamp := func(nodeClock time.Time, running bool) time.Time {
		if nodeClock.IsZero() {
			return time.Time{}
		}
		key := nodeClock.UnixNano()
		if t, ok := runs[key]; ok {
			return t
		}
		t := now
		if (!live || !running) && nodeClock.Before(now) {
			t = nodeClock
		}
		runs[key] = t
		return t
	}
	if !p.StartedAt.IsZero() {
		p.StartSeen = stamp(p.StartedAt, true)
		p.PrevStartSeen = stamp(p.LastStartedAt, false)
	} else {
		p.StartSeen = stamp(p.LastStartedAt, false)
	}
	// Only the runs the pod still reports can be asked for again.
	for key := range runs {
		if key != p.StartedAt.UnixNano() && key != p.LastStartedAt.UnixNano() {
			delete(runs, key)
		}
	}
}

/*
podNode is the node a pod runs on, or, for a DaemonSet pod the scheduler has not placed yet, the node
the DaemonSet controller pinned it to with a metadata.name field affinity. That wait (no room on the
node) is the pending state presence reports.
*/
func podNode(pod *corev1.Pod) string {
	if pod.Spec.NodeName != "" {
		return pod.Spec.NodeName
	}
	a := pod.Spec.Affinity
	if a == nil || a.NodeAffinity == nil || a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution == nil {
		return ""
	}
	for _, term := range a.NodeAffinity.RequiredDuringSchedulingIgnoredDuringExecution.NodeSelectorTerms {
		for _, f := range term.MatchFields {
			if f.Key == "metadata.name" && f.Operator == corev1.NodeSelectorOpIn && len(f.Values) == 1 {
				return f.Values[0]
			}
		}
	}
	return ""
}

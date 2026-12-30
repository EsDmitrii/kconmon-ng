package controller

import (
	"errors"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

// fakePodLookup is a pod watcher by UID.
type fakePodLookup map[string]AgentPod

func (f fakePodLookup) PodByUID(uid string) (AgentPod, bool) {
	p, ok := f[uid]
	return p, ok
}

func lookupOf(pods ...AgentPod) fakePodLookup {
	f := fakePodLookup{}
	for _, p := range pods {
		f[p.UID] = p
	}
	return f
}

func registeredIDs(r *Registry) []string {
	all := r.GetAll()
	ids := make([]string, 0, len(all))
	for _, a := range all {
		ids = append(ids, a.ID)
	}
	slices.Sort(ids)
	return ids
}

type recordedPodChange struct {
	reason   string
	subjects []string
	ids      []string
}

func recordPodChanges(r *Registry) func() []recordedPodChange {
	var mu sync.Mutex
	var out []recordedPodChange
	r.OnChange(func(agents []model.AgentInfo, c TopologyChange) {
		rc := recordedPodChange{reason: c.Reason}
		for _, s := range c.Subjects {
			rc.subjects = append(rc.subjects, s.AgentID)
		}
		for i := range agents {
			rc.ids = append(rc.ids, agents[i].ID)
		}
		slices.Sort(rc.ids)
		mu.Lock()
		out = append(out, rc)
		mu.Unlock()
	})
	return func() []recordedPodChange {
		mu.Lock()
		defer mu.Unlock()
		return slices.Clone(out)
	}
}

var (
	oldPod = runningPod("uid-old", "node-a", podEpoch, podEpoch.Add(time.Second))
	newPod = runningPod("uid-new", "node-a", podEpoch.Add(time.Minute), podEpoch.Add(time.Minute+time.Second))
)

func TestRegisterAgentReplacesTheOlderRegistrationsOfItsNode(t *testing.T) {
	r := NewRegistry(30 * time.Second)
	r.SetPodLookup(lookupOf(oldPod, newPod))
	if _, err := r.RegisterAgent(agentOn("node-a", "uid-old")); err != nil {
		t.Fatal(err)
	}
	legacy := agentOn("node-a", "")
	legacy.ID = "node-a-legacy"
	r.Register(legacy)
	r.Register(agentOn("node-b", "uid-b"))
	r.Register(bareHostOn("node-a"))
	changes := recordPodChanges(r)

	if _, err := r.RegisterAgent(agentOn("node-a", "uid-new")); err != nil {
		t.Fatalf("the newest pod's registration: %v", err)
	}
	want := []string{"node-a-agent-uid-new", "node-a-node-a", "node-b-agent-uid-b"}
	if got := registeredIDs(r); !slices.Equal(got, want) {
		t.Errorf("registry = %v, want %v: the node's older registrations go, other nodes and external agents stay", got, want)
	}

	got := changes()
	if len(got) != 2 {
		t.Fatalf("changes = %+v, want an eviction of the replaced ones, then the registration", got)
	}
	if got[0].reason != reasonAgentEvicted || !slices.Equal(got[0].subjects, []string{"node-a-agent-uid-old", "node-a-legacy"}) {
		t.Errorf("first change = %+v, want agent_evicted of the two replaced registrations", got[0])
	}
	if slices.Contains(got[0].ids, "node-a-agent-uid-new") {
		t.Errorf("the eviction's snapshot %v already holds the new agent", got[0].ids)
	}
	if got[1].reason != reasonAgentRegistered || !slices.Equal(got[1].ids, want) {
		t.Errorf("second change = %+v, want agent_registered with snapshot %v", got[1], want)
	}
}

func TestRegisterAgentRefusesAnOlderPodWhileANewerOnesAgentIsRegistered(t *testing.T) {
	r := NewRegistry(30 * time.Second)
	r.SetPodLookup(lookupOf(oldPod, newPod))
	if _, err := r.RegisterAgent(agentOn("node-a", "uid-new")); err != nil {
		t.Fatal(err)
	}
	changes := recordPodChanges(r)

	_, err := r.RegisterAgent(agentOn("node-a", "uid-old"))
	if !errors.Is(err, ErrSuperseded) {
		t.Fatalf("older pod's registration: %v, want ErrSuperseded", err)
	}
	if err.Error() != "superseded by a newer agent pod on this node" {
		t.Errorf("message %q", err)
	}
	if got := registeredIDs(r); !slices.Equal(got, []string{"node-a-agent-uid-new"}) {
		t.Errorf("registry = %v, want the newer pod's agent alone", got)
	}
	if got := changes(); len(got) != 0 {
		t.Errorf("a refused registration published %+v", got)
	}
}

// Two live agents on one node (maxSurge) must converge on the newer pod whatever order they race in.
func TestRegisterAgentConvergesOnTheNewestPod(t *testing.T) {
	for range 200 {
		r := NewRegistry(30 * time.Second)
		r.SetPodLookup(lookupOf(oldPod, newPod))
		var wg sync.WaitGroup
		for _, uid := range []string{"uid-old", "uid-new"} {
			wg.Go(func() {
				for range 3 {
					_, _ = r.RegisterAgent(agentOn("node-a", uid))
				}
			})
		}
		wg.Wait()
		if got := registeredIDs(r); !slices.Equal(got, []string{"node-a-agent-uid-new"}) {
			t.Fatalf("registry = %v, want the newer pod's agent alone", got)
		}
	}
}

// Whatever the pod watcher cannot place keeps the 2.5 registry: by agent id, beside the others.
func TestRegisterAgentKeepsThe25BehaviourForAnUnknownPod(t *testing.T) {
	legacy := agentOn("node-a", "")
	legacy.ID = "node-a-legacy"
	external := bareHostOn("node-a")
	external.PodUID = "uid-new"
	cases := []struct {
		name   string
		lookup AgentPodLookup
		info   model.AgentInfo
	}{
		{"no pod watcher (degraded)", nil, agentOn("node-a", "uid-new")},
		{"a UID the pod watcher does not know", lookupOf(oldPod), agentOn("node-a", "uid-new")},
		{"a 2.x agent without pod_uid", lookupOf(oldPod, newPod), legacy},
		{"an external agent", lookupOf(oldPod, newPod), external},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			r := NewRegistry(30 * time.Second)
			r.Register(agentOn("node-a", "uid-old"))
			if tc.lookup != nil {
				r.SetPodLookup(tc.lookup)
			}
			if _, err := r.RegisterAgent(tc.info); err != nil {
				t.Fatalf("RegisterAgent: %v", err)
			}
			want := []string{"node-a-agent-uid-old", tc.info.ID}
			slices.Sort(want)
			if got := registeredIDs(r); !slices.Equal(got, want) {
				t.Errorf("registry = %v, want %v", got, want)
			}
		})
	}
}

func TestRegisterAgentDropsARegistrationWhosePodIsGone(t *testing.T) {
	r := NewRegistry(30 * time.Second)
	r.Register(agentOn("node-a", "uid-gone"))
	r.SetPodLookup(lookupOf(newPod))
	if _, err := r.RegisterAgent(agentOn("node-a", "uid-new")); err != nil {
		t.Fatal(err)
	}
	if got := registeredIDs(r); !slices.Equal(got, []string{"node-a-agent-uid-new"}) {
		t.Errorf("registry = %v, want the live pod's agent alone", got)
	}
}

func TestRegisterAgentReRegistrationOfTheSameAgentEvictsNothing(t *testing.T) {
	r := NewRegistry(30 * time.Second)
	r.SetPodLookup(lookupOf(newPod))
	if _, err := r.RegisterAgent(agentOn("node-a", "uid-new")); err != nil {
		t.Fatal(err)
	}
	changes := recordPodChanges(r)
	if _, err := r.RegisterAgent(agentOn("node-a", "uid-new")); err != nil {
		t.Fatal(err)
	}
	got := changes()
	if len(got) != 1 || got[0].reason != reasonAgentRegistered {
		t.Errorf("changes = %+v, want one agent_registered", got)
	}
}

func TestDeregisterPodRemovesOnlyThatPodsRegistrations(t *testing.T) {
	r := NewRegistry(30 * time.Second)
	a := agentOn("node-a", "uid-a")
	r.Register(a)

	r.DeregisterPod(a.ID, "uid-other")
	if _, ok := r.Get(a.ID); !ok {
		t.Fatal("a Deregister naming another pod removed the registration")
	}
	r.DeregisterPod(a.ID, "uid-a")
	if _, ok := r.Get(a.ID); ok {
		t.Fatal("the pod's own Deregister left its registration")
	}

	// After a failover the agent id may be unknown; the pod UID still names the registration.
	r.Register(a)
	r.DeregisterPod("unknown-id", "uid-a")
	if _, ok := r.Get(a.ID); ok {
		t.Error("a Deregister by pod UID under an unknown id left the pod's registration")
	}

	// Without a UID on either side it is the 2.5 Deregister by id.
	legacy := agentOn("node-b", "")
	r.Register(legacy)
	r.DeregisterPod(legacy.ID, "uid-whatever")
	if _, ok := r.Get(legacy.ID); ok {
		t.Error("a registration without a UID survived its Deregister")
	}
	r.Register(a)
	r.DeregisterPod(a.ID, "")
	if _, ok := r.Get(a.ID); ok {
		t.Error("a Deregister without a UID left the registration of its id")
	}
}

func TestRegistryGet(t *testing.T) {
	r := NewRegistry(30 * time.Second)
	a := agentOn("node-a", "uid-a")
	r.Register(a)
	got, ok := r.Get(a.ID)
	if !ok || got.PodUID != "uid-a" || got.NodeName != "node-a" {
		t.Errorf("Get = %+v, %v", got, ok)
	}
	if _, ok := r.Get("nope"); ok {
		t.Error("Get found an unknown id")
	}
}

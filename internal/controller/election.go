package controller

import (
	"context"
	"log/slog"
	"os"
	"strings"
	"time"

	apierrors "k8s.io/apimachinery/pkg/api/errors"
	metav1 "k8s.io/apimachinery/pkg/apis/meta/v1"
	"k8s.io/client-go/kubernetes"
	"k8s.io/client-go/tools/leaderelection"
	"k8s.io/client-go/tools/leaderelection/resourcelock"
)

// Lease timings: a failover completes well inside one agent TTL, so agents relocate before the new
// leader would start evicting them.
const (
	defaultLeaseDuration = 15 * time.Second
	defaultRenewDeadline = 10 * time.Second
	defaultRetryPeriod   = 2 * time.Second

	defaultLeaseName = "kconmon-ng-controller"

	// serviceAccountNamespaceFile is where kubelet projects the pod's namespace.
	serviceAccountNamespaceFile = "/var/run/secrets/kubernetes.io/serviceaccount/namespace" //nolint:gosec // G101: a path, not a credential
)

// electionOptions is everything the Lease-backed election needs; tests shorten the timings.
type electionOptions struct {
	client        kubernetes.Interface
	namespace     string
	leaseName     string
	identity      string
	leaseDuration time.Duration
	renewDeadline time.Duration
	retryPeriod   time.Duration
}

// electionOptionsFor builds in-cluster options from the pod's downward-API environment. The
// namespace is empty when it cannot be determined, which the caller treats as "no election".
func electionOptionsFor(client kubernetes.Interface) *electionOptions {
	identity := os.Getenv("KCONMON_NG_POD_NAME")
	if identity == "" {
		identity, _ = os.Hostname()
	}

	leaseName := os.Getenv("KCONMON_NG_LEASE_NAME")
	if leaseName == "" {
		leaseName = defaultLeaseName
	}

	return &electionOptions{
		client:        client,
		namespace:     controllerNamespace(),
		leaseName:     leaseName,
		identity:      identity,
		leaseDuration: defaultLeaseDuration,
		renewDeadline: defaultRenewDeadline,
		retryPeriod:   defaultRetryPeriod,
	}
}

// controllerNamespace is the controller pod's namespace: the downward API's, else the one kubelet
// projects next to the service account token; "" outside a pod. The Lease, the agent pods and the
// state ConfigMap all live there.
func controllerNamespace() string {
	if ns := os.Getenv("KCONMON_NG_POD_NAMESPACE"); ns != "" {
		return ns
	}
	if b, err := os.ReadFile(serviceAccountNamespaceFile); err == nil {
		return strings.TrimSpace(string(b))
	}
	return ""
}

// runLeaderElection contends for the Lease until ctx is done. Losing it is normal, so the replica
// keeps contending instead of exiting.
func (c *Controller) runLeaderElection(ctx context.Context, opts *electionOptions) {
	lock := &observedLock{
		Interface: &resourcelock.LeaseLock{
			LeaseMeta:  metav1.ObjectMeta{Name: opts.leaseName, Namespace: opts.namespace},
			Client:     opts.client.CoordinationV1(),
			LockConfig: resourcelock.ResourceLockConfig{Identity: opts.identity},
		},
		read: c.leaseRead,
	}
	c.leaseDuration.Store(int64(opts.leaseDuration))

	c.keptStore.Store(newKeptLease(opts.client.CoordinationV1().Leases(opts.namespace), opts.leaseName, opts.identity))

	cfg := leaderelection.LeaderElectionConfig{
		Lock:          lock,
		LeaseDuration: opts.leaseDuration,
		RenewDeadline: opts.renewDeadline,
		RetryPeriod:   opts.retryPeriod,
		// Hand the lease back on SIGTERM so a rolling restart fails over in one retry period.
		ReleaseOnCancel: true,
		Callbacks: leaderelection.LeaderCallbacks{
			OnStartedLeading: func(ctx context.Context) {
				slog.Info("acquired controller lease",
					"lease", opts.leaseName, "namespace", opts.namespace, "identity", opts.identity)
				c.lead(ctx)
			},
			OnStoppedLeading: func() {
				slog.Warn("lost controller lease",
					"lease", opts.leaseName, "namespace", opts.namespace, "identity", opts.identity)
				c.demote()
			},
		},
	}

	for ctx.Err() == nil {
		le, err := leaderelection.NewLeaderElector(cfg)
		if err != nil {
			slog.Error("leader election unavailable, staying a standby", "error", err)
			return
		}

		// A term of its own, so a leader can hand the Lease back (yieldLease) and contend again.
		tctx, yield := context.WithCancel(ctx)
		c.yieldTerm.Store(&yield)
		le.Run(tctx)
		yielded := tctx.Err() != nil && ctx.Err() == nil
		c.yieldTerm.Store(nil)
		yield()

		pause := opts.retryPeriod
		if yielded {
			// Long enough for a standby, which tries every retryPeriod, to take it first.
			pause = 2 * opts.leaseDuration
		}
		select {
		case <-ctx.Done():
		case <-time.After(pause):
		}
	}
}

/*
observedLock is the Lease lock, telling the replica each time a round trip to the Lease worked: its
proof that its own API access, and so its informers' caches, are current (nodeFactsFresh). A write
counts as a read does: a leader whose renewals work only updates the Lease and never reads it
(client-go's fast path), and would otherwise turn stale one lease duration into its term.
*/
type observedLock struct {
	resourcelock.Interface
	read func()
}

func (l *observedLock) Get(ctx context.Context) (*resourcelock.LeaderElectionRecord, []byte, error) {
	rec, raw, err := l.Interface.Get(ctx)
	if err == nil || apierrors.IsNotFound(err) {
		l.read()
	}
	return rec, raw, err
}

func (l *observedLock) Create(ctx context.Context, ler resourcelock.LeaderElectionRecord) error { //nolint:gocritic // hugeParam: the signature is resourcelock.Interface's
	err := l.Interface.Create(ctx, ler)
	if err == nil {
		l.read()
	}
	return err
}

func (l *observedLock) Update(ctx context.Context, ler resourcelock.LeaderElectionRecord) error { //nolint:gocritic // hugeParam: the signature is resourcelock.Interface's
	err := l.Interface.Update(ctx, ler)
	if err == nil {
		l.read()
	}
	return err
}

// leaseRead notes a round trip to the Lease that worked (a read, or the leader's renewal), and has the
// node facts written again after a spell without one.
func (c *Controller) leaseRead() {
	prev := c.leaseReadAt.Swap(time.Now().UnixNano())
	if d := c.leaseDuration.Load(); d > 0 && time.Since(time.Unix(0, prev)) > time.Duration(d) {
		c.kickPeers()
	}
}

/*
yieldLease hands the Lease back and contends again after a pause, for a leader that hears no agent
while their pods run (owner call 3 of cards/presence.md): a leader cut off from the pod network keeps
its Lease through the API, and the fleet would have no agent facts until the fault ends. The state is
written first, as on a shutdown. It reports whether there was a term to end.
*/
func (c *Controller) yieldLease() bool {
	yield := c.yieldTerm.Load()
	if yield == nil || !c.IsLeader() {
		return false
	}
	if store := c.leaderStore(); store != nil {
		ctx, cancel := context.WithTimeout(context.Background(), stateShutdownFlushTimeout)
		if err := store.Flush(ctx); err != nil {
			slog.Warn("the controller state was not written before the lease was handed back", "error", err)
		}
		cancel()
	}
	(*yield)()
	return true
}

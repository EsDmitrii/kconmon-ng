//go:build integration

package webhooks

// Two console replicas and a restart on a real PostgreSQL: the advisory lock and the JSONB round
// trip of the firing set have no in-process equivalent.

import (
	"context"
	"net/url"
	"os"
	"sync"
	"testing"
	"time"

	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

const integrationConnectTimeout = 10 * time.Second

func webhooksTestDSN(t *testing.T) string {
	t.Helper()
	dsn := os.Getenv("KCONMON_TEST_DATABASE_DSN")
	if dsn == "" {
		t.Skip("KCONMON_TEST_DATABASE_DSN not set")
	}
	u, err := url.Parse(dsn)
	if err != nil {
		t.Fatalf("parse KCONMON_TEST_DATABASE_DSN: %v", err)
	}
	const ownDB = "kconmon_webhooks_test"
	ctx, cancel := context.WithTimeout(context.Background(), integrationConnectTimeout)
	defer cancel()
	admin, err := pgxpool.New(ctx, dsn)
	if err != nil {
		t.Fatalf("connect: %v", err)
	}
	defer admin.Close()
	if _, err := admin.Exec(ctx, "DROP DATABASE IF EXISTS "+ownDB+" WITH (FORCE)"); err != nil {
		t.Fatalf("drop %s: %v", ownDB, err)
	}
	if _, err := admin.Exec(ctx, "CREATE DATABASE "+ownDB); err != nil {
		t.Fatalf("create %s: %v", ownDB, err)
	}
	u.Path = "/" + ownDB
	return u.String()
}

func openReplicaDB(t *testing.T, dsn string, migrate bool) *store.DB {
	t.Helper()
	ctx, cancel := context.WithTimeout(context.Background(), integrationConnectTimeout)
	defer cancel()
	db, err := store.Open(ctx, dsn, 4, integrationConnectTimeout, migrate)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

func TestAlertWatcherTwoReplicasAndARestartOnPostgres(t *testing.T) {
	dsn := webhooksTestDSN(t)
	ctx := context.Background()
	src := &liveSource{body: promBody(t)}
	a, na := newReplica(t, src, openReplicaDB(t, dsn, true), nil)
	b, nb := newReplica(t, src, openReplicaDB(t, dsn, false), nil)
	both := func() {
		var wg sync.WaitGroup
		for range 3 {
			for _, w := range []*AlertWatcher{a, b} {
				wg.Go(func() { w.tick(ctx) })
			}
		}
		wg.Wait()
		b.tick(ctx)
	}

	both()
	alert := managedAlert(testRuleID, "EdgePairLoss", map[string]string{"source_node": "n1", "destination_node": "n2"})
	src.show(promBody(t, alert))
	both()
	if f := countEvents(store.WebhookEventAlertFired, na, nb); f != 1 {
		t.Fatalf("fired %d times across two replicas polling at once, want 1: a=%+v b=%+v", f, na.recorded(), nb.recorded())
	}

	// Both processes go; a new one comes up while the alert still fires, then it resolves.
	c, nc := newReplica(t, src, openReplicaDB(t, dsn, true), nil)
	c.tick(ctx)
	if got := nc.recorded(); len(got) != 0 {
		t.Fatalf("after the restart, still firing: %+v, want nothing", got)
	}
	src.show(promBody(t))
	c.tick(ctx)
	got := nc.recorded()
	if len(got) != 1 || got[0].event != store.WebhookEventAlertResolved || got[0].alert.Labels["source_node"] != "n1" ||
		!got[0].alert.FiredAt.Equal(testActiveAt) {
		t.Fatalf("after the restart, resolved: %+v, want one alert.resolved of the alert posted before", got)
	}
	if r := countEvents(store.WebhookEventAlertResolved, na, nb); r != 0 {
		t.Errorf("the stopped replicas resolved %d", r)
	}
}

//go:build integration

package store_test

// TestWebhook* require a real PostgreSQL.

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"os"
	"testing"
	"time"

	"github.com/google/uuid"
	_ "github.com/jackc/pgx/v5/stdlib" // registers the "pgx" database/sql driver goose runs on
	"github.com/pressly/goose/v3"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// newWebhooksDB opens a *store.DB with migrations applied, dropping and
// re-creating the schema first -- same convention as newAnnotationsDB.
func newWebhooksDB(t *testing.T) *store.DB {
	t.Helper()
	dsn := testDSN(t)
	dropSchema(t, dsn)
	t.Cleanup(func() { dropSchema(t, dsn) })

	ctx, cancel := context.WithTimeout(context.Background(), connectTimeout)
	defer cancel()

	db, err := store.Open(ctx, dsn, 5, connectTimeout, true)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	t.Cleanup(db.Close)
	return db
}

// ciphertext is a stand-in for what the dispatcher's AES-GCM actually hands
// the store: arbitrary bytes including NULs and invalid UTF-8. The store must
// round-trip them byte-for-byte without ever looking inside.
func ciphertext(tag byte) []byte {
	return []byte{0x00, 0xff, 0x80, tag, 0x00, 0x7f, 0xfe}
}

func webhookInput(name string) store.WebhookInput {
	return store.WebhookInput{
		Name:      name,
		URL:       "https://hooks.example.test/services/" + name,
		Events:    []string{store.WebhookEventIncidentCreated, store.WebhookEventIncidentResolved},
		SecretEnc: ciphertext(0x01),
		Enabled:   true,
	}
}

// TestWebhookLifecycle is the whole CRUD: create -> get -> list -> update ->
// delete, with the delete asserted through an independent read.
func TestWebhookLifecycle(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()

	created, err := db.CreateWebhook(ctx, webhookInput("ops-slack"))
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	if created.ID == "" {
		t.Fatal("CreateWebhook: ID is empty, want a minted UUID")
	}
	if created.Name != "ops-slack" || created.URL != "https://hooks.example.test/services/ops-slack" {
		t.Errorf("CreateWebhook: got %+v, want the input's fields back", created)
	}
	if len(created.Events) != 2 ||
		created.Events[0] != store.WebhookEventIncidentCreated ||
		created.Events[1] != store.WebhookEventIncidentResolved {
		t.Errorf("CreateWebhook: Events = %v, want the two in order", created.Events)
	}
	if !bytes.Equal(created.SecretEnc, ciphertext(0x01)) {
		t.Errorf("CreateWebhook: SecretEnc = %v, want the exact bytes back", created.SecretEnc)
	}
	if !created.Enabled {
		t.Error("CreateWebhook: Enabled = false, want true")
	}
	if created.LastStatus != "" || created.LastAttempt != nil || created.Failures != 0 {
		t.Errorf("CreateWebhook: delivery outcome = (%q, %v, %d), want the untried zero values",
			created.LastStatus, created.LastAttempt, created.Failures)
	}
	if created.CreatedAt.IsZero() {
		t.Error("CreateWebhook: CreatedAt is zero, want the column default")
	}

	got, err := db.GetWebhook(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetWebhook: %v", err)
	}
	if got.ID != created.ID || got.Name != created.Name {
		t.Errorf("GetWebhook = %+v, want %+v", got, created)
	}

	hooks, err := db.ListWebhooks(ctx)
	if err != nil {
		t.Fatalf("ListWebhooks: %v", err)
	}
	if len(hooks) != 1 || hooks[0].ID != created.ID {
		t.Fatalf("ListWebhooks = %+v, want the one endpoint", hooks)
	}

	in := webhookInput("ops-slack")
	in.URL = "https://hooks.example.test/v2/ops-slack"
	in.Events = []string{store.WebhookEventIncidentReopened}
	in.SecretEnc = ciphertext(0x02)
	in.Enabled = false
	updated, err := db.UpdateWebhook(ctx, created.ID, in)
	if err != nil {
		t.Fatalf("UpdateWebhook: %v", err)
	}
	if updated.URL != in.URL || updated.Enabled {
		t.Errorf("UpdateWebhook: got %+v, want the new url and enabled=false", updated)
	}
	if len(updated.Events) != 1 || updated.Events[0] != store.WebhookEventIncidentReopened {
		t.Errorf("UpdateWebhook: Events = %v, want the replaced single event", updated.Events)
	}
	if !bytes.Equal(updated.SecretEnc, ciphertext(0x02)) {
		t.Errorf("UpdateWebhook: SecretEnc = %v, want the rotated bytes", updated.SecretEnc)
	}

	if err := db.DeleteWebhook(ctx, created.ID); err != nil {
		t.Fatalf("DeleteWebhook: %v", err)
	}
	if _, err := db.GetWebhook(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetWebhook after the delete = %v, want ErrNotFound", err)
	}
	if err := db.DeleteWebhook(ctx, created.ID); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("second DeleteWebhook = %v, want ErrNotFound", err)
	}
}

// TestWebhookSecretRoundTripsByteForByte is the layering claim against real BYTEA.
func TestWebhookSecretRoundTripsByteForByte(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()

	secret := make([]byte, 256)
	for i := range secret {
		secret[i] = byte(i)
	}
	in := webhookInput("byte-fidelity")
	in.SecretEnc = secret

	created, err := db.CreateWebhook(ctx, in)
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}
	got, err := db.GetWebhook(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetWebhook: %v", err)
	}
	if !bytes.Equal(got.SecretEnc, secret) {
		t.Fatalf("SecretEnc round trip lost bytes: got %d bytes, want the 256 written", len(got.SecretEnc))
	}
}

// TestCreateWebhookDuplicateNameIsAlreadyExists pins the UNIQUE(name)
// constraint's Go answer: the edge needs a 409, not a 500.
func TestCreateWebhookDuplicateNameIsAlreadyExists(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()

	if _, err := db.CreateWebhook(ctx, webhookInput("ops-slack")); err != nil {
		t.Fatalf("first CreateWebhook: %v", err)
	}
	if _, err := db.CreateWebhook(ctx, webhookInput("ops-slack")); !errors.Is(err, store.ErrAlreadyExists) {
		t.Errorf("second CreateWebhook(same name) = %v, want ErrAlreadyExists", err)
	}

	hooks, err := db.ListWebhooks(ctx)
	if err != nil {
		t.Fatalf("ListWebhooks: %v", err)
	}
	if len(hooks) != 1 {
		t.Errorf("the rejected create left %d endpoints, want 1", len(hooks))
	}
}

// TestUpdateWebhookDeliveryLeavesConfigurationAlone is the split the two write paths exist to keep;
// in particular an operator fixing a URL typo must not reset the endpoint's failure history.
func TestUpdateWebhookDeliveryLeavesConfigurationAlone(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()

	created, err := db.CreateWebhook(ctx, webhookInput("ops-slack"))
	if err != nil {
		t.Fatalf("CreateWebhook: %v", err)
	}

	/* THREE failed deliveries, recorded independently — the shape that used to lose updates. Each
	   call increments whatever the ROW holds; the dispatcher no longer passes a count, so two
	   overlapping deliveries can no longer write the same enqueue-time snapshot back over each
	   other. */
	attempt := time.Now().UTC().Truncate(time.Microsecond)
	for i := range 3 {
		if err = db.UpdateWebhookDelivery(ctx, created.ID, "502 Bad Gateway", attempt, false); err != nil {
			t.Fatalf("UpdateWebhookDelivery %d: %v", i, err)
		}
	}

	got, err := db.GetWebhook(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetWebhook: %v", err)
	}
	if got.LastStatus != "502 Bad Gateway" || got.Failures != 3 {
		t.Errorf("delivery outcome = (%q, %d), want (\"502 Bad Gateway\", 3)", got.LastStatus, got.Failures)
	}

	if got.LastAttempt == nil || !got.LastAttempt.Equal(attempt) {
		t.Errorf("LastAttempt = %v, want %v", got.LastAttempt, attempt)
	}
	// The dispatcher's write did not touch configuration.
	if got.Name != created.Name || got.URL != created.URL || !bytes.Equal(got.SecretEnc, created.SecretEnc) {
		t.Errorf("UpdateWebhookDelivery changed configuration: %+v vs %+v", got, created)
	}

	// And an operator's edit does not reset the failure history.
	in := webhookInput("ops-slack")
	in.URL = "https://hooks.example.test/fixed"
	updated, err := db.UpdateWebhook(ctx, created.ID, in)
	if err != nil {
		t.Fatalf("UpdateWebhook: %v", err)
	}
	if updated.Failures != 3 || updated.LastStatus != "502 Bad Gateway" {
		t.Errorf("UpdateWebhook reset the delivery history: failures=%d status=%q, want 3 / \"502 Bad Gateway\"",
			updated.Failures, updated.LastStatus)
	}
	if updated.LastAttempt == nil || !updated.LastAttempt.Equal(attempt) {
		t.Errorf("UpdateWebhook cleared LastAttempt: %v, want %v", updated.LastAttempt, attempt)
	}

	// A success then zeroes the streak.
	ok := attempt.Add(time.Minute)
	if err = db.UpdateWebhookDelivery(ctx, created.ID, "200 OK", ok, true); err != nil {
		t.Fatalf("UpdateWebhookDelivery(ok): %v", err)
	}
	got, err = db.GetWebhook(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetWebhook: %v", err)
	}
	if got.Failures != 0 || got.LastStatus != "200 OK" {
		t.Errorf("after a success: failures=%d status=%q, want 0 / \"200 OK\"", got.Failures, got.LastStatus)
	}

	/* And the count resumes FROM THE ROW rather than from anything a caller computed: one failure
	   after the reset is 1, not the 3 a stale enqueue-time snapshot would have written back. */
	if err := db.UpdateWebhookDelivery(ctx, created.ID, "502 Bad Gateway", ok, false); err != nil {
		t.Fatalf("UpdateWebhookDelivery(after reset): %v", err)
	}
	if after, gerr := db.GetWebhook(ctx, created.ID); gerr != nil || after.Failures != 1 {
		t.Errorf("failures after reset+1 = %d (err %v), want 1", after.Failures, gerr)
	}
}

// TestWebhookInvalidInputNeverReachesTheDatabase asserts validation runs
// before the INSERT: a rejected input leaves no row.
func TestWebhookInvalidInputNeverReachesTheDatabase(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()

	bad := webhookInput("ops-slack")
	bad.URL = "file:///etc/passwd"
	if _, err := db.CreateWebhook(ctx, bad); err == nil {
		t.Fatal("CreateWebhook(file:// url) succeeded, want a validation error")
	}

	// alert.acknowledged, not alert.fired.
	worse := webhookInput("ops-slack")
	worse.Events = []string{"alert.acknowledged"}
	if _, err := db.CreateWebhook(ctx, worse); err == nil {
		t.Fatal("CreateWebhook(alert.acknowledged) succeeded, want the closed event set to reject it")
	}

	hooks, err := db.ListWebhooks(ctx)
	if err != nil {
		t.Fatalf("ListWebhooks: %v", err)
	}
	if len(hooks) != 0 {
		t.Errorf("rejected creates left %d endpoints behind", len(hooks))
	}
}

func TestWebhookFormatAndChatIDRoundTrip(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()

	plain, err := db.CreateWebhook(ctx, webhookInput("legacy-receiver"))
	if err != nil {
		t.Fatalf("CreateWebhook(no format): %v", err)
	}
	if plain.Format != store.WebhookFormatGeneric || plain.ChatID != "" {
		t.Errorf("an input without a format stored (%q, %q), want (generic, \"\")", plain.Format, plain.ChatID)
	}

	in := webhookInput("ops-telegram")
	in.Format = store.WebhookFormatTelegram
	in.URL = "https://api.telegram.example.com/bot123:abc/sendMessage"
	in.ChatID = "-1001234567890"
	created, err := db.CreateWebhook(ctx, in)
	if err != nil {
		t.Fatalf("CreateWebhook(telegram): %v", err)
	}
	got, err := db.GetWebhook(ctx, created.ID)
	if err != nil {
		t.Fatalf("GetWebhook: %v", err)
	}
	if got.Format != store.WebhookFormatTelegram || got.ChatID != "-1001234567890" {
		t.Errorf("GetWebhook = (%q, %q), want the telegram format and chat id back", got.Format, got.ChatID)
	}

	in.Format = store.WebhookFormatSlack
	in.URL = "https://hooks.example.test/services/T0/B0/x"
	in.ChatID = ""
	updated, err := db.UpdateWebhook(ctx, created.ID, in)
	if err != nil {
		t.Fatalf("UpdateWebhook(slack): %v", err)
	}
	if updated.Format != store.WebhookFormatSlack || updated.ChatID != "" {
		t.Errorf("UpdateWebhook = (%q, %q), want slack with the chat id cleared", updated.Format, updated.ChatID)
	}

	hooks, err := db.ListWebhooks(ctx)
	if err != nil {
		t.Fatalf("ListWebhooks: %v", err)
	}
	formats := map[string]string{}
	for _, h := range hooks {
		formats[h.Name] = h.Format
	}
	if formats["legacy-receiver"] != store.WebhookFormatGeneric || formats["ops-telegram"] != store.WebhookFormatSlack {
		t.Errorf("ListWebhooks formats = %v", formats)
	}
}

// Migration 00020 runs against a table that already holds endpoints: each must come out as generic
// with no chat id, so its deliveries keep today's body, and the Down must give back the 00019 table
// with the rows intact.
func TestMigration00020DefaultsExistingEndpointsToGeneric(t *testing.T) {
	dsn := testDSN(t)
	dropSchema(t, dsn)
	t.Cleanup(func() { dropSchema(t, dsn) })
	ctx, cancel := context.WithTimeout(context.Background(), 4*connectTimeout)
	defer cancel()

	sqlDB, err := sql.Open("pgx", dsn)
	if err != nil {
		t.Fatalf("open: %v", err)
	}
	defer func() { _ = sqlDB.Close() }()
	provider, err := goose.NewProvider(goose.DialectPostgres, sqlDB, os.DirFS("migrations"))
	if err != nil {
		t.Fatalf("goose provider: %v", err)
	}
	if _, err = provider.UpTo(ctx, 19); err != nil {
		t.Fatalf("migrate to 00019: %v", err)
	}
	const id = "6c1f7f1e-8c1a-4b55-9a51-0d3c9e1f2a77"
	if _, err = sqlDB.ExecContext(ctx, `INSERT INTO webhooks (id, name, url, events, secret_enc)
		VALUES ($1, 'pre-upgrade', 'https://hooks.example.test/pre', '{incident.created}', '\x01'::bytea)`, id); err != nil {
		t.Fatalf("seed a 2.x endpoint: %v", err)
	}

	if _, err = provider.UpTo(ctx, 20); err != nil {
		t.Fatalf("migrate to 00020: %v", err)
	}
	db, err := store.Open(ctx, dsn, 2, connectTimeout, false)
	if err != nil {
		t.Fatalf("Open: %v", err)
	}
	got, err := db.GetWebhook(ctx, id)
	db.Close()
	if err != nil {
		t.Fatalf("GetWebhook after 00020: %v", err)
	}
	if got.Format != store.WebhookFormatGeneric || got.ChatID != "" {
		t.Errorf("a pre-upgrade endpoint migrated to (%q, %q), want (generic, \"\")", got.Format, got.ChatID)
	}

	if _, err := provider.DownTo(ctx, 19); err != nil {
		t.Fatalf("roll back 00020: %v", err)
	}
	var cols int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM information_schema.columns
		WHERE table_name = 'webhooks' AND column_name IN ('format', 'chat_id')`).Scan(&cols); err != nil {
		t.Fatalf("read columns: %v", err)
	}
	if cols != 0 {
		t.Errorf("after the Down %d of the new columns remain, want 0", cols)
	}
	var rows int
	if err := sqlDB.QueryRowContext(ctx, `SELECT count(*) FROM webhooks WHERE id = $1`, id).Scan(&rows); err != nil {
		t.Fatalf("count rows: %v", err)
	}
	if rows != 1 {
		t.Errorf("the Down lost the endpoint: %d rows, want 1", rows)
	}
	if _, err := provider.UpTo(ctx, 20); err != nil {
		t.Errorf("re-applying 00020 after its Down: %v", err)
	}
}

// TestListWebhooksEmptyIsAnEmptySlice pins the nil-vs-empty distinction the
// API layer serializes: an unconfigured console must render [], not null.
func TestListWebhooksEmptyIsAnEmptySlice(t *testing.T) {
	db := newWebhooksDB(t)

	hooks, err := db.ListWebhooks(context.Background())
	if err != nil {
		t.Fatalf("ListWebhooks: %v", err)
	}
	if hooks == nil {
		t.Fatal("ListWebhooks returned nil on an empty table, want an empty slice")
	}
	if len(hooks) != 0 {
		t.Errorf("ListWebhooks returned %d endpoints on an empty table", len(hooks))
	}
}

// TestGetWebhookUnknownIDIsNotFound is the seam's miss contract.
func TestGetWebhookUnknownIDIsNotFound(t *testing.T) {
	db := newWebhooksDB(t)
	ctx := context.Background()
	id := uuid.NewString()

	if _, err := db.GetWebhook(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("GetWebhook(unknown) = %v, want ErrNotFound", err)
	}
	if err := db.DeleteWebhook(ctx, id); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("DeleteWebhook(unknown) = %v, want ErrNotFound", err)
	}
	if _, err := db.UpdateWebhook(ctx, id, webhookInput("ops-slack")); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UpdateWebhook(unknown) = %v, want ErrNotFound", err)
	}
	if err := db.UpdateWebhookDelivery(ctx, id, "200", time.Now(), true); !errors.Is(err, store.ErrNotFound) {
		t.Errorf("UpdateWebhookDelivery(unknown) = %v, want ErrNotFound", err)
	}
}

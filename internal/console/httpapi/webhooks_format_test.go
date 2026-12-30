package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/google/uuid"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

const telegramWebhookBody = `{"name":"ops-telegram","url":"https://api.telegram.example.com/bot123:abc/sendMessage",` +
	`"events":["alert.fired"],"format":"telegram","chatId":"-1001234567890","secret":"` + testWebhookSecret + `"}`

func decodeWebhook(t *testing.T, body []byte) webhookResponse {
	t.Helper()
	var got webhookResponse
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatalf("decode %s: %v", body, err)
	}
	return got
}

func TestWebhookFormatAndChatIDRoundTripThroughTheAPI(t *testing.T) {
	st := newFakeWebhookStore()
	s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}})

	w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(telegramWebhookBody), mutateWithCSRF)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST telegram = %d: %s", w.Code, w.Body)
	}
	created := decodeWebhook(t, w.Body.Bytes())
	if created.Format != store.WebhookFormatTelegram || created.ChatID != "-1001234567890" {
		t.Errorf("created = (%q, %q), want the telegram format and chat id", created.Format, created.ChatID)
	}
	if stored := st.get(t, created.ID); stored.Format != store.WebhookFormatTelegram || stored.ChatID != "-1001234567890" {
		t.Errorf("stored = (%q, %q), want what was posted", stored.Format, stored.ChatID)
	}

	w = doRequest(t, s, http.MethodGet, "/api/v1/webhooks/"+created.ID, nil, nil)
	if got := decodeWebhook(t, w.Body.Bytes()); got.Format != store.WebhookFormatTelegram || got.ChatID != "-1001234567890" {
		t.Errorf("GET = (%q, %q)", got.Format, got.ChatID)
	}

	// A full replace: switching to slack sends no chatId, and the stored one goes with the format.
	slack := `{"name":"ops-telegram","url":"https://hooks.example.test/services/T0/B0/x",` +
		`"events":["alert.fired"],"format":"slack"}`
	w = doRequest(t, s, http.MethodPut, "/api/v1/webhooks/"+created.ID, strings.NewReader(slack), mutateWithCSRF)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT slack = %d: %s", w.Code, w.Body)
	}
	if got := decodeWebhook(t, w.Body.Bytes()); got.Format != store.WebhookFormatSlack || got.ChatID != "" {
		t.Errorf("PUT = (%q, %q), want slack with no chat id", got.Format, got.ChatID)
	}

	w = doRequest(t, s, http.MethodGet, "/api/v1/webhooks", nil, nil)
	if !strings.Contains(w.Body.String(), `"format":"slack"`) || !strings.Contains(w.Body.String(), `"chatId":""`) {
		t.Errorf("list = %s, want format and chatId on every row", w.Body)
	}
}

// A 2.x client sends no format; its endpoint is generic, which is the body it was written against.
func TestWebhookWithoutAFormatIsGeneric(t *testing.T) {
	st := newFakeWebhookStore()
	s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}})
	w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(validWebhookBody), mutateWithCSRF)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST = %d: %s", w.Code, w.Body)
	}
	if got := decodeWebhook(t, w.Body.Bytes()); got.Format != store.WebhookFormatGeneric || got.ChatID != "" {
		t.Errorf("created = (%q, %q), want (generic, \"\")", got.Format, got.ChatID)
	}
}

func TestWebhookFormatValidationIs422NamingTheField(t *testing.T) {
	base := func(extra string) string {
		return `{"name":"n","url":"https://hooks.example.test/x","events":["incident.created"],"secret":"s"` + extra + `}`
	}
	tg := func(url, chatID string) string {
		return `{"name":"n","url":"` + url + `","events":["incident.created"],"secret":"s","format":"telegram","chatId":"` + chatID + `"}`
	}
	for _, c := range []struct{ name, body, phrase string }{
		{"unknown format", base(`,"format":"teams"`), "format"},
		{"format of the wrong type", base(`,"format":1`), "webhook"},
		{"telegram without a chat id", tg("https://api.telegram.example.com/bot1:x/sendMessage", ""), "chatId"},
		{"telegram with a malformed chat id", tg("https://api.telegram.example.com/bot1:x/sendMessage", "ops room"), "chatId"},
		{"telegram url without sendMessage", tg("https://api.telegram.example.com/bot1:x", "42"), "url"},
		{"chat id on a slack endpoint", base(`,"format":"slack","chatId":"42"`), "chatId"},
	} {
		t.Run(c.name, func(t *testing.T) {
			st := newFakeWebhookStore()
			s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}})
			w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(c.body), mutateWithCSRF)
			if w.Code != http.StatusUnprocessableEntity && w.Code != http.StatusBadRequest {
				t.Fatalf("POST = %d, want a refusal: %s", w.Code, w.Body)
			}
			if !strings.Contains(w.Body.String(), c.phrase) {
				t.Errorf("detail = %s, want it to name %q", w.Body, c.phrase)
			}
			if len(st.hooks) != 0 {
				t.Error("a refused endpoint was stored")
			}
		})
	}
}

// format is a closed enum and goes into the audit row; chatId names a chat and stays out, like the
// url.
func TestWebhookAuditRecordsTheFormatButNotTheChatID(t *testing.T) {
	fs := &fakeAuditStore{}
	st := newFakeWebhookStore()
	s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}, Audit: fs})
	w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(telegramWebhookBody), mutateWithCSRF)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST = %d: %s", w.Code, w.Body)
	}
	detail := string(waitForOneAuditEntry(t, fs)[0].Detail)
	if !strings.Contains(detail, `"format":"telegram"`) {
		t.Errorf("audit detail = %s, want the format", detail)
	}
	for _, banned := range []string{"chatId", "-1001234567890", "bot123", "secret"} {
		if strings.Contains(detail, banned) {
			t.Errorf("audit detail = %s, must not carry %q", detail, banned)
		}
	}
}

func TestExportAndImportCarryTheFormat(t *testing.T) {
	fx := newExportServer(t, "admin")
	ctx := context.Background()
	seeded, err := fx.webhooks.CreateWebhook(ctx, store.WebhookInput{
		Name: "ops-telegram", URL: "https://api.telegram.example.com/bot1:x/sendMessage",
		Events: []string{store.WebhookEventAlertFired}, SecretEnc: []byte("SEALED(x)"), Enabled: true,
		Format: store.WebhookFormatTelegram, ChatID: "@ops_alerts",
	})
	if err != nil {
		t.Fatalf("seed: %v", err)
	}
	bundle := doExport(t, &fx)
	if len(bundle.Webhooks) != 1 || bundle.Webhooks[0].Format != store.WebhookFormatTelegram ||
		bundle.Webhooks[0].ChatID != "@ops_alerts" {
		t.Fatalf("exported webhooks = %+v, want the format and chat id", bundle.Webhooks)
	}

	// The same bundle back is a no-op.
	code, res := doImport(t, &fx, importRequest{Bundle: &bundle})
	if code != http.StatusOK || res.Webhooks.Unchanged != 1 {
		t.Fatalf("re-import = %d, %+v, want one unchanged", code, res.Webhooks)
	}

	// A changed chat id alone is a change.
	bundle.Webhooks[0].ChatID = "-42"
	code, res = doImport(t, &fx, importRequest{Bundle: &bundle})
	if code != http.StatusOK || res.Webhooks.Updated != 1 {
		t.Fatalf("chat id import = %d, %+v, want one update", code, res.Webhooks)
	}
	if got, _ := fx.webhooks.GetWebhook(ctx, seeded.ID); got.ChatID != "-42" {
		t.Errorf("chat id after import = %q", got.ChatID)
	}

	// A bundle exported before 3.0.0 has no format key: its endpoints were generic, and the import
	// says so.
	old := exportBundle{Version: exportBundleVersion, Webhooks: []exportWebhook{{
		ID: uuid.NewString(), Name: "ops-telegram", URL: "https://hooks.example.test/plain",
		Events: []string{store.WebhookEventAlertFired}, Enabled: true, HasSecret: true,
	}}}
	code, res = doImport(t, &fx, importRequest{Bundle: &old})
	if code != http.StatusOK || res.Webhooks.Updated != 1 {
		t.Fatalf("2.x bundle import = %d, %+v, want one update", code, res.Webhooks)
	}
	if got, _ := fx.webhooks.GetWebhook(ctx, seeded.ID); got.Format != store.WebhookFormatGeneric || got.ChatID != "" {
		t.Errorf("after a 2.x bundle = (%q, %q), want (generic, \"\")", got.Format, got.ChatID)
	}
}

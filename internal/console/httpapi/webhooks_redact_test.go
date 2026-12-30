package httpapi

import (
	"context"
	"encoding/json"
	"net/http"
	"strings"
	"testing"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// The bot token and the Slack hook path are the whole credential of those endpoints.
const (
	telegramTokenURL = "https://api.telegram.example.com/bot123456789:AAH-probe-token-not-real/sendMessage"
	slackHookURL     = "https://hooks.slack.example.com/services/T000/B000/XXXXsecretXXXX"
	tokenFragment    = "AAH-probe-token-not-real"
	slackFragment    = "XXXXsecretXXXX"
)

func TestWebhookCredentialURLIsRedactedAndARedactedPutKeepsIt(t *testing.T) {
	st := newFakeWebhookStore()
	s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}})

	body := `{"name":"ops-telegram","url":"` + telegramTokenURL + `","events":["alert.fired"],` +
		`"format":"telegram","chatId":"-1001234567890","secret":"` + testWebhookSecret + `"}`
	w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(body), mutateWithCSRF)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST telegram = %d: %s", w.Code, w.Body)
	}
	created := decodeWebhook(t, w.Body.Bytes())
	const shown = "https://api.telegram.example.com/…"
	if created.URL != shown {
		t.Errorf("created url = %q, want %q", created.URL, shown)
	}
	for _, path := range []string{"/api/v1/webhooks", "/api/v1/webhooks/" + created.ID} {
		w = doRequest(t, s, http.MethodGet, path, nil, nil)
		if strings.Contains(w.Body.String(), tokenFragment) || !strings.Contains(w.Body.String(), shown) {
			t.Errorf("GET %s = %s, want the redacted url and no token", path, w.Body)
		}
	}

	// What the form shows goes back unchanged: the stored token stays.
	put := `{"name":"ops-telegram","url":"` + shown + `","events":["alert.fired","alert.resolved"],` +
		`"format":"telegram","chatId":"-1001234567890"}`
	w = doRequest(t, s, http.MethodPut, "/api/v1/webhooks/"+created.ID, strings.NewReader(put), mutateWithCSRF)
	if w.Code != http.StatusOK {
		t.Fatalf("PUT redacted = %d: %s", w.Code, w.Body)
	}
	if got := st.get(t, created.ID); got.URL != telegramTokenURL || len(got.Events) != 2 {
		t.Errorf("after a redacted PUT: url %q events %v, want the stored url and the new events", got.URL, got.Events)
	}

	// With a new secret too: the URL is still kept.
	put = `{"name":"ops-telegram","url":"` + shown + `","events":["alert.fired"],` +
		`"format":"telegram","chatId":"-1001234567890","secret":"rotated"}`
	w = doRequest(t, s, http.MethodPut, "/api/v1/webhooks/"+created.ID, strings.NewReader(put), mutateWithCSRF)
	if w.Code != http.StatusOK || st.get(t, created.ID).URL != telegramTokenURL {
		t.Errorf("PUT redacted with a secret = %d, url %q", w.Code, st.get(t, created.ID).URL)
	}

	// A new full URL replaces it.
	const replaced = "https://api.telegram.example.com/bot42:other/sendMessage"
	put = `{"name":"ops-telegram","url":"` + replaced + `","events":["alert.fired"],` +
		`"format":"telegram","chatId":"-1001234567890"}`
	w = doRequest(t, s, http.MethodPut, "/api/v1/webhooks/"+created.ID, strings.NewReader(put), mutateWithCSRF)
	if w.Code != http.StatusOK || st.get(t, created.ID).URL != replaced {
		t.Errorf("PUT full = %d, url %q", w.Code, st.get(t, created.ID).URL)
	}

	// A redacted form of another host matches nothing stored: refused, naming the url.
	put = `{"name":"ops-telegram","url":"https://elsewhere.example.com/…","events":["alert.fired"],` +
		`"format":"slack"}`
	w = doRequest(t, s, http.MethodPut, "/api/v1/webhooks/"+created.ID, strings.NewReader(put), mutateWithCSRF)
	if w.Code != http.StatusUnprocessableEntity || !strings.Contains(w.Body.String(), "url") {
		t.Errorf("PUT foreign redacted = %d: %s, want 422 naming the url", w.Code, w.Body)
	}
	if st.get(t, created.ID).URL != replaced {
		t.Errorf("a refused PUT changed the url to %q", st.get(t, created.ID).URL)
	}
}

func TestWebhookRedactedURLCannotCreateAnEndpoint(t *testing.T) {
	st := newFakeWebhookStore()
	s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}})
	body := `{"name":"ops-slack","url":"https://hooks.slack.example.com/…","events":["alert.fired"],` +
		`"format":"slack","secret":"` + testWebhookSecret + `"}`
	w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(body), mutateWithCSRF)
	if w.Code != http.StatusUnprocessableEntity {
		t.Fatalf("POST redacted = %d: %s, want 422", w.Code, w.Body)
	}
}

// A generic or Alertmanager URL can carry a token too: it is shown masked like the others.
func TestWebhookGenericURLIsMaskedAndKept(t *testing.T) {
	st := newFakeWebhookStore()
	s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}})
	const stored = "https://am.example.com/api/v2/alerts?token=generic-secret"
	body := `{"name":"am","url":"` + stored + `","events":["alert.fired"],"format":"alertmanager","secret":"` +
		testWebhookSecret + `"}`
	w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(body), mutateWithCSRF)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST = %d: %s", w.Code, w.Body)
	}
	created := decodeWebhook(t, w.Body.Bytes())
	if created.URL != "https://am.example.com/…" || strings.Contains(w.Body.String(), "generic-secret") {
		t.Errorf("created = %s, want the masked url", w.Body)
	}
	put := `{"name":"am","url":"https://am.example.com/…","events":["alert.fired"],"format":"alertmanager"}`
	w = doRequest(t, s, http.MethodPut, "/api/v1/webhooks/"+created.ID, strings.NewReader(put), mutateWithCSRF)
	if w.Code != http.StatusOK || st.get(t, created.ID).URL != stored {
		t.Errorf("PUT shown form = %d, stored url %q, want %q kept", w.Code, st.get(t, created.ID).URL, stored)
	}
}

// Switching an endpoint's format while keeping the shown URL keeps the stored credential and still
// does not show it: the format is no longer what decides the masking.
func TestWebhookFormatSwitchDoesNotRevealTheStoredURL(t *testing.T) {
	st := newFakeWebhookStore()
	s := newM5TestServer(t, "admin", Deps{Webhooks: st, WebhookSealer: &fakeSealer{}})
	body := `{"name":"ops-slack","url":"` + slackHookURL + `","events":["alert.fired"],"format":"slack","secret":"` +
		testWebhookSecret + `"}`
	w := doRequest(t, s, http.MethodPost, "/api/v1/webhooks", strings.NewReader(body), mutateWithCSRF)
	if w.Code != http.StatusCreated {
		t.Fatalf("POST = %d: %s", w.Code, w.Body)
	}
	created := decodeWebhook(t, w.Body.Bytes())
	for _, format := range []string{"generic", "alertmanager"} {
		put := `{"name":"ops-slack","url":"` + created.URL + `","events":["alert.fired"],"format":"` + format + `"}`
		w = doRequest(t, s, http.MethodPut, "/api/v1/webhooks/"+created.ID, strings.NewReader(put), mutateWithCSRF)
		if w.Code != http.StatusOK {
			t.Fatalf("PUT %s = %d: %s", format, w.Code, w.Body)
		}
		if st.get(t, created.ID).URL != slackHookURL {
			t.Errorf("%s: stored url %q, want the Slack url kept", format, st.get(t, created.ID).URL)
		}
		for _, path := range []string{"/api/v1/webhooks", "/api/v1/webhooks/" + created.ID} {
			w = doRequest(t, s, http.MethodGet, path, nil, nil)
			if strings.Contains(w.Body.String(), slackFragment) {
				t.Errorf("%s: GET %s revealed the stored url: %s", format, path, w.Body)
			}
		}
	}
	fx := newExportServer(t, "admin")
	if _, err := fx.webhooks.CreateWebhook(context.Background(), store.WebhookInput{
		Name: "switched", URL: slackHookURL, Events: []string{store.WebhookEventAlertFired},
		SecretEnc: []byte("SEALED(x)"), Enabled: true, Format: store.WebhookFormatGeneric,
	}); err != nil {
		t.Fatal(err)
	}
	if w := doRequest(t, fx.server, http.MethodGet, "/api/v1/export", nil, nil); strings.Contains(w.Body.String(), slackFragment) {
		t.Errorf("the bundle of a generic endpoint carries its path: %s", w.Body)
	}
}

func TestExportCarriesNoChatCredentialAndItsImportKeepsTheStoredURL(t *testing.T) {
	fx := newExportServer(t, "admin")
	ctx := context.Background()
	seed := []store.WebhookInput{
		{
			Name: "ops-telegram", URL: telegramTokenURL, Events: []string{store.WebhookEventAlertFired},
			SecretEnc: []byte("SEALED(x)"), Enabled: true, Format: store.WebhookFormatTelegram, ChatID: "@ops_alerts",
		},
		{
			Name: "ops-slack", URL: slackHookURL, Events: []string{store.WebhookEventAlertFired},
			SecretEnc: []byte("SEALED(y)"), Enabled: true, Format: store.WebhookFormatSlack,
		},
	}
	for i := range seed {
		if _, err := fx.webhooks.CreateWebhook(ctx, seed[i]); err != nil {
			t.Fatalf("seed: %v", err)
		}
	}

	w := doRequest(t, fx.server, http.MethodGet, "/api/v1/export", nil, nil)
	if w.Code != http.StatusOK {
		t.Fatalf("export = %d", w.Code)
	}
	for _, secret := range []string{tokenFragment, slackFragment} {
		if strings.Contains(w.Body.String(), secret) {
			t.Errorf("the bundle carries %q: %s", secret, w.Body)
		}
	}
	var bundle exportBundle
	if err := json.Unmarshal(w.Body.Bytes(), &bundle); err != nil {
		t.Fatal(err)
	}

	// The same bundle back changes nothing: the stored URLs stay.
	code, res := doImport(t, &fx, importRequest{Bundle: &bundle})
	if code != http.StatusOK || res.Webhooks.Unchanged != 2 || res.Webhooks.Updated != 0 {
		t.Fatalf("re-import = %d, %+v, want two unchanged", code, res.Webhooks)
	}
	// A changed field beside the redacted URL updates that field and keeps the URL.
	for i := range bundle.Webhooks {
		bundle.Webhooks[i].Enabled = false
	}
	code, res = doImport(t, &fx, importRequest{Bundle: &bundle})
	if code != http.StatusOK || res.Webhooks.Updated != 2 {
		t.Fatalf("import = %d, %+v, want two updates", code, res.Webhooks)
	}
	hooks, _ := fx.webhooks.ListWebhooks(ctx)
	for _, h := range hooks {
		if want := map[string]string{"ops-telegram": telegramTokenURL, "ops-slack": slackHookURL}[h.Name]; h.URL != want || h.Enabled {
			t.Errorf("%s after import: url %q enabled %v, want %q and disabled", h.Name, h.URL, h.Enabled, want)
		}
	}
}

func TestWebhookURLForDisplay(t *testing.T) {
	for raw, want := range map[string]string{
		telegramTokenURL:                       "https://api.telegram.example.com/…",
		slackHookURL:                           "https://hooks.slack.example.com/…",
		"https://hooks.slack.example.com":      "https://hooks.slack.example.com",
		"https://am.example.com/api/v2/alerts": "https://am.example.com/…",
		"https://h.example.com:8443/?token=x":  "https://h.example.com:8443/…",
	} {
		if got := store.WebhookURLForDisplay(raw); got != want {
			t.Errorf("WebhookURLForDisplay(%q) = %q, want %q", raw, got, want)
		}
	}
}

package webhooks

import (
	"context"
	"crypto/hmac"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"maps"
	"net/http"
	"strings"
	"testing"
	"time"
	"unicode/utf8"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// jsonEscapedGT is how json.Marshal writes '>' (its HTML escaping), which is part of the 2.x bytes.
const jsonEscapedGT = `\` + "u003e"

// fixedNow is the dispatcher clock in the golden tests: `at` and `sentAt` come from it.
var fixedNow = time.Date(2026, 8, 8, 13, 0, 0, 0, time.UTC)

// The generic bodies as 2.x delivered them, byte for byte. Written out rather than produced by
// Payload and AlertPayload, so a change to either type fails here instead of moving the golden
// along with it.
const (
	goldenIncidentBody = `{"event":"incident.created","incident":{"id":"3f1a0d1e-0000-4000-8000-000000000001",` +
		`"title":"loss spike between racks","scope":"node-a","status":"open","fromAt":"2026-08-08T12:00:00Z",` +
		`"toAt":"2026-08-08T12:30:00Z","createdBy":"dmitrii"},"at":"2026-08-08T13:00:00Z"}`
	goldenAlertBody = `{"event":"alert.fired","sentAt":"2026-08-08T13:00:00Z","alert":{` +
		`"ruleId":"9c5a1d20-0000-4000-8000-0000000000ab","ruleName":"PairLossHigh","severity":"critical",` +
		`"expr":"kconmon_ng_pair_loss_ratio ` + jsonEscapedGT + ` 0.2",` +
		`"labels":{"alertname":"PairLossHigh","severity":"critical","zone":"a"},` +
		`"annotations":{"summary":"loss between racks"},"firedAt":"2026-08-08T12:00:00Z","resolvedAt":null}}`
)

// An endpoint that predates the format column (Format "" in a double, "generic" once migrated)
// must keep receiving exactly the bytes it received before 3.0.0.
func TestGenericFormatIsTheTwoXBodyByteForByte(t *testing.T) {
	for _, format := range []string{"", store.WebhookFormatGeneric} {
		t.Run("format="+format, func(t *testing.T) {
			incidents := newReceiver(t, http.StatusOK)
			alerts := newReceiver(t, http.StatusOK)
			st := newFakeStore()
			d, _, _ := newTestDispatcher(t, st)
			d.now = func() time.Time { return fixedNow }
			st.setFormat(st.add(t, d, incidents.srv.URL, []string{store.WebhookEventIncidentCreated}, true, 0), format, "")
			st.setFormat(st.add(t, d, alerts.srv.URL, []string{store.WebhookEventAlertFired}, true, 0), format, "")

			d.Notify(context.Background(), store.WebhookEventIncidentCreated, testIncident())
			d.NotifyAlert(context.Background(), store.WebhookEventAlertFired, testAlert())
			st.waitOutcomes(t, 2)

			if got := string(incidents.received()[0].body); got != goldenIncidentBody {
				t.Errorf("incident body changed:\n got %s\nwant %s", got, goldenIncidentBody)
			}
			if got := string(alerts.received()[0].body); got != goldenAlertBody {
				t.Errorf("alert body changed:\n got %s\nwant %s", got, goldenAlertBody)
			}
		})
	}
}

// setFormat gives an endpoint added by add a format and a chat id, the way a 3.0 row carries them.
func (f *fakeStore) setFormat(id, format, chatID string) string {
	f.mu.Lock()
	defer f.mu.Unlock()
	h := f.hooks[id]
	h.Format, h.ChatID = format, chatID
	f.hooks[id] = h
	return id
}

// --- slack, telegram, alertmanager ------------------------------------------

const testConsoleURL = "https://console.example.com"

// render runs one format's renderer the way a delivery does, against an endpoint row.
func render(t *testing.T, consoleURL, format string, n *notification, hook *store.Webhook) []byte {
	t.Helper()
	r, err := newRenderers(consoleLinks{base: consoleURL}).forFormat(format)
	if err != nil {
		t.Fatalf("renderer for %q: %v", format, err)
	}
	body, err := r.render(n, hook)
	if err != nil {
		t.Fatalf("render %s: %v", format, err)
	}
	return body
}

func incidentNote(event string, mutate func(*store.Incident)) *notification {
	inc := testIncident()
	if mutate != nil {
		mutate(&inc)
	}
	return newIncidentNotification(event, &inc, fixedNow)
}

func alertNote(event string, mutate func(*Alert)) *notification {
	a := testAlert()
	if event == store.WebhookEventAlertResolved {
		at := time.Date(2026, 8, 8, 12, 45, 0, 0, time.UTC)
		a.ResolvedAt = &at
	}
	if mutate != nil {
		mutate(&a)
	}
	return newAlertNotification(event, &a, fixedNow)
}

func testNote() *notification {
	return newTestNotification(fixedNow)
}

func decodeObject(t *testing.T, body []byte) map[string]json.RawMessage {
	t.Helper()
	var obj map[string]json.RawMessage
	if err := json.Unmarshal(body, &obj); err != nil {
		t.Fatalf("body is not a JSON object: %v\n%s", err, body)
	}
	return obj
}

func stringField(t *testing.T, obj map[string]json.RawMessage, key string) string {
	t.Helper()
	var s string
	if err := json.Unmarshal(obj[key], &s); err != nil {
		t.Fatalf("%s is not a string: %v", key, err)
	}
	return s
}

var slackHook = store.Webhook{Name: "ops-slack", Format: store.WebhookFormatSlack}

func slackText(t *testing.T, consoleURL string, n *notification) string {
	t.Helper()
	obj := decodeObject(t, render(t, consoleURL, store.WebhookFormatSlack, n, &slackHook))
	assertKeys(t, "slack body", obj, "text")
	return stringField(t, obj, "text")
}

func TestSlackBodyIsOneLineNamingStateObjectAndLink(t *testing.T) {
	got := slackText(t, testConsoleURL, incidentNote(store.WebhookEventIncidentCreated, nil))
	want := "*[INCIDENT OPENED]* loss spike between racks (scope node-a) · " +
		"<https://console.example.com/investigate?incident=3f1a0d1e-0000-4000-8000-000000000001|Open in kconmon-ng>"
	if got != want {
		t.Errorf("text =\n %q\nwant\n %q", got, want)
	}
	if strings.Contains(got, "\n") {
		t.Errorf("text is not one line: %q", got)
	}

	cases := []struct {
		name string
		n    *notification
		want []string
	}{
		{"alert fired", alertNote(store.WebhookEventAlertFired, nil),
			[]string{"*[FIRING]*", "PairLossHigh", "(critical)", "loss between racks",
				"<https://console.example.com/alerting?rule=9c5a1d20-0000-4000-8000-0000000000ab|"}},
		{"alert resolved", alertNote(store.WebhookEventAlertResolved, nil),
			[]string{"*[RESOLVED]*", "PairLossHigh", "(critical)"}},
		{"incident resolved", incidentNote(store.WebhookEventIncidentResolved, nil),
			[]string{"*[INCIDENT RESOLVED]*", "loss spike between racks"}},
		{"incident reopened", incidentNote(store.WebhookEventIncidentReopened, nil),
			[]string{"*[INCIDENT REOPENED]*"}},
		{"test ping", testNote(), []string{"*[TEST]*", "kconmon-ng webhook test", "<https://console.example.com/settings|"}},
		{"alert without a summary names its labels", alertNote(store.WebhookEventAlertFired, func(a *Alert) {
			a.Annotations = map[string]string{}
			a.Labels = map[string]string{"alertname": "PairLossHigh", "severity": "critical",
				"kconmon_ng_rule_id": a.RuleID, "source": "node-a", "destination": "node-b"}
		}), []string{"PairLossHigh (critical): destination=node-b, source=node-a"}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			text := slackText(t, testConsoleURL, tc.n)
			for _, w := range tc.want {
				if !strings.Contains(text, w) {
					t.Errorf("text %q does not contain %q", text, w)
				}
			}
			if strings.Contains(text, "kconmon_ng_rule_id") {
				t.Errorf("text %q carries the console's bookkeeping label", text)
			}
		})
	}
}

// Slack reads <...> as a link or a mention, so an incident title or an annotation could otherwise
// page a whole channel with <!channel> or dress up a link.
func TestSlackEscapesTitlesAndAnnotations(t *testing.T) {
	text := slackText(t, testConsoleURL, incidentNote(store.WebhookEventIncidentCreated, func(inc *store.Incident) {
		inc.Title = "<!channel> rack & <https://evil.example.com|click>"
		inc.Scope = "node-<a>"
	}))
	if strings.Contains(text, "<!channel>") || strings.Contains(text, "evil.example.com|click>") {
		t.Errorf("text carries live Slack markup from the title: %q", text)
	}
	for _, want := range []string{"&lt;!channel&gt;", "rack &amp; &lt;https://evil.example.com|click&gt;", "node-&lt;a&gt;"} {
		if !strings.Contains(text, want) {
			t.Errorf("text %q does not contain the escaped %q", text, want)
		}
	}
	if n := strings.Count(text, "<"); n != 1 {
		t.Errorf("text has %d '<', want only the console link's: %q", n, text)
	}

	alertText := slackText(t, testConsoleURL, alertNote(store.WebhookEventAlertFired, func(a *Alert) {
		a.Annotations["summary"] = "loss <@U012AB3CD> & more"
	}))
	if !strings.Contains(alertText, "loss &lt;@U012AB3CD&gt; &amp; more") {
		t.Errorf("annotation not escaped: %q", alertText)
	}
}

func TestChatFormatsWithoutAConsoleURLCarryNoLink(t *testing.T) {
	text := slackText(t, "", incidentNote(store.WebhookEventIncidentCreated, nil))
	if strings.Contains(text, "<") || strings.Contains(text, "Open in") {
		t.Errorf("slack text links to a console URL nobody configured: %q", text)
	}
	obj := decodeObject(t, render(t, "", store.WebhookFormatTelegram, alertNote(store.WebhookEventAlertFired, nil), &telegramHook))
	if tg := stringField(t, obj, "text"); strings.Contains(tg, "<a ") || strings.Contains(tg, "Open in") {
		t.Errorf("telegram text links to a console URL nobody configured: %q", tg)
	}
}

var telegramHook = store.Webhook{Name: "ops-telegram", Format: store.WebhookFormatTelegram, ChatID: "-1001234567890"}

func telegramBody(t *testing.T, consoleURL string, n *notification) (map[string]json.RawMessage, string) {
	t.Helper()
	obj := decodeObject(t, render(t, consoleURL, store.WebhookFormatTelegram, n, &telegramHook))
	assertKeys(t, "telegram body", obj, "chat_id", "text", "parse_mode", "link_preview_options")
	return obj, stringField(t, obj, "text")
}

func TestTelegramBodyIsASendMessageCall(t *testing.T) {
	obj, text := telegramBody(t, testConsoleURL, incidentNote(store.WebhookEventIncidentCreated, nil))
	if got := stringField(t, obj, "chat_id"); got != telegramHook.ChatID {
		t.Errorf("chat_id = %q, want the endpoint's %q", got, telegramHook.ChatID)
	}
	if got := stringField(t, obj, "parse_mode"); got != "HTML" {
		t.Errorf("parse_mode = %q, want HTML", got)
	}
	if got := string(obj["link_preview_options"]); got != `{"is_disabled":true}` {
		t.Errorf("link_preview_options = %s, want the preview of a console login page switched off", got)
	}
	want := "<b>[INCIDENT OPENED]</b> loss spike between racks (scope node-a)\n" +
		`<a href="https://console.example.com/investigate?incident=3f1a0d1e-0000-4000-8000-000000000001">Open in kconmon-ng</a>`
	if text != want {
		t.Errorf("text =\n %q\nwant\n %q", text, want)
	}

	_, alertText := telegramBody(t, testConsoleURL, alertNote(store.WebhookEventAlertResolved, nil))
	for _, w := range []string{"<b>[RESOLVED]</b>", "PairLossHigh (critical): loss between racks"} {
		if !strings.Contains(alertText, w) {
			t.Errorf("alert text %q does not contain %q", alertText, w)
		}
	}
	_, pingText := telegramBody(t, testConsoleURL, testNote())
	if !strings.Contains(pingText, "<b>[TEST]</b> kconmon-ng webhook test") {
		t.Errorf("test ping text = %q", pingText)
	}
}

// In HTML parse mode an unescaped '<' in a node name makes Telegram refuse the whole message (400,
// "can't parse entities"), and an unescaped tag would be rendered as markup.
func TestTelegramEscapesNodeNamesAndAnnotations(t *testing.T) {
	_, text := telegramBody(t, `https://console.example.com/"q`, alertNote(store.WebhookEventAlertFired, func(a *Alert) {
		a.RuleName = "Pair<Loss>"
		a.Annotations["summary"] = `node-<b>&"x" <script>alert(1)</script>`
	}))
	for _, want := range []string{"Pair&lt;Loss&gt;", "node-&lt;b&gt;&amp;&quot;x&quot; &lt;script&gt;", `href="https://console.example.com/&quot;q/alerting`} {
		if !strings.Contains(text, want) {
			t.Errorf("text %q does not contain the escaped %q", text, want)
		}
	}
	stripped := text
	for _, tag := range []string{"<b>", "</b>", "</a>"} {
		stripped = strings.ReplaceAll(stripped, tag, "")
	}
	if i := strings.Index(stripped, `<a href="`); i >= 0 {
		end := strings.Index(stripped[i:], `">`)
		stripped = stripped[:i] + stripped[i+end+2:]
	}
	if strings.ContainsAny(stripped, "<>") {
		t.Errorf("text has markup the renderer did not write itself: %q", stripped)
	}
}

// Telegram refuses a message over 4096 characters and Slack truncates at 40000; an annotation is
// operator text of any length.
func TestChatTextIsBoundedWhateverTheAnnotationLength(t *testing.T) {
	long := alertNote(store.WebhookEventAlertFired, func(a *Alert) {
		a.Annotations["summary"] = strings.Repeat("ж", 10000)
		a.RuleName = strings.Repeat("R", 5000)
	})
	_, text := telegramBody(t, testConsoleURL, long)
	if n := utf8.RuneCountInString(text); n > 4096 {
		t.Errorf("telegram text is %d characters, Telegram refuses more than 4096", n)
	}
	if !utf8.ValidString(text) {
		t.Error("truncation split a multi-byte character")
	}
	if !strings.Contains(text, "…") {
		t.Error("a truncated field does not say it was truncated")
	}
	if n := utf8.RuneCountInString(slackText(t, testConsoleURL, long)); n > 4000 {
		t.Errorf("slack text is %d characters, want it bounded like telegram's", n)
	}
}

var alertmanagerHook = store.Webhook{Name: "am-bridge", Format: store.WebhookFormatAlertmanager}

type amPayload struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	Status            string            `json:"status"`
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []struct {
		Status       string            `json:"status"`
		Labels       map[string]string `json:"labels"`
		Annotations  map[string]string `json:"annotations"`
		StartsAt     string            `json:"startsAt"`
		EndsAt       string            `json:"endsAt"`
		GeneratorURL string            `json:"generatorURL"`
		Fingerprint  string            `json:"fingerprint"`
	} `json:"alerts"`
}

func alertmanagerBody(t *testing.T, consoleURL string, n *notification) amPayload {
	t.Helper()
	body := render(t, consoleURL, store.WebhookFormatAlertmanager, n, &alertmanagerHook)
	obj := decodeObject(t, body)
	assertKeys(t, "alertmanager body", obj, "version", "groupKey", "truncatedAlerts", "status", "receiver",
		"groupLabels", "commonLabels", "commonAnnotations", "externalURL", "alerts")
	var alerts []map[string]json.RawMessage
	if err := json.Unmarshal(obj["alerts"], &alerts); err != nil || len(alerts) != 1 {
		t.Fatalf("alerts = %s (%v), want exactly one object", obj["alerts"], err)
	}
	assertKeys(t, "alertmanager alert", alerts[0], "status", "labels", "annotations", "startsAt", "endsAt",
		"generatorURL", "fingerprint")
	var p amPayload
	if err := json.Unmarshal(body, &p); err != nil {
		t.Fatal(err)
	}
	if p.Version != "4" || p.TruncatedAlerts != 0 || p.Receiver != alertmanagerHook.Name {
		t.Errorf("envelope = (version %q, truncated %d, receiver %q), want (4, 0, %q)",
			p.Version, p.TruncatedAlerts, p.Receiver, alertmanagerHook.Name)
	}
	return p
}

func TestAlertmanagerBodyIsTheV4WebhookPayload(t *testing.T) {
	p := alertmanagerBody(t, testConsoleURL, alertNote(store.WebhookEventAlertFired, nil))
	a := p.Alerts[0]
	labels := testAlert().Labels
	if p.Status != "firing" || a.Status != "firing" {
		t.Errorf("status = %q/%q, want firing", p.Status, a.Status)
	}
	if !maps.Equal(a.Labels, labels) || !maps.Equal(p.GroupLabels, labels) || !maps.Equal(p.CommonLabels, labels) {
		t.Errorf("labels = %v, group %v, common %v; want the alert's label set in all three", a.Labels, p.GroupLabels, p.CommonLabels)
	}
	if !maps.Equal(a.Annotations, testAlert().Annotations) || !maps.Equal(p.CommonAnnotations, a.Annotations) {
		t.Errorf("annotations = %v, common %v", a.Annotations, p.CommonAnnotations)
	}
	if a.StartsAt != "2026-08-08T12:00:00Z" || a.EndsAt != "0001-01-01T00:00:00Z" {
		t.Errorf("startsAt/endsAt = %s/%s, want firedAt and Alertmanager's zero time for a firing alert", a.StartsAt, a.EndsAt)
	}
	// Alertmanager's own fingerprint of this label set, from prometheus/common's model.LabelSet.
	if a.Fingerprint != "a7efaf4d9d0132f6" {
		t.Errorf("fingerprint = %q, want a7efaf4d9d0132f6", a.Fingerprint)
	}
	if want := `{}:{alertname="PairLossHigh", severity="critical", zone="a"}`; p.GroupKey != want {
		t.Errorf("groupKey = %q, want %q", p.GroupKey, want)
	}
	if p.ExternalURL != testConsoleURL ||
		a.GeneratorURL != testConsoleURL+"/alerting?rule=9c5a1d20-0000-4000-8000-0000000000ab" {
		t.Errorf("externalURL/generatorURL = %q/%q", p.ExternalURL, a.GeneratorURL)
	}

	resolved := alertmanagerBody(t, testConsoleURL, alertNote(store.WebhookEventAlertResolved, nil))
	if resolved.Status != "resolved" || resolved.Alerts[0].Status != "resolved" ||
		resolved.Alerts[0].EndsAt != "2026-08-08T12:45:00Z" {
		t.Errorf("resolved = %+v, want status resolved and endsAt = resolvedAt", resolved)
	}
	if resolved.GroupKey != p.GroupKey || resolved.Alerts[0].Fingerprint != a.Fingerprint {
		t.Error("the resolve of an alert is grouped or fingerprinted apart from its fire")
	}

	noURL := alertmanagerBody(t, "", alertNote(store.WebhookEventAlertFired, nil))
	if noURL.ExternalURL != "" || noURL.Alerts[0].GeneratorURL != "" {
		t.Errorf("without a console URL externalURL/generatorURL = %q/%q, want empty", noURL.ExternalURL, noURL.Alerts[0].GeneratorURL)
	}
}

// An incident is not an alert, but an Alertmanager receiver only parses alerts: it arrives as one
// whose labels stay the same from open to resolve, so the receiver pairs the two.
func TestAlertmanagerCarriesAnIncidentAsAnAlert(t *testing.T) {
	opened := alertmanagerBody(t, testConsoleURL, incidentNote(store.WebhookEventIncidentCreated, nil))
	a := opened.Alerts[0]
	wantLabels := map[string]string{"alertname": "KconmonNgIncident", "incident_id": "3f1a0d1e-0000-4000-8000-000000000001"}
	if !maps.Equal(a.Labels, wantLabels) {
		t.Errorf("labels = %v, want %v", a.Labels, wantLabels)
	}
	wantAnn := map[string]string{"summary": "loss spike between racks", "scope": "node-a", "created_by": "dmitrii"}
	if !maps.Equal(a.Annotations, wantAnn) {
		t.Errorf("annotations = %v, want %v", a.Annotations, wantAnn)
	}
	if opened.Status != "firing" || a.StartsAt != "2026-08-08T12:00:00Z" || a.EndsAt != "0001-01-01T00:00:00Z" {
		t.Errorf("opened = %+v", opened)
	}
	if a.GeneratorURL != testConsoleURL+"/investigate?incident=3f1a0d1e-0000-4000-8000-000000000001" {
		t.Errorf("generatorURL = %q", a.GeneratorURL)
	}

	resolved := alertmanagerBody(t, testConsoleURL, incidentNote(store.WebhookEventIncidentResolved, nil))
	if resolved.Status != "resolved" || resolved.Alerts[0].EndsAt != "2026-08-08T12:30:00Z" {
		t.Errorf("resolved = %+v, want status resolved and endsAt = toAt", resolved)
	}
	if resolved.Alerts[0].Fingerprint != a.Fingerprint || resolved.GroupKey != opened.GroupKey {
		t.Error("an incident's resolve does not pair with its open")
	}
	reopened := alertmanagerBody(t, testConsoleURL, incidentNote(store.WebhookEventIncidentReopened, nil))
	if reopened.Status != "firing" || reopened.Alerts[0].EndsAt != "0001-01-01T00:00:00Z" {
		t.Errorf("reopened = %+v, want firing again", reopened)
	}

	noScope := alertmanagerBody(t, testConsoleURL, incidentNote(store.WebhookEventIncidentCreated, func(inc *store.Incident) {
		inc.Scope = ""
	}))
	if _, ok := noScope.Alerts[0].Annotations["scope"]; ok {
		t.Error("an unscoped incident carries an empty scope annotation")
	}

	ping := alertmanagerBody(t, testConsoleURL, testNote())
	if ping.Status != "firing" || ping.Alerts[0].Labels["alertname"] != "KconmonNgWebhookTest" {
		t.Errorf("test ping = %+v, want a firing KconmonNgWebhookTest", ping)
	}
}

func TestUnknownFormatHasNoRenderer(t *testing.T) {
	if _, err := newRenderers(consoleLinks{}).forFormat("teams"); err == nil {
		t.Error("forFormat(teams) = nil error, want the format named as unknown")
	}
	if r, err := newRenderers(consoleLinks{}).forFormat(""); err != nil || r == nil {
		t.Errorf("forFormat(\"\") = %v, %v; want the generic renderer", r, err)
	}
}

// --- through the dispatcher -------------------------------------------------

// Each endpoint gets its own body, and every body is signed the same way: the signature, the
// ladder and the outcome row do not depend on the format.
func TestEveryEndpointReceivesItsOwnFormatSigned(t *testing.T) {
	st := newFakeStore()
	d, m, _ := newTestDispatcher(t, st, WithConsoleURL(testConsoleURL+"/"))
	d.now = func() time.Time { return fixedNow }
	receivers := map[string]*receiver{}
	for _, f := range []struct{ format, chatID, path string }{
		{store.WebhookFormatGeneric, "", "/hook"},
		{store.WebhookFormatSlack, "", "/services/T0/B0/x"},
		{store.WebhookFormatTelegram, "@ops_alerts", "/bot1:x/sendMessage"},
		{store.WebhookFormatAlertmanager, "", "/am"},
	} {
		rec := newReceiver(t, http.StatusOK)
		receivers[f.format] = rec
		st.setFormat(st.add(t, d, rec.srv.URL+f.path, []string{store.WebhookEventIncidentCreated}, true, 0), f.format, f.chatID)
	}

	d.Notify(context.Background(), store.WebhookEventIncidentCreated, testIncident())
	got := st.waitOutcomes(t, 4)
	for _, o := range got {
		if o.lastStatus != statusOK {
			t.Errorf("outcome %+v, want ok", o)
		}
	}
	if n := deliveryCount(t, m, resultOK); n != 4 {
		t.Errorf("WebhookDeliveries(ok) = %v, want 4", n)
	}

	for format, rec := range receivers {
		reqs := rec.received()
		if len(reqs) != 1 {
			t.Fatalf("%s receiver saw %d requests, want 1", format, len(reqs))
		}
		mac := hmac.New(sha256.New, []byte(testSecret))
		mac.Write(reqs[0].body)
		if want := "sha256=" + hex.EncodeToString(mac.Sum(nil)); reqs[0].signature != want {
			t.Errorf("%s: signature %q does not verify over the body", format, reqs[0].signature)
		}
		if reqs[0].contentTy != "application/json" {
			t.Errorf("%s: Content-Type %q", format, reqs[0].contentTy)
		}
		obj := decodeObject(t, reqs[0].body)
		switch format {
		case store.WebhookFormatGeneric:
			if string(reqs[0].body) != goldenIncidentBody {
				t.Errorf("generic body = %s", reqs[0].body)
			}
		case store.WebhookFormatSlack:
			if text := stringField(t, obj, "text"); !strings.Contains(text, "|Open in kconmon-ng>") ||
				strings.Contains(text, "example.com//") {
				t.Errorf("slack text = %q, want the console link with the trailing slash trimmed", text)
			}
		case store.WebhookFormatTelegram:
			if stringField(t, obj, "chat_id") != "@ops_alerts" {
				t.Errorf("telegram body = %s", reqs[0].body)
			}
		case store.WebhookFormatAlertmanager:
			if stringField(t, obj, "version") != "4" || stringField(t, obj, "receiver") != "hook" {
				t.Errorf("alertmanager body = %s", reqs[0].body)
			}
		}
	}
}

func TestDispatchTestRendersInTheEndpointFormat(t *testing.T) {
	for _, f := range []struct{ format, chatID, key, want string }{
		{store.WebhookFormatSlack, "", "text", "*[TEST]* kconmon-ng webhook test"},
		{store.WebhookFormatTelegram, "42", "chat_id", "42"},
		{store.WebhookFormatAlertmanager, "", "version", "4"},
	} {
		t.Run(f.format, func(t *testing.T) {
			rec := newReceiver(t, http.StatusOK)
			st := newFakeStore()
			d, _, _ := newTestDispatcher(t, st)
			id := st.setFormat(st.add(t, d, rec.srv.URL, []string{store.WebhookEventIncidentCreated}, false, 0), f.format, f.chatID)
			if err := d.DispatchTest(context.Background(), id); err != nil {
				t.Fatalf("DispatchTest: %v", err)
			}
			st.waitOutcomes(t, 1)
			obj := decodeObject(t, rec.received()[0].body)
			if got := stringField(t, obj, f.key); !strings.HasPrefix(got, f.want) {
				t.Errorf("%s = %q, want it to start with %q", f.key, got, f.want)
			}
		})
	}
}

// A format this build does not know (a row written by a newer console, then rolled back) is a
// terminal failure on the row, not a generic body posted to a receiver that cannot read it.
func TestAnUnknownStoredFormatIsRecordedAndNeverSent(t *testing.T) {
	rec := newReceiver(t, http.StatusOK)
	st := newFakeStore()
	d, m, sl := newTestDispatcher(t, st)
	st.setFormat(st.add(t, d, rec.srv.URL, []string{store.WebhookEventIncidentCreated}, true, 1), "teams", "")

	d.Notify(context.Background(), store.WebhookEventIncidentCreated, testIncident())
	got := st.waitOutcomes(t, 1)
	if len(rec.received()) != 0 {
		t.Errorf("receiver saw %d requests, want none", len(rec.received()))
	}
	if !strings.Contains(got[0].lastStatus, `unknown format "teams"`) || got[0].failures != 2 {
		t.Errorf("outcome = %+v, want the format named and the streak extended", got[0])
	}
	if n := deliveryCount(t, m, resultFailed); n != 1 {
		t.Errorf("WebhookDeliveries(failed) = %v, want 1", n)
	}
	if waits := sl.recorded(); len(waits) != 0 {
		t.Errorf("an unrenderable delivery climbed the retry ladder: %v", waits)
	}
}

// The bot token is the path of a Telegram URL, the same class of secret as a Slack webhook path.
func TestRedactEndpointHidesTheTelegramBotToken(t *testing.T) {
	if got := redactEndpoint("https://api.telegram.org/bot123456:AAE-secret_token/sendMessage"); got != "https://api.telegram.org/…" {
		t.Errorf("redactEndpoint = %q", got)
	}
}

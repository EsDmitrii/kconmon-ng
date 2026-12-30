package webhooks

import (
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/url"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/EsDmitrii/kconmon-ng/internal/console/alerting"
	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// notification is what every format renders from: the data the generic body carries and nothing
// more, so a chat message can never leak a field the generic receiver was not trusted with. Exactly
// one of incident and alert is set.
type notification struct {
	event string
	// at is the generic body's `at` (incident family) or `sentAt` (alert family).
	at       time.Time
	incident *PayloadIncident
	alert    *Alert
}

func newIncidentNotification(event string, inc *store.Incident, at time.Time) *notification {
	p := newPayload(event, inc, at)
	return &notification{event: event, at: at, incident: &p.Incident}
}

func newAlertNotification(event string, a *Alert, sentAt time.Time) *notification {
	p := newAlertPayload(event, a, sentAt)
	return &notification{event: event, at: sentAt, alert: &p.Alert}
}

// newTestNotification is the /test ping: a synthetic incident, the same envelope a real one uses.
func newTestNotification(at time.Time) *notification {
	inc := store.Incident{
		Title:     testIncidentTitle,
		Status:    store.IncidentStatusOpen,
		FromAt:    at,
		CreatedBy: testIncidentAuthor,
	}
	return newIncidentNotification(TestEvent, &inc, at)
}

// renderer turns one notification into the request body for one endpoint format. Signing, the
// retry ladder and the outcome row never see which renderer produced the bytes.
type renderer interface {
	render(n *notification, hook *store.Webhook) ([]byte, error)
}

type renderers map[string]renderer

func newRenderers(links consoleLinks) renderers {
	return renderers{
		store.WebhookFormatGeneric:      genericRenderer{},
		store.WebhookFormatSlack:        slackRenderer{links: links},
		store.WebhookFormatTelegram:     telegramRenderer{links: links},
		store.WebhookFormatAlertmanager: alertmanagerRenderer{links: links},
	}
}

// maxFormatInStatus keeps a foreign format name from pushing last_status past its 255-byte column.
const maxFormatInStatus = 32

func (rs renderers) forFormat(format string) (renderer, error) {
	r, ok := rs[store.WebhookFormatOrGeneric(format)]
	if !ok {
		return nil, fmt.Errorf("unknown format %q", clip(format, maxFormatInStatus))
	}
	return r, nil
}

// consoleLinks builds deep links into the console UI; base is "" when the console does not know
// its own public URL, and every link is then "" rather than a guess.
type consoleLinks struct {
	base string
}

func (l consoleLinks) to(path string) string {
	if l.base == "" {
		return ""
	}
	return l.base + path
}

// forNotification is the page an operator opens from a message: the rule, the incident, or the
// endpoint list for a test ping.
func (l consoleLinks) forNotification(n *notification) string {
	switch {
	case n.alert != nil:
		return l.to("/alerting?rule=" + url.QueryEscape(n.alert.RuleID))
	case n.event == TestEvent:
		return l.to("/settings")
	default:
		return l.to("/investigate?incident=" + url.QueryEscape(n.incident.ID))
	}
}

// --- generic ----------------------------------------------------------------

// genericRenderer is the console's own envelope, the 2.x body byte for byte.
type genericRenderer struct{}

func (genericRenderer) render(n *notification, _ *store.Webhook) ([]byte, error) {
	if n.alert != nil {
		return json.Marshal(AlertPayload{Event: n.event, SentAt: n.at, Alert: *n.alert})
	}
	return json.Marshal(Payload{Event: n.event, Incident: *n.incident, At: n.at})
}

// --- the one-line message slack and telegram share -------------------------

// Bounds on operator- and Prometheus-supplied text in a chat message. Telegram refuses a message
// over 4096 characters outright, so the sum stays well under it.
const (
	maxSubjectRunes  = 200
	maxSeverityRunes = 32
	maxDetailRunes   = 1000
	maxScopeRunes    = 200
)

const linkLabel = "Open in kconmon-ng"

var incidentStates = map[string]string{
	store.WebhookEventIncidentCreated:  "INCIDENT OPENED",
	store.WebhookEventIncidentResolved: "INCIDENT RESOLVED",
	store.WebhookEventIncidentReopened: "INCIDENT REOPENED",
}

// headline is a notification reduced to what a person reads in a channel: state, object, severity
// and where to click. The fields are raw; each chat format escapes them for its own markup.
type headline struct {
	state    string
	subject  string
	severity string
	detail   string
	scope    string
	link     string
}

func headlineOf(n *notification, links consoleLinks) headline {
	h := headline{link: links.forNotification(n)}
	switch {
	case n.alert != nil:
		h.state = "FIRING"
		if n.event == store.WebhookEventAlertResolved {
			h.state = "RESOLVED"
		}
		h.subject = cmpOr(n.alert.RuleName, n.alert.Labels["alertname"], "alert")
		h.severity = n.alert.Severity
		h.detail = alertDetail(n.alert)
	case n.event == TestEvent:
		h.state = "TEST"
		h.subject = n.incident.Title
	default:
		h.state = cmpOr(incidentStates[n.event], "INCIDENT")
		h.subject = n.incident.Title
		h.scope = n.incident.Scope
	}
	return h
}

// text composes everything after the state marker, escaping each supplied piece with esc.
func (h *headline) text(esc func(string) string) string {
	var b strings.Builder
	b.WriteString(esc(clip(h.subject, maxSubjectRunes)))
	if h.severity != "" {
		b.WriteString(" (" + esc(clip(h.severity, maxSeverityRunes)) + ")")
	}
	if h.detail != "" {
		b.WriteString(": " + esc(clip(h.detail, maxDetailRunes)))
	}
	if h.scope != "" {
		b.WriteString(" (scope " + esc(clip(h.scope, maxScopeRunes)) + ")")
	}
	return b.String()
}

// alertDetail is the alert's object: the summary annotation (the chart's rules always name the
// object there), else the identifying labels.
func alertDetail(a *Alert) string {
	if s := a.Annotations["summary"]; s != "" {
		return s
	}
	parts := make([]string, 0, len(a.Labels))
	for _, k := range slices.Sorted(maps.Keys(a.Labels)) {
		if k == "alertname" || k == alerting.SeverityLabel || k == alerting.RuleIDLabel {
			continue
		}
		parts = append(parts, k+"="+a.Labels[k])
	}
	return strings.Join(parts, ", ")
}

// clip bounds s to limit runes, marking the cut so a reader knows there was more.
func clip(s string, limit int) string {
	if utf8.RuneCountInString(s) <= limit {
		return s
	}
	return string([]rune(s)[:limit-1]) + "…"
}

func cmpOr(vals ...string) string {
	for _, v := range vals {
		if v != "" {
			return v
		}
	}
	return ""
}

// --- slack ------------------------------------------------------------------

// slackRenderer writes an incoming-webhook message: `text` is the one field Slack requires
// (no_text otherwise). Mattermost and Rocket.Chat accept the same body; the markup targets Slack.
type slackRenderer struct {
	links consoleLinks
}

type slackMessage struct {
	Text string `json:"text"`
}

// slackEscaper is the escaping Slack documents for message text: only &, < and >. Without it an
// incident title or an annotation could carry <!channel> or a disguised link.
var slackEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;")

// slackURLEscaper also keeps '|' out of a link target, where Slack reads it as the label separator.
var slackURLEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", "|", "%7C")

func (r slackRenderer) render(n *notification, _ *store.Webhook) ([]byte, error) {
	h := headlineOf(n, r.links)
	text := "*[" + h.state + "]* " + h.text(slackEscaper.Replace)
	if h.link != "" {
		text += " · <" + slackURLEscaper.Replace(h.link) + "|" + linkLabel + ">"
	}
	return json.Marshal(slackMessage{Text: text})
}

// --- telegram ---------------------------------------------------------------

// telegramRenderer writes a Bot API sendMessage call in HTML parse mode.
type telegramRenderer struct {
	links consoleLinks
}

type telegramMessage struct {
	ChatID    string `json:"chat_id"`
	Text      string `json:"text"`
	ParseMode string `json:"parse_mode"`
	// The console link would otherwise unfurl into a preview of the login page.
	LinkPreviewOptions telegramLinkPreview `json:"link_preview_options"`
}

type telegramLinkPreview struct {
	IsDisabled bool `json:"is_disabled"`
}

// telegramEscaper covers the four entities Telegram's HTML mode accepts; an unescaped '<' in a node
// name makes the API refuse the whole message.
var telegramEscaper = strings.NewReplacer("&", "&amp;", "<", "&lt;", ">", "&gt;", `"`, "&quot;")

var errNoChatID = errors.New("telegram endpoint has no chatId")

func (r telegramRenderer) render(n *notification, hook *store.Webhook) ([]byte, error) {
	if hook.ChatID == "" {
		return nil, errNoChatID
	}
	h := headlineOf(n, r.links)
	text := "<b>[" + h.state + "]</b> " + h.text(telegramEscaper.Replace)
	if h.link != "" {
		text += "\n" + `<a href="` + telegramEscaper.Replace(h.link) + `">` + linkLabel + "</a>"
	}
	return json.Marshal(telegramMessage{
		ChatID: hook.ChatID, Text: text, ParseMode: "HTML",
		LinkPreviewOptions: telegramLinkPreview{IsDisabled: true},
	})
}

// --- alertmanager -----------------------------------------------------------

// alertmanagerRenderer writes Alertmanager's webhook receiver payload, version 4, with one alert per
// delivery. It is a body shape for tools that already read Alertmanager webhooks, not a push into
// Alertmanager's API.
type alertmanagerRenderer struct {
	links consoleLinks
}

type amMessage struct {
	Version           string            `json:"version"`
	GroupKey          string            `json:"groupKey"`
	TruncatedAlerts   int               `json:"truncatedAlerts"`
	Status            string            `json:"status"`
	Receiver          string            `json:"receiver"`
	GroupLabels       map[string]string `json:"groupLabels"`
	CommonLabels      map[string]string `json:"commonLabels"`
	CommonAnnotations map[string]string `json:"commonAnnotations"`
	ExternalURL       string            `json:"externalURL"`
	Alerts            []amAlert         `json:"alerts"`
}

type amAlert struct {
	Status      string            `json:"status"`
	Labels      map[string]string `json:"labels"`
	Annotations map[string]string `json:"annotations"`
	StartsAt    time.Time         `json:"startsAt"`
	// EndsAt is the zero time while firing, which is what Alertmanager itself sends.
	EndsAt       time.Time `json:"endsAt"`
	GeneratorURL string    `json:"generatorURL"`
	Fingerprint  string    `json:"fingerprint"`
}

const (
	amStatusFiring   = "firing"
	amStatusResolved = "resolved"

	amIncidentAlertname = "KconmonNgIncident"
	amTestAlertname     = "KconmonNgWebhookTest"
)

func (r alertmanagerRenderer) render(n *notification, hook *store.Webhook) ([]byte, error) {
	a := amAlert{Status: amStatusFiring, GeneratorURL: r.links.forNotification(n)}
	switch {
	case n.alert != nil:
		a.Labels, a.Annotations = n.alert.Labels, n.alert.Annotations
		a.StartsAt = n.alert.FiredAt
		if n.event == store.WebhookEventAlertResolved {
			a.Status, a.EndsAt = amStatusResolved, endOr(n.alert.ResolvedAt, n.at)
		}
	case n.event == TestEvent:
		a.Labels = map[string]string{"alertname": amTestAlertname}
		a.Annotations = map[string]string{"summary": n.incident.Title}
		a.StartsAt = n.at
	default:
		// The labels are the incident's identity and nothing that can change while it is open, so the
		// resolve carries the fingerprint of the open and a receiver pairs the two.
		a.Labels = map[string]string{"alertname": amIncidentAlertname, "incident_id": n.incident.ID}
		a.Annotations = map[string]string{"summary": n.incident.Title}
		if n.incident.Scope != "" {
			a.Annotations["scope"] = n.incident.Scope
		}
		if n.incident.CreatedBy != "" {
			a.Annotations["created_by"] = n.incident.CreatedBy
		}
		a.StartsAt = n.incident.FromAt
		if n.event == store.WebhookEventIncidentResolved {
			a.Status, a.EndsAt = amStatusResolved, endOr(n.incident.ToAt, n.at)
		}
	}
	a.Fingerprint = amFingerprint(a.Labels)

	// Each delivery is its own group of one, keyed by the full label set: two instances of one rule
	// must not share a groupKey, or a receiver that closes on a group's resolve closes both.
	return json.Marshal(amMessage{
		Version:           "4",
		GroupKey:          "{}:" + amLabelSetString(a.Labels),
		Status:            a.Status,
		Receiver:          hook.Name,
		GroupLabels:       a.Labels,
		CommonLabels:      a.Labels,
		CommonAnnotations: a.Annotations,
		ExternalURL:       r.links.base,
		Alerts:            []amAlert{a},
	})
}

func endOr(t *time.Time, fallback time.Time) time.Time {
	if t != nil {
		return *t
	}
	return fallback
}

// amFingerprint is Alertmanager's alert fingerprint, prometheus/common's model.LabelSet.Fingerprint:
// FNV-1a 64 over the sorted label names and values, each followed by a 0xff separator, as 16 hex
// digits. Reimplemented to keep that module an indirect dependency; the test pins its output.
func amFingerprint(labels map[string]string) string {
	const (
		offset64  = 14695981039346656037
		prime64   = 1099511628211
		separator = 0xff
	)
	var h uint64 = offset64
	add := func(s string) {
		for i := range len(s) {
			h ^= uint64(s[i])
			h *= prime64
		}
		h ^= separator
		h *= prime64
	}
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		add(k)
		add(labels[k])
	}
	return fmt.Sprintf("%016x", h)
}

// amLabelSetString is model.LabelSet.String: sorted name="value" pairs, Go-quoted, in braces.
func amLabelSetString(labels map[string]string) string {
	pairs := make([]string, 0, len(labels))
	for _, k := range slices.Sorted(maps.Keys(labels)) {
		pairs = append(pairs, fmt.Sprintf("%s=%q", k, labels[k]))
	}
	return "{" + strings.Join(pairs, ", ") + "}"
}

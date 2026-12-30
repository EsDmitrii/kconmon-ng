// Package webhooks is the Console's outbound notifier; a handler that could unseal could serve a
// secret back.
package webhooks

import (
	"bytes"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/hmac"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"log/slog"
	mathrand "math/rand/v2"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/EsDmitrii/kconmon-ng/internal/console/metrics"
	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

// WebhookDeliveries{result} label values. Closed set, pinned in the metrics
// package's own test.
const (
	resultOK       = "ok"
	resultFailed   = "failed"
	resultFiltered = "filtered"
)

// SignatureHeader carries the HMAC over the RAW request body: "sha256=<hex>"; exported so a
// receiver written against this console -- and the tests.
const SignatureHeader = "X-Kconmon-Signature"

// TestEvent is the event name a /test ping carries; it is deliberately NOT in store's webhook
// vocabulary.
const TestEvent = "test"

// testIncidentTitle is what the synthetic incident in a /test ping is called.
// A test ping carries the SAME envelope as a real one so a receiver needs one
// parser, not two -- the only honest way to make "it works" mean anything.
const testIncidentTitle = "kconmon-ng webhook test"

// testIncidentAuthor fills createdBy in a test ping. A person's name would be
// a small lie: nobody opened this incident, because there is no incident.
const testIncidentAuthor = "kconmon-ng"

const (
	// attemptTimeout bounds ONE HTTP attempt. A receiver that accepts the
	// connection and then holds it must not pin a pool slot indefinitely.
	attemptTimeout = 10 * time.Second

	// storeWriteTimeout bounds the outcome write. Short on purpose: the
	// delivery already happened, and a slow database must not extend a
	// worker's hold on its pool slot much past the attempt it describes.
	storeWriteTimeout = 5 * time.Second

	// drainBudget is how long Close waits for in-flight deliveries.
	drainBudget = 5 * time.Second

	// maxConcurrent bounds the deliveries making an HTTP ATTEMPT at the same moment. A token is held
	// across one POST, never across the sleeps between rungs -- see deliver.
	maxConcurrent = 8

	/* maxPending bounds how many deliveries may be IN FLIGHT, ladder and all.
	   It exists because the two limits are different questions. maxConcurrent used to answer both:
	   a token was held for the whole ladder, so eight endpoints pointed at a black hole held all
	   eight tokens for the ladder's ~5.5 minutes while failing instantly, and the ninth endpoint --
	   healthy, subscribed, and the one that mattered -- was refused at enqueue and never retried,
	   while the API answered 201. Sleeping deliveries cost a goroutine and a slot here; they no
	   longer cost the pool. */
	maxPending = 1024

	// responseDrainLimit is how much of a response body is read before it is discarded; the body is
	// NEVER inspected, logged or stored.
	responseDrainLimit = 4 << 10

	// jitterFraction is the +/-20% spread applied to every non-zero rung of the ladder.
	jitterFraction = 0.2

	// stateInterval is how often the endpoint rows are read back into the per-endpoint gauges: another
	// replica's delivery reaches this one's series within it.
	stateInterval = 15 * time.Second

	// stateStaleAfter is how long a replica that cannot read the rows keeps exporting what it read
	// last. Past it the series go: a value nobody can refresh would hold an endpoint failing after
	// another replica delivered to it.
	stateStaleAfter = time.Minute

	// stateRetired is how long an endpoint switched off or deleted keeps its series, not failing,
	// before they go. The rules hold an endpoint's last value through a hole of up to gapBridge (5m +
	// 2 x resolution) plus a scrape and an evaluation, so a series that simply vanished would hold a
	// failing endpoint's page that long; the 0 resolves it at once, and outlasts a Prometheus gap of
	// 5 minutes right after the change.
	stateRetired = 10 * time.Minute

	// nonceLen is AES-GCM's standard nonce size. Pinned rather than read from
	// the AEAD so the sealed layout (nonce || ciphertext) is stated once, in
	// the place a reader looks for it.
	nonceLen = 12
)

// retryLadder is the delay BEFORE each attempt: send immediately, retry at ~30s, retry again at
// ~5m.
var retryLadder = []time.Duration{0, 30 * time.Second, 5 * time.Minute}

// singleAttempt is the /test ping's ladder; one shot, on purpose: an operator clicking "test" is
// asking a question and waiting for the answer on the endpoint row.
var singleAttempt = []time.Duration{0}

// Store is everything the dispatcher needs from the persistence layer; it composes store's two
// narrow interfaces rather than taking *store.DB so a test can substitute a fake with no database.
type Store interface {
	store.WebhookReader
	store.WebhookStore
}

// Dispatcher delivers incident lifecycle notifications to configured
// endpoints. One per process, built by cmd/console when a database AND an
// encryption key are both present.
type Dispatcher struct {
	store Store
	m     *metrics.Metrics
	gcm   cipher.AEAD

	client *http.Client

	// sem bounds concurrent HTTP attempts (maxConcurrent); held around ONE attempt.
	sem chan struct{}
	// pending bounds admitted deliveries (maxPending); held for the whole ladder, sleeps included.
	pending chan struct{}
	// inflight covers every delivery goroutine, and is what Close's drain
	// budget waits on.
	inflight sync.WaitGroup

	// Two contexts, cancelled at two different moments.
	baseCtx     context.Context
	cancelBase  context.CancelFunc
	retryCtx    context.Context
	cancelRetry context.CancelFunc
	closeOnce   sync.Once

	// now and sleep are indirected for the tests that assert the retry ladder,
	// neither of which can be asserted against a real clock without waiting
	// five and a half minutes. Nothing outside this package can change them.
	now   func() time.Time
	sleep sleeper

	renderers renderers

	// stateMu serializes refreshState: two overlapping reads must not apply an older list after a newer
	// one. exported is the endpoint ids with series, each with the time it was switched off or deleted
	// (zero while enabled); stateOK the last successful read.
	stateMu   sync.Mutex
	exported  map[string]time.Time
	stateOK   time.Time
	stateKick chan struct{}
}

// Option configures a Dispatcher beyond what New requires.
type Option func(*Dispatcher)

// WithConsoleURL is the console's public base URL, the target of the links chat messages and
// Alertmanager-format bodies carry. Without it those links are left out rather than guessed.
func WithConsoleURL(raw string) Option {
	return func(d *Dispatcher) {
		d.renderers = newRenderers(consoleLinks{base: strings.TrimRight(raw, "/")})
	}
}

// sleeper waits d, reporting true when the wait COMPLETED and false when it was cut short by
// shutdown or cancellation; the boolean is the whole point: a delivery that was interrupted
// mid-ladder must stop rather than silently retry into a process that is going away.
type sleeper func(ctx context.Context, d time.Duration) bool

// New builds a Dispatcher. key must be exactly 32 bytes -- the decoded form of the console config's
// webhooks.encryptionKey or webhooks.encryptionKeyFile.
func New(key []byte, st Store, m *metrics.Metrics, opts ...Option) (*Dispatcher, error) {
	if len(key) != keyLen {
		return nil, fmt.Errorf("webhooks: encryption key is %d bytes, must be exactly %d", len(key), keyLen)
	}
	if st == nil {
		return nil, errors.New("webhooks: a store is required")
	}
	if m == nil {
		return nil, errors.New("webhooks: metrics are required")
	}
	// At zero before the first delivery, so increase() counts the first failure in both Prometheus and
	// VictoriaMetrics.
	for _, result := range []string{resultOK, resultFailed} {
		m.WebhookDeliveries.WithLabelValues(result)
	}
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, fmt.Errorf("webhooks: build cipher: %w", err)
	}
	gcm, err := cipher.NewGCM(block)
	if err != nil {
		return nil, fmt.Errorf("webhooks: build gcm: %w", err)
	}

	base, cancelBase := context.WithCancel(context.Background())
	retry, cancelRetry := context.WithCancel(base)
	d := &Dispatcher{
		store: st,
		m:     m,
		gcm:   gcm,
		// The client carries no Timeout of its own: every request is issued
		// with a per-attempt context deadline, and two independent clocks for
		// one budget is how a timeout ends up being neither of them.
		// A redirect is recorded as the receiver's answer, never followed: following it would
		// re-POST the signed body to any host the receiver names, cluster-internal ones included.
		client: &http.Client{CheckRedirect: func(*http.Request, []*http.Request) error {
			return http.ErrUseLastResponse
		}},
		sem:         make(chan struct{}, maxConcurrent),
		pending:     make(chan struct{}, maxPending),
		baseCtx:     base,
		cancelBase:  cancelBase,
		retryCtx:    retry,
		cancelRetry: cancelRetry,
		now:         time.Now,
		sleep:       realSleep,
		renderers:   newRenderers(consoleLinks{}),
		exported:    map[string]time.Time{},
		stateKick:   make(chan struct{}, 1),
	}
	for _, opt := range opts {
		opt(d)
	}
	return d, nil
}

// keyLen is AES-256's key length, repeated from config so this package can be
// constructed and tested without importing config at all.
const keyLen = 32

// realSleep is the production sleeper.
func realSleep(ctx context.Context, d time.Duration) bool {
	if d <= 0 {
		return ctx.Err() == nil
	}
	t := time.NewTimer(d)
	defer t.Stop()
	select {
	case <-t.C:
		return true
	case <-ctx.Done():
		return false
	}
}

// Seal encrypts a plaintext endpoint secret into the ciphertext store.Webhook carries; it
// implements httpapi's SecretSealer, which is the ONLY direction that package is allowed.
func (d *Dispatcher) Seal(plain []byte) ([]byte, error) {
	nonce := make([]byte, nonceLen)
	if _, err := rand.Read(nonce); err != nil {
		return nil, fmt.Errorf("webhooks: seal: read nonce: %w", err)
	}
	return d.gcm.Seal(nonce, nonce, plain, nil), nil
}

// A tampered or truncated blob, or one sealed under a different key, fails here with GCM's
// authentication error.
func (d *Dispatcher) Open(sealed []byte) ([]byte, error) {
	if len(sealed) < nonceLen {
		return nil, fmt.Errorf("webhooks: open: sealed value is %d bytes, shorter than the %d-byte nonce",
			len(sealed), nonceLen)
	}
	plain, err := d.gcm.Open(nil, sealed[:nonceLen], sealed[nonceLen:], nil)
	if err != nil {
		return nil, fmt.Errorf("webhooks: open: %w", err)
	}
	return plain, nil
}

// Payload is the generic format's wire body of every INCIDENT-family delivery; within a family the
// field set never changes. The other formats are rendered from it (format.go).
type Payload struct {
	// Event is one of the store vocabulary values, or "test".
	Event string `json:"event"`
	// Incident is synthetic for a test ping -- same shape, so the receiver's
	// parser does not branch.
	Incident PayloadIncident `json:"incident"`
	// At is when the console decided to notify, NOT when this attempt was made.
	At time.Time `json:"at"`
}

// PayloadIncident is the incident subset a notification carries; notes and pinned findings are
// deliberately ABSENT.
type PayloadIncident struct {
	ID        string     `json:"id"`
	Title     string     `json:"title"`
	Scope     string     `json:"scope"`
	Status    string     `json:"status"`
	FromAt    time.Time  `json:"fromAt"`
	ToAt      *time.Time `json:"toAt"`
	CreatedBy string     `json:"createdBy"`
}

func newPayload(event string, inc *store.Incident, at time.Time) Payload {
	return Payload{
		Event: event,
		Incident: PayloadIncident{
			ID: inc.ID, Title: inc.Title, Scope: inc.Scope, Status: inc.Status,
			FromAt: inc.FromAt, ToAt: inc.ToAt, CreatedBy: inc.CreatedBy,
		},
		At: at,
	}
}

// AlertPayload is the generic format's wire body of every ALERT-family delivery; the envelope key is
// `sentAt` rather than the incident family's `at` on purpose.
type AlertPayload struct {
	// Event is store.WebhookEventAlertFired or store.WebhookEventAlertResolved.
	Event string `json:"event"`
	// SentAt is when this delivery was built. Stable across the retry ladder
	// (the body is marshalled once), NOT stable across replicas.
	SentAt time.Time `json:"sentAt"`
	Alert  Alert     `json:"alert"`
}

// Alert is BOTH the notification seam's input and the payload's `alert` object -- one type; there
// is no alert row to project from: the console does not evaluate alerts.
type Alert struct {
	// RuleID is the alert_rules row this alert came from, off the kconmon_ng_rule_id label; never
	// empty on a delivery: the watcher only fires for MANAGED alerts (an unmanaged firing alert
	// belongs to whoever owns that rule, not to this console's endpoints).
	RuleID string `json:"ruleId"`
	// RuleName is the alert's name as PROMETHEUS knows it -- the sanitized alertname, not necessarily
	// the console row's name.
	RuleName string `json:"ruleName"`
	Severity string `json:"severity"`
	// Expr is the rendered PromQL the rule evaluates; it is "" when the row could not be resolved
	// (deleted between the poll and the lookup, or no rule source wired).
	Expr string `json:"expr"`
	// Labels is Prometheus' label set for this alert instance, verbatim,
	// including alertname/severity/kconmon_ng_rule_id. Never null on the wire.
	Labels map[string]string `json:"labels"`
	// Annotations is the alert's annotation set, verbatim. Never null.
	Annotations map[string]string `json:"annotations"`
	// FiredAt is Prometheus' activeAt for this alert instance -- when the
	// expression started matching, not when the console noticed. Stable across
	// replicas, which is what makes it part of the dedupe key.
	FiredAt time.Time `json:"firedAt"`
	// ResolvedAt is null on alert.fired and set on alert.resolved; that is the granularity, stated
	// rather than papered over.
	ResolvedAt *time.Time `json:"resolvedAt"`
}

func newAlertPayload(event string, a *Alert, sentAt time.Time) AlertPayload {
	out := AlertPayload{Event: event, SentAt: sentAt, Alert: *a}
	// A nil Go map marshals to `null`, which is a second shape for a receiver
	// that iterates the object. Normalised HERE rather than at every call site
	// so there is one place the guarantee lives.
	if out.Alert.Labels == nil {
		out.Alert.Labels = map[string]string{}
	}
	if out.Alert.Annotations == nil {
		out.Alert.Annotations = map[string]string{}
	}
	return out
}

// job is one delivery: everything a worker needs, captured at ENQUEUE time so
// nothing it does depends on a store read that could fail later.
type job struct {
	id  string
	url string
	// secretEnc is carried as CIPHERTEXT. It is opened inside each attempt and
	// the plaintext never outlives the signing call -- the one rule that makes
	// "the secret is never logged" enforceable rather than aspirational.
	secretEnc []byte
	// body is the endpoint's rendered body, byte-identical across retries because the signature is
	// over exactly these bytes.
	body []byte
	// renderFailure is the last_status class when body could not be built; the worker records it
	// and posts nothing.
	renderFailure string
	event         string
	attempts      []time.Duration
	// failures is the endpoint's consecutive-failure count as READ at enqueue time.
	failures int32
}

// Notify is the incident lifecycle seam httpapi calls after a successful create or status change
// (its IncidentNotifier interface).
func (d *Dispatcher) Notify(ctx context.Context, event string, inc store.Incident) { //nolint:gocritic // hugeParam: mirrors store.Incident's shape across the httpapi seam
	d.fanOut(ctx, event, newIncidentNotification(event, &inc, d.now().UTC()))
}

// NotifyAlert is the ALERT transition seam, called by AlertWatcher on an edge it detected; the ONLY
// thing that differs between the two is the payload constructor.
func (d *Dispatcher) NotifyAlert(ctx context.Context, event string, a Alert) { //nolint:gocritic // hugeParam: Alert is the payload object itself, passed by value so the caller keeps no aliasing claim on the maps
	d.fanOut(ctx, event, newAlertNotification(event, &a, d.now().UTC()))
}

// renderFor builds hook's body for n before the delivery is enqueued, so the notification is never
// shared with a worker goroutine. A failure comes back as the last_status class the worker records.
func (d *Dispatcher) renderFor(hook *store.Webhook, n *notification) (body []byte, failure string) {
	r, err := d.renderers.forFormat(hook.Format)
	if err == nil {
		body, err = r.render(n, hook)
	}
	if err != nil {
		slog.Error("webhooks: rendering a delivery body failed", "webhook", hook.ID, "event", n.event, //nolint:gosec // G706: structured slog fields, not string-built log injection
			"format", hook.Format, "error", err)
		return nil, "failed: " + err.Error()
	}
	return body, ""
}

// fanOut lists the endpoints, applies the enabled flag and the event filter, and renders each
// subscriber's body in that endpoint's format.
func (d *Dispatcher) fanOut(ctx context.Context, event string, n *notification) {
	hooks, err := d.store.ListWebhooks(ctx)
	if err != nil {
		slog.Error("webhooks: listing endpoints for a notification failed",
			"event", event, "error", err)
		return
	}

	for i := range hooks {
		h := &hooks[i]
		if !h.Enabled {
			// Not counted, deliberately: the endpoint was switched off on
			// purpose, and a filtered series climbing forever would report an
			// operator's own decision back to them as activity.
			continue
		}
		if !subscribes(h, event) {
			d.m.WebhookDeliveries.WithLabelValues(resultFiltered).Inc()
			continue
		}
		body, failure := d.renderFor(h, n)
		accepted := d.enqueue(job{
			id: h.ID, url: h.URL, secretEnc: h.SecretEnc,
			body: body, renderFailure: failure, event: event, attempts: retryLadder, failures: h.Failures,
		})
		if !accepted {
			d.m.WebhookDeliveries.WithLabelValues(resultFailed).Inc()
			// Named by id: the URL's path or query is often the credential (see redactEndpoint).
			slog.Warn("webhooks: delivery pool saturated, dropping a notification",
				"webhook", h.ID, "event", event, "maxConcurrent", maxConcurrent) //nolint:gosec // G706: structured slog fields, not string-built log injection
		}
	}
}

// DispatchTest enqueues ONE signed ping to an already-stored endpoint, addressed by id alone; the
// error is about ACCEPTING the work, never about what the endpoint answered.
func (d *Dispatcher) DispatchTest(ctx context.Context, id string) error {
	hook, err := d.store.GetWebhook(ctx, id)
	if err != nil {
		return fmt.Errorf("webhooks: dispatch test: %w", err)
	}
	// Rendered in the endpoint's own format: a ping that verified a body the endpoint never gets
	// would answer the wrong question.
	body, failure := d.renderFor(&hook, newTestNotification(d.now().UTC()))
	if !d.enqueue(job{
		id: hook.ID, url: hook.URL, secretEnc: hook.SecretEnc,
		body: body, renderFailure: failure, event: TestEvent, attempts: singleAttempt, failures: hook.Failures,
	}) {
		// No metric here, unlike Notify's drop: the caller learns
		// SYNCHRONOUSLY (502, no 202), so counting a failed delivery would
		// report the same non-event twice.
		return errors.New("webhooks: dispatch test: the delivery pool is saturated, try again shortly")
	}
	return nil
}

// enqueue admits one delivery, reporting false when the pool is full. It never
// blocks -- that is the whole contract, and it is why the semaphore is polled
// with a default branch instead of a plain send.
func (d *Dispatcher) enqueue(j job) bool { //nolint:gocritic // hugeParam: job is passed by value so a worker owns its own copy
	select {
	case d.pending <- struct{}{}:
	default:
		return false
	}
	d.inflight.Add(1)
	go func() {
		defer func() {
			<-d.pending
			d.inflight.Done()
		}()
		d.deliver(j)
	}()
	return true
}

/*
 * withAttemptSlot runs fn holding one maxConcurrent token, WAITING for it rather than dropping.
 *
 * The wait is bounded by maxPending upstream: admission is refused before this queue can grow
 * without limit. Returns false when the dispatcher is shutting down, which is the same terminal
 * condition the sleep between rungs reports.
 */
func (d *Dispatcher) withAttemptSlot(fn func()) bool {
	select {
	case d.sem <- struct{}{}:
	case <-d.retryCtx.Done():
		return false
	}
	defer func() { <-d.sem }()
	fn()
	return true
}

// deliver runs one job's ladder to a terminal outcome and records it. Exactly
// ONE outcome is counted per job, whatever happened in between -- the metric
// counts deliveries, not attempts; a ladder cut short by shutdown is counted
// but not written to the row (abandon).
func (d *Dispatcher) deliver(j job) { //nolint:gocritic // hugeParam: the worker owns this copy for the life of the delivery
	slog.Debug("webhooks: delivering", "webhook", j.id, "event", j.event, "endpoint", redactEndpoint(j.url), //nolint:gosec // G706: structured slog fields, not string-built log injection
		"attempts", len(j.attempts))
	if j.renderFailure != "" {
		// Terminal, like an unreadable secret: no rung of the ladder can render a format this build
		// does not know.
		d.record(j.id, resultFailed, j.renderFailure, false)
		return
	}

	var lastStatus string
	for i, wait := range j.attempts {
		if wait > 0 && !d.sleep(d.retryCtx, jitter(wait)) {
			// Shutdown, mid-ladder. The remaining attempts are LOST (the
			// package comment's at-most-once-ish contract).
			slog.Warn("webhooks: abandoning a retry, the dispatcher is shutting down",
				"webhook", j.id, "event", j.event, "attempt", i+1) //nolint:gosec // G706: structured slog fields, not string-built log injection
			d.abandon()
			return
		}
		/* The pool token is taken HERE, around the POST, and released before the next sleep. Holding
		   it across the ladder is what let a handful of dead endpoints starve every live one. */
		var (
			status   string
			ok       bool
			terminal bool
		)
		if !d.withAttemptSlot(func() { status, ok, terminal = d.attempt(&j) }) {
			slog.Warn("webhooks: abandoning a delivery, the dispatcher is shutting down",
				"webhook", j.id, "event", j.event, "attempt", i+1) //nolint:gosec // G706: structured slog fields, not string-built log injection
			d.abandon()
			return
		}
		if ok {
			// failures RESET on success: the column means CONSECUTIVE
			// failures, so one 2xx ends the streak whatever preceded it.
			// A delivery that went through resets the consecutive-failure count.
			d.record(j.id, resultOK, statusOK, true)
			return
		}
		lastStatus = status
		if terminal {
			// Nothing about this failure can change by trying again — an unreadable secret is the
			// case — so the remaining rungs are skipped rather than spent as no-ops.
			break
		}
	}
	/* The counter is incremented BY THE ROW, not from j.failures: that snapshot was taken when this
	   delivery was enqueued, and a delivery holds its job through the whole retry ladder while other
	   deliveries for the same endpoint come and go. Passing a computed value made three consecutive
	   failures read as one. */
	d.record(j.id, resultFailed, lastStatus, false)
}

// statusOK is what a delivered endpoint's last_status reads.
const statusOK = "ok"

// attempt performs ONE POST and classifies it; the returned string is the last_status class on
// failure -- a CLASS. The third value says the failure is TERMINAL: retrying cannot change it.
func (d *Dispatcher) attempt(j *job) (status string, ok, terminal bool) {
	secret, err := d.Open(j.secretEnc)
	if err != nil {
		// The row was sealed under a different key (or corrupted). Terminal: the ladder used to be
		// run out anyway, three no-op cycles holding a pool slot each.
		slog.Error("webhooks: endpoint secret could not be decrypted",
			"webhook", j.id, "error", err) //nolint:gosec // G706: structured slog fields, not string-built log injection
		return "failed: secret unreadable (rotated encryption key?)", false, true
	}
	sig := sign(secret, j.body)
	// secret goes out of scope here; it is never logged, never stored, and
	// never leaves this function.

	ctx, cancel := context.WithTimeout(d.baseCtx, attemptTimeout)
	defer cancel()

	req, err := http.NewRequestWithContext(ctx, http.MethodPost, j.url, bytes.NewReader(j.body))
	if err != nil {
		// A URL that cannot be turned into a request will not become one on the next rung either.
		return "failed: invalid endpoint url", false, true
	}
	req.Header.Set("Content-Type", "application/json")
	req.Header.Set("User-Agent", "kconmon-ng-console")
	req.Header.Set(SignatureHeader, sig)

	resp, err := d.client.Do(req)
	if err != nil {
		// The error is CLASSIFIED, not echoed: a transport error carries the
		// URL, and last_status is served to the UI.
		if ctx.Err() != nil {
			return "failed: timeout after " + attemptTimeout.String(), false, false
		}
		// Client.Do's *url.Error repeats the whole URL, which Go redacts only the password of; the
		// log gets the cause under it.
		cause := err
		if ue, ok := errors.AsType[*url.Error](err); ok {
			cause = ue.Err
		}
		slog.Warn("webhooks: delivery attempt failed", "webhook", j.id, "event", j.event, //nolint:gosec // G706: structured slog fields, not string-built log injection
			"endpoint", redactEndpoint(j.url), "error", cause)
		return "failed: connection error", false, false
	}
	defer func() {
		_, _ = io.Copy(io.Discard, io.LimitReader(resp.Body, responseDrainLimit))
		_ = resp.Body.Close()
	}()

	if resp.StatusCode >= 200 && resp.StatusCode < 300 {
		return statusOK, true, false
	}
	return fmt.Sprintf("failed: HTTP %d", resp.StatusCode), false, false
}

// abandon counts a delivery cut short by shutdown, its ladder unfinished, as failed, and leaves the
// endpoint's row alone: the row says how the endpoint answers, a rollout or a drain ending a retry says
// nothing about that, and a failure on the row pages the endpoint until its next delivery.
func (d *Dispatcher) abandon() {
	d.m.WebhookDeliveries.WithLabelValues(resultFailed).Inc()
}

// record writes the terminal outcome: one metric increment and one endpoint-row
// update. A failed write is warned and dropped -- the delivery already
// happened, and there is nothing useful to retry.
func (d *Dispatcher) record(id, result, lastStatus string, reset bool) {
	d.m.WebhookDeliveries.WithLabelValues(result).Inc()

	ctx, cancel := context.WithTimeout(d.baseCtx, storeWriteTimeout)
	defer cancel()
	if err := d.store.UpdateWebhookDelivery(ctx, id, lastStatus, d.now().UTC(), reset); err != nil {
		slog.Warn("webhooks: recording a delivery outcome failed",
			"webhook", id, "error", err) //nolint:gosec // G706: structured slog fields, not string-built log injection
		return
	}
	select {
	case d.stateKick <- struct{}{}:
	default:
	}
}

// refreshState reads the endpoint rows into the per-endpoint gauges: failing while the row counts
// consecutive failures (the last outcome was a final failure, no success since), and the time of
// that outcome. Enabled endpoints only: an endpoint switched off or deleted reads not failing for
// stateRetired, then loses its series.
func (d *Dispatcher) refreshState(ctx context.Context) {
	d.stateMu.Lock()
	defer d.stateMu.Unlock()
	ctx, cancel := context.WithTimeout(ctx, storeWriteTimeout)
	defer cancel()
	hooks, err := d.store.ListWebhooks(ctx)
	if err != nil {
		if !d.stateOK.IsZero() && d.now().Sub(d.stateOK) > stateStaleAfter {
			d.dropState()
		}
		slog.Debug("webhooks: reading endpoint state failed", "error", err)
		return
	}
	now := d.now()
	d.stateOK = now
	seen := make(map[string]bool, len(hooks))
	for i := range hooks {
		h := &hooks[i]
		if !h.Enabled {
			continue
		}
		seen[h.ID] = true
		failing := 0.0
		if h.Failures > 0 {
			failing = 1
		}
		d.m.WebhookEndpointFailing.WithLabelValues(h.ID).Set(failing)
		// Whole seconds: the rules compare this value with itself across evaluations, and
		// VictoriaMetrics keeps about 12 significant digits of a float.
		if h.LastAttempt != nil {
			d.m.WebhookEndpointLastDelivery.WithLabelValues(h.ID).Set(float64(h.LastAttempt.Unix()))
		}
		d.exported[h.ID] = time.Time{}
	}
	for id, retired := range d.exported {
		switch {
		case seen[id]:
		case retired.IsZero():
			d.m.WebhookEndpointFailing.WithLabelValues(id).Set(0)
			d.exported[id] = now
		case now.Sub(retired) >= stateRetired:
			d.deleteState(id)
		}
	}
}

// dropState deletes every exported endpoint's series: what this replica read last is too old to
// export. Series are deleted one by one, never Reset: a scrape between a Reset and the sets would
// see an endpoint vanish for one scrape.
func (d *Dispatcher) dropState() {
	for id := range d.exported {
		d.deleteState(id)
	}
}

func (d *Dispatcher) deleteState(id string) {
	d.m.WebhookEndpointFailing.DeleteLabelValues(id)
	d.m.WebhookEndpointLastDelivery.DeleteLabelValues(id)
	delete(d.exported, id)
}

// Run keeps the per-endpoint gauges current until ctx is cancelled and then drains, so cmd/console
// can spawn it through the same helper every other background component uses and have wg.Wait cover
// the drain.
func (d *Dispatcher) Run(ctx context.Context) {
	t := time.NewTicker(stateInterval)
	defer t.Stop()
	for {
		d.refreshState(ctx)
		select {
		case <-ctx.Done():
			d.Close()
			return
		case <-t.C:
		case <-d.stateKick:
		}
	}
}

// Close stops the dispatcher: retries are abandoned immediately; idempotent, so Run and an explicit
// Close in a test cannot double-close.
func (d *Dispatcher) Close() {
	d.closeOnce.Do(func() {
		d.cancelRetry()

		done := make(chan struct{})
		go func() {
			d.inflight.Wait()
			close(done)
		}()
		select {
		case <-done:
		case <-time.After(drainBudget):
			slog.Warn("webhooks: shutdown budget expired with deliveries still in flight",
				"budget", drainBudget)
		}
		d.cancelBase()
	})
}

// redactEndpoint is the only form of an endpoint URL a log line may carry: scheme, host and port.
func redactEndpoint(raw string) string {
	return store.RedactURL(raw)
}

// subscribes reports whether h asked for this event.
func subscribes(h *store.Webhook, event string) bool {
	return slices.Contains(h.Events, event)
}

// sign builds the X-Kconmon-Signature value over the RAW body bytes -- the exact bytes on the wire.
func sign(secret, body []byte) string {
	mac := hmac.New(sha256.New, secret)
	mac.Write(body)
	return "sha256=" + hex.EncodeToString(mac.Sum(nil))
}

// jitter spreads d by +/-jitterFraction. math/rand is correct here and
// crypto/rand would not be: this is a scheduling decision, not a secret, and
// nothing about the delivery's security depends on it being unpredictable.
func jitter(d time.Duration) time.Duration {
	if d <= 0 {
		return 0
	}
	spread := 1 + jitterFraction*(2*mathrand.Float64()-1) //nolint:gosec // G404: retry spread, not a security decision
	return time.Duration(float64(d) * spread)
}

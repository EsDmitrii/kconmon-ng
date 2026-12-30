package store

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"
)

// validWebhookInput is the baseline every WebhookInput case below mutates one
// field of, so a failure names exactly the field under test.
func validWebhookInput() WebhookInput {
	return WebhookInput{
		Name:      "ops-slack",
		URL:       "https://hooks.example.test/services/abc",
		Events:    []string{WebhookEventIncidentCreated, WebhookEventIncidentResolved},
		SecretEnc: []byte{0x9e, 0x00, 0x01, 0xff, 0x7a},
		Enabled:   true,
	}
}

func TestWebhookInputValidateAcceptsWellFormed(t *testing.T) {
	cases := []struct {
		name string
		in   WebhookInput
	}{
		{"two events", validWebhookInput()},
		{"one event", func() WebhookInput {
			in := validWebhookInput()
			in.Events = []string{WebhookEventIncidentReopened}
			return in
		}()},
		{"all three events", func() WebhookInput {
			in := validWebhookInput()
			in.Events = []string{
				WebhookEventIncidentCreated,
				WebhookEventIncidentResolved,
				WebhookEventIncidentReopened,
			}
			return in
		}()},
		{"the two alert transitions", func() WebhookInput {
			in := validWebhookInput()
			in.Events = []string{WebhookEventAlertFired, WebhookEventAlertResolved}
			return in
		}()},
		{"an incident event and an alert event on one endpoint", func() WebhookInput {
			in := validWebhookInput()
			in.Events = []string{WebhookEventIncidentCreated, WebhookEventAlertFired}
			return in
		}()},
		{"http url", func() WebhookInput { in := validWebhookInput(); in.URL = "http://receiver.svc:8080/h"; return in }()},
		{"disabled", func() WebhookInput { in := validWebhookInput(); in.Enabled = false; return in }()},
		{"digits and hyphens in the name", func() WebhookInput {
			in := validWebhookInput()
			in.Name = "team-9-alerts"
			return in
		}()},
		{"max name", func() WebhookInput {
			in := validWebhookInput()
			in.Name = strings.Repeat("n", webhookNameMaxLen)
			return in
		}()},
		{"max secret", func() WebhookInput {
			in := validWebhookInput()
			in.SecretEnc = make([]byte, webhookSecretMaxLen)
			return in
		}()},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := tc.in
			if err := in.Validate(); err != nil {
				t.Errorf("Validate(%+v) = %v, want nil", tc.in, err)
			}
		})
	}
}

func TestWebhookInputValidateRejects(t *testing.T) {
	cases := []struct {
		name   string
		mutate func(*WebhookInput)
	}{
		{"empty name", func(in *WebhookInput) { in.Name = "" }},
		{"name over 64 bytes", func(in *WebhookInput) { in.Name = strings.Repeat("n", webhookNameMaxLen+1) }},
		{"uppercase name", func(in *WebhookInput) { in.Name = "Ops-Slack" }},
		{"underscore in the name", func(in *WebhookInput) { in.Name = "ops_slack" }},
		{"dot in the name", func(in *WebhookInput) { in.Name = "ops.slack" }},
		{"space in the name", func(in *WebhookInput) { in.Name = "ops slack" }},
		{"empty url", func(in *WebhookInput) { in.URL = "" }},
		{"scheme-less url", func(in *WebhookInput) { in.URL = "hooks.example.test/x" }},
		{"file url", func(in *WebhookInput) { in.URL = "file:///etc/passwd" }},
		{"gopher url", func(in *WebhookInput) { in.URL = "gopher://example.test/1" }},
		{"url over 2048 bytes", func(in *WebhookInput) {
			in.URL = "https://example.test/" + strings.Repeat("p", webhookURLMaxLen)
		}},
		{"nil events", func(in *WebhookInput) { in.Events = nil }},
		{"empty events", func(in *WebhookInput) { in.Events = []string{} }},
		{"unknown event", func(in *WebhookInput) { in.Events = []string{"alert.acknowledged"} }},
		{"one unknown among known", func(in *WebhookInput) {
			in.Events = []string{WebhookEventIncidentCreated, "incident.escalated"}
		}},
		{"duplicate event", func(in *WebhookInput) {
			in.Events = []string{WebhookEventIncidentCreated, WebhookEventIncidentCreated}
		}},
		{"nil secret", func(in *WebhookInput) { in.SecretEnc = nil }},
		{"empty secret", func(in *WebhookInput) { in.SecretEnc = []byte{} }},
		{"secret over 4096 bytes", func(in *WebhookInput) {
			in.SecretEnc = make([]byte, webhookSecretMaxLen+1)
		}},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			in := validWebhookInput()
			tc.mutate(&in)
			if err := in.Validate(); err == nil {
				t.Errorf("Validate(%+v) = nil, want an error", in)
			}
		})
	}
}

// TestWebhookEventsAreTheClosedSet pins the VALUES, not just the count; the literal strings here
// are deliberately NOT the constants.
func TestWebhookURLSchemeRejectionDoesNotEchoTheURL(t *testing.T) {
	// Slack and Telegram URLs carry their credential in the path, and the 422 detail goes back
	// to the caller and into import results.
	in := validWebhookInput()
	in.URL = "api.telegram.org/bot123456:EXAMPLE-TOKEN/sendMessage"
	err := in.Validate()
	if err == nil {
		t.Fatal("Validate accepted a URL without a scheme")
	}
	if strings.Contains(err.Error(), "EXAMPLE-TOKEN") {
		t.Errorf("rejection echoes the URL: %v", err)
	}
}

func TestWebhookEventsAreTheClosedSet(t *testing.T) {
	want := map[string]bool{
		"incident.created":  true,
		"incident.resolved": true,
		"incident.reopened": true,
		"alert.fired":       true,
		"alert.resolved":    true,
	}
	if len(webhookEvents) != len(want) {
		t.Fatalf("webhookEvents has %d entries, want %d: %v", len(webhookEvents), len(want), webhookEvents)
	}
	for ev := range want {
		if !webhookEvents[ev] {
			t.Errorf("webhookEvents is missing %q", ev)
		}
	}
	for _, got := range []string{
		WebhookEventIncidentCreated,
		WebhookEventIncidentResolved,
		WebhookEventIncidentReopened,
		WebhookEventAlertFired,
		WebhookEventAlertResolved,
	} {
		if !want[got] {
			t.Errorf("exported constant %q is not one of the five subscribable events", got)
		}
	}
}

// The Validate error is what an operator reads when the API rejects their events array; a message
// that still named only the three would send someone hunting for a bug that is not there.
func TestWebhookEventRejectionNamesEveryAcceptedValue(t *testing.T) {
	in := validWebhookInput()
	in.Events = []string{"alert.acknowledged"}
	err := in.Validate()
	if err == nil {
		t.Fatal("Validate accepted an unknown event")
	}
	for _, ev := range []string{
		"incident.created", "incident.resolved", "incident.reopened",
		"alert.fired", "alert.resolved",
	} {
		if !strings.Contains(err.Error(), ev) {
			t.Errorf("rejection message does not name %q: %v", ev, err)
		}
	}
}

func TestWebhookFormatValidation(t *testing.T) {
	telegram := func(chatID string) WebhookInput {
		in := validWebhookInput()
		in.Format = WebhookFormatTelegram
		in.URL = "https://api.telegram.example.com/bot123456:abc-DEF/sendMessage"
		in.ChatID = chatID
		return in
	}
	withFormat := func(format string) WebhookInput {
		in := validWebhookInput()
		in.Format = format
		return in
	}

	accepted := []struct {
		name string
		in   WebhookInput
	}{
		{"empty format reads as generic", withFormat("")},
		{"generic", withFormat(WebhookFormatGeneric)},
		{"slack", withFormat(WebhookFormatSlack)},
		{"alertmanager", withFormat(WebhookFormatAlertmanager)},
		{"telegram with a user chat id", telegram("123456789")},
		{"telegram with a supergroup chat id", telegram("-1001234567890")},
		{"telegram with a channel username", telegram("@ops_alerts")},
		{"telegram url with a query string", func() WebhookInput {
			in := telegram("42")
			in.URL += "?disable_notification=false"
			return in
		}()},
	}
	for _, tc := range accepted {
		t.Run("accepts/"+tc.name, func(t *testing.T) {
			in := tc.in
			if err := in.Validate(); err != nil {
				t.Errorf("Validate(%+v) = %v, want nil", tc.in, err)
			}
		})
	}

	rejected := []struct {
		name string
		in   WebhookInput
		// phrase is what the operator must read: the field the refusal is about.
		phrase string
	}{
		{"unknown format", withFormat("teams"), "format"},
		{"format in the wrong case", withFormat("Slack"), "format"},
		{"telegram without a chat id", telegram(""), "chatId"},
		{"telegram chat id that is neither a number nor a username", telegram("ops alerts"), "chatId"},
		{"telegram chat id with a bare @", telegram("@"), "chatId"},
		{"telegram chat id over the length bound", telegram(strings.Repeat("9", 21)), "chatId"},
		{"telegram chat id with a control character", telegram("42\n"), "chatId"},
		{"chat id on a slack endpoint", func() WebhookInput {
			in := withFormat(WebhookFormatSlack)
			in.ChatID = "42"
			return in
		}(), "chatId"},
		{"chat id on a generic endpoint", func() WebhookInput {
			in := withFormat("")
			in.ChatID = "42"
			return in
		}(), "chatId"},
		{"telegram url without the sendMessage method", func() WebhookInput {
			in := telegram("42")
			in.URL = "https://api.telegram.example.com/bot123456:abc-DEF"
			return in
		}(), "url"},
	}
	for _, tc := range rejected {
		t.Run("rejects/"+tc.name, func(t *testing.T) {
			in := tc.in
			err := in.Validate()
			if err == nil {
				t.Fatalf("Validate(%+v) = nil, want an error", tc.in)
			}
			if !strings.HasPrefix(err.Error(), "store: webhook: ") {
				t.Errorf("error %q lacks the prefix httpapi maps to 422", err)
			}
			if !strings.Contains(err.Error(), tc.phrase) {
				t.Errorf("error %q does not name %q", err, tc.phrase)
			}
		})
	}
}

// The web form routes a 422 to a field by the first phrase it finds, so a chatId refusal must not
// name the url and a url refusal must not name chatId.
func TestWebhookFormatRefusalsNameOneField(t *testing.T) {
	in := validWebhookInput()
	in.Format = "teams"
	err := in.Validate()
	if err == nil {
		t.Fatal("Validate accepted an unknown format")
	}
	for _, f := range []string{"generic", "slack", "telegram", "alertmanager"} {
		if !strings.Contains(err.Error(), f) {
			t.Errorf("format rejection does not name %q: %v", f, err)
		}
	}

	in = validWebhookInput()
	in.Format = WebhookFormatTelegram
	in.URL = "https://api.telegram.example.com/bot1:x/sendMessage"
	err = in.Validate()
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "url") {
		t.Errorf("missing chatId refusal = %v, want one that does not mention the url", err)
	}

	in.ChatID = "42"
	in.URL = "https://api.telegram.example.com/bot1:x/getMe"
	err = in.Validate()
	if err == nil || strings.Contains(strings.ToLower(err.Error()), "chatid") {
		t.Errorf("telegram url refusal = %v, want one that does not mention chatId", err)
	}
}

// TestWebhookSecretIsOpaqueToValidation is the layering claim migration 00006 and
// WebhookInput.SecretEnc both make; arbitrary binary -- NUL bytes.
func TestWebhookSecretIsOpaqueToValidation(t *testing.T) {
	for _, secret := range [][]byte{
		{0x00},
		{0xff, 0xfe, 0xfd},
		{0x00, 0x00, 0x00, 0x00},
		[]byte("\x80\x81not-utf8"),
	} {
		in := validWebhookInput()
		in.SecretEnc = secret
		if err := in.Validate(); err != nil {
			t.Errorf("Validate rejected opaque ciphertext %v: %v", secret, err)
		}
	}
}

// TestWebhookMalformedIDIsNotFoundWithoutTouchingPgx mirrors the annotation
// readers' pre-check across every id-taking method. NIL pool, so a clean
// return proves no round trip was attempted.
func TestWebhookMalformedIDIsNotFoundWithoutTouchingPgx(t *testing.T) {
	db := &DB{}
	ctx := context.Background()

	for _, id := range []string{"", "not-a-uuid", "../../etc/passwd", "1234", "%00"} {
		t.Run(id, func(t *testing.T) {
			if _, err := db.GetWebhook(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Errorf("GetWebhook(%q) err = %v, want ErrNotFound", id, err)
			}
			if err := db.DeleteWebhook(ctx, id); !errors.Is(err, ErrNotFound) {
				t.Errorf("DeleteWebhook(%q) err = %v, want ErrNotFound", id, err)
			}
			if _, err := db.UpdateWebhook(ctx, id, validWebhookInput()); !errors.Is(err, ErrNotFound) {
				t.Errorf("UpdateWebhook(%q) err = %v, want ErrNotFound", id, err)
			}
			if err := db.UpdateWebhookDelivery(ctx, id, "200", time.Now(), true); !errors.Is(err, ErrNotFound) {
				t.Errorf("UpdateWebhookDelivery(%q) err = %v, want ErrNotFound", id, err)
			}
		})
	}
}

// TestUpdateWebhookValidatesBeforeTheIDPreCheck asserts a bad payload is reported as a validation
// error rather than as a miss.
func TestUpdateWebhookValidatesBeforeTheIDPreCheck(t *testing.T) {
	db := &DB{}
	in := validWebhookInput()
	in.URL = "file:///etc/passwd"

	_, err := db.UpdateWebhook(context.Background(), "not-a-uuid", in)
	if err == nil {
		t.Fatal("UpdateWebhook(bad url) = nil, want a validation error")
	}
	if errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateWebhook reported %v, want the url error rather than a miss", err)
	}
}

// TestUpdateWebhookDeliveryBoundsItsInputs asserts the two delivery-outcome
// bounds are applied before the id pre-check, for the same reason. NIL pool.
func TestUpdateWebhookDeliveryBoundsItsInputs(t *testing.T) {
	db := &DB{}
	ctx := context.Background()
	id := "3f1d1a2f-6f8e-4a3a-9a0e-7f3f9d0f1c22"

	err := db.UpdateWebhookDelivery(ctx, id, strings.Repeat("s", webhookLastStatusMaxLen+1), time.Now(), true)
	if err == nil {
		t.Error("UpdateWebhookDelivery(over-long status) = nil, want the bound to reject it")
	}
	if errors.Is(err, ErrNotFound) {
		t.Errorf("UpdateWebhookDelivery reported %v, want a length error rather than a miss", err)
	}

	/* The negative-count guard is GONE because the count itself is gone from the signature: the
	   UPDATE derives it from the row (`failures + 1`, or 0 on reset), so a caller cannot supply one
	   at all — valid or otherwise. That is what stopped overlapping deliveries writing the same
	   enqueue-time snapshot back over each other. */
}

// TestCreateWebhookValidatesBeforeTouchingPgx asserts validation runs before
// the INSERT. NIL pool, so a clean return proves it.
func TestCreateWebhookValidatesBeforeTouchingPgx(t *testing.T) {
	db := &DB{}
	if _, err := db.CreateWebhook(context.Background(), WebhookInput{}); err == nil {
		t.Error("CreateWebhook(zero input) = nil error, want a validation error")
	}
}

package store

import (
	"strings"
	"testing"
)

func TestRedactURL(t *testing.T) {
	for raw, want := range map[string]string{
		"https://api.telegram.org/bot1:tok/sendMessage": "https://api.telegram.org/…",
		"https://hooks.slack.com/services/T/B/x":        "https://hooks.slack.com/…",
		"https://h.example.com:8443/?token=x":           "https://h.example.com:8443/…",
		"https://h.example.com#frag":                    "https://h.example.com/…",
		"https://h.example.com/":                        "https://h.example.com",
		"http://h.example.com":                          "http://h.example.com",
		"https://user:pw@h.example.com":                 "https://h.example.com/…",
		"not a url":                                     "(unparseable url)",
	} {
		if got := RedactURL(raw); got != want {
			t.Errorf("RedactURL(%q) = %q, want %q", raw, got, want)
		}
	}
}

func TestKeepWebhookURL(t *testing.T) {
	tg := &Webhook{Format: WebhookFormatTelegram, URL: "https://api.telegram.org/bot1:tok/sendMessage"}
	if got := KeepWebhookURL(tg, "https://api.telegram.org/…"); got != tg.URL {
		t.Errorf("the shown form = %q, want the stored url", got)
	}
	if got := KeepWebhookURL(tg, "https://api.telegram.org/bot2:new/sendMessage"); !strings.Contains(got, "bot2") {
		t.Errorf("a new url = %q, want it", got)
	}
	if got := KeepWebhookURL(tg, "https://other.example.com/…"); got != "https://other.example.com/…" {
		t.Errorf("another host's redacted form = %q, want it as sent (Validate refuses it)", got)
	}
	// Every format is shown masked: a generic URL's token query is kept the same way.
	gen := &Webhook{Format: WebhookFormatGeneric, URL: "https://h.example.com/hook?token=x"}
	if got := KeepWebhookURL(gen, "https://h.example.com/…"); got != gen.URL {
		t.Errorf("generic shown form = %q, want the stored url", got)
	}
	// A URL with nothing after the host is shown as it is; sending it back is no change.
	bare := &Webhook{Format: WebhookFormatGeneric, URL: "https://h.example.com"}
	if got := KeepWebhookURL(bare, "https://h.example.com"); got != bare.URL {
		t.Errorf("bare = %q", got)
	}
}

func TestValidateRefusesARedactedURL(t *testing.T) {
	in := validWebhookInput()
	in.URL = "https://hooks.slack.com/…"
	err := in.Validate()
	if err == nil || !strings.Contains(err.Error(), "url") {
		t.Fatalf("Validate = %v, want a refusal naming the url", err)
	}
}

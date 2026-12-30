package store

import (
	"net/url"
	"testing"
)

func FuzzWebhookDisplay(f *testing.F) {
	f.Add("alerts.example", "hook", "token", "new")
	f.Add("[2001:db8::1]:8443", "/", "?", "")
	f.Fuzz(func(t *testing.T, host, path, query, edit string) {
		if len(host)+len(path)+len(query)+len(edit) > 8192 {
			t.Skip()
		}
		raw := "https://" + host + "/" + url.PathEscape(path) + "?token=" + url.QueryEscape(query)
		u, err := url.Parse(raw)
		if err != nil || u.Host == "" || u.Host != host {
			t.Skip()
		}
		stored := &Webhook{URL: raw}
		shown := WebhookURLForDisplay(raw)
		if shown != "https://"+host+"/…" {
			t.Fatal("unexpected display URL")
		}
		if KeepWebhookURL(stored, shown) != raw {
			t.Fatal("unchanged display lost original URL")
		}
		if edit != shown && KeepWebhookURL(stored, edit) != edit {
			t.Fatal("edited URL was replaced")
		}
	})
}

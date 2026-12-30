package main

import (
	"bytes"
	"context"
	"errors"
	"log/slog"
	"strings"
	"testing"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

type fakeRuleLister struct {
	rows []store.AlertRule
	err  error
}

func (f fakeRuleLister) ListAlertRules(context.Context, bool) ([]store.AlertRule, error) {
	return f.rows, f.err
}

// A chart upgrade can take the alert name of a rule saved before it: the console says so at start,
// once per rule, and counts disabled rules too (re-enabling one would bring the clash back).
func TestWarnChartNameConflictsAtStart(t *testing.T) {
	var buf bytes.Buffer
	log := slog.New(slog.NewTextHandler(&buf, nil))
	rows := []store.AlertRule{
		{ID: "r1", Name: "node lost", Enabled: true},
		{ID: "r2", Name: "pair udp loss", Enabled: true},
		{ID: "r3", Name: "ZoneLossHigh", Enabled: false},
	}
	if n := warnChartNameConflicts(t.Context(), log, fakeRuleLister{rows: rows}); n != 2 {
		t.Errorf("warnChartNameConflicts = %d, want 2", n)
	}
	out := buf.String()
	if strings.Count(out, "level=WARN") != 2 {
		t.Errorf("log:\n%s\nwant two WARN lines", out)
	}
	for _, want := range []string{"NodeLost", "ZoneLossHigh", "r1", "r3"} {
		if !strings.Contains(out, want) {
			t.Errorf("log:\n%s\nwant %q", out, want)
		}
	}
	if strings.Contains(out, "r2") {
		t.Errorf("log:\n%s\nnames a rule with a free alert name", out)
	}

	buf.Reset()
	if n := warnChartNameConflicts(t.Context(), log, fakeRuleLister{err: errors.New("db down")}); n != 0 {
		t.Errorf("warnChartNameConflicts on a list error = %d, want 0", n)
	}
	if !strings.Contains(buf.String(), "db down") {
		t.Errorf("a failed check must say so, log:\n%s", buf.String())
	}
}

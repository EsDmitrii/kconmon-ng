package main

import (
	"context"
	"log/slog"

	"github.com/EsDmitrii/kconmon-ng/internal/console/store"
)

type alertRuleLister interface {
	ListAlertRules(ctx context.Context, enabledOnly bool) ([]store.AlertRule, error)
}

// warnChartNameConflicts checks the saved rules against the chart's alert names once at start. The
// rules keep syncing; the API marks them and this log line is what an upgrade leaves behind.
func warnChartNameConflicts(ctx context.Context, log *slog.Logger, rules alertRuleLister) int {
	rows, err := rules.ListAlertRules(ctx, false)
	if err != nil {
		log.Warn("could not check saved alert rules against the chart's alert names", "error", err)
		return 0
	}
	conflicts := store.ChartNameConflicts(rows)
	for _, c := range conflicts {
		log.Warn("saved alert rule takes an alert name the chart reserves; rename it in the alert-rule builder",
			"rule", c.Name, "id", c.ID, "alert", c.Alert)
	}
	return len(conflicts)
}

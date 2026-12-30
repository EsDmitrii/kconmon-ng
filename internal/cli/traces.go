package cli

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/url"
	"time"

	"github.com/spf13/cobra"

	"github.com/EsDmitrii/kconmon-ng/internal/checker/trace"
	"github.com/EsDmitrii/kconmon-ng/internal/model"
)

func newTracesCmd(opts *globalOptions) *cobra.Command {
	var node string
	var since time.Duration
	var text bool
	cmd := &cobra.Command{
		Use:   "traces",
		Short: "List the episode traces the agents took",
		Long: `List the traces the agents took on their own when a target turned lossy (uplink
loss, a peer losing packets or failing TCP), and the reverse traces the
controller asked for. Each is mtr's report: 1000-byte probes, 200 cycles at 1s
by default, the shape a provider asks for (mtr -s 1000 -r -c 200).

The controller keeps the recent traces in memory; a controller restart starts
the list over. --text prints each trace as its report with a three-line header,
ready to attach to a ticket as it is.`,
		Example: `  kubectl kconmon traces --node adm-kuber-10 --since 2h
  kubectl kconmon traces --node adm-kuber-10 --since 2h --text
  kubectl kconmon traces -o json | jq '.traces[] | select(.trigger.kind=="gateway")'`,
		Args: cobra.NoArgs,
		RunE: func(cmd *cobra.Command, _ []string) error {
			if err := opts.validateOutput(); err != nil {
				return err
			}
			if since < 0 {
				return fmt.Errorf("--since %s: want a positive duration", since)
			}
			var from time.Time
			if since > 0 {
				from = time.Now().Add(-since)
			}
			return withClient(cmd.Context(), opts, func(ctx context.Context, c *Client) error {
				list, raw, err := c.Traces(ctx, node, from)
				if err != nil {
					return err
				}
				switch {
				case opts.output == "json":
					return writeJSON(cmd.OutOrStdout(), raw)
				case text:
					return formatTraceTexts(cmd.OutOrStdout(), list.Traces)
				default:
					return formatTraces(cmd.OutOrStdout(), list.Traces)
				}
			})
		},
	}
	f := cmd.Flags()
	f.StringVar(&node, "node", "", "only traces taken from this node")
	f.DurationVar(&since, "since", 0, "only traces started within this long ago, e.g. 2h (default: all the controller holds)")
	f.BoolVar(&text, "text", false, "print each trace as mtr's report with its header")
	return cmd
}

// TraceList is the body of GET /api/v1/traces.
type TraceList struct {
	Traces []model.TraceReport `json:"traces"`
}

// Traces fetches the leader's episode traces of node (all when empty) started at or after since
// (all when zero). Node travels as an escaped query value on our own port-forward.
func (c *Client) Traces(ctx context.Context, node string, since time.Time) (*TraceList, []byte, error) {
	q := url.Values{}
	if node != "" {
		q.Set("node", node)
	}
	if !since.IsZero() {
		q.Set("since", since.UTC().Format(time.RFC3339))
	}
	path := "/api/v1/traces"
	if len(q) > 0 {
		path += "?" + q.Encode()
	}
	raw, err := c.get(ctx, path)
	if err != nil {
		return nil, nil, err
	}
	var list TraceList
	if err := json.Unmarshal(raw, &list); err != nil {
		return nil, nil, fmt.Errorf("decoding traces: %w", err)
	}
	return &list, raw, nil
}

func formatTraces(w io.Writer, reps []model.TraceReport) error {
	if len(reps) == 0 {
		_, err := fmt.Fprintln(w, "No traces.")
		return err
	}
	tw := newTabWriter(w)
	if _, err := fmt.Fprintln(tw, "STARTED\tSOURCE\tDESTINATION\tMODE\tTRIGGER\tLOSS\tID"); err != nil {
		return err
	}
	for i := range reps {
		r := &reps[i]
		if _, err := fmt.Fprintf(tw, "%s\t%s\t%s\t%s\t%s\t%s\t%s\n",
			r.Start.UTC().Format(time.RFC3339), r.SourceNode, traceDestination(&r.Destination),
			r.Mode+"/"+r.NetworkMode, traceTrigger(&r.Trigger), destinationLoss(r), r.ID); err != nil {
			return err
		}
	}
	return tw.Flush()
}

func traceDestination(d *model.TraceDestination) string {
	if d.Name == "" || d.Name == d.Address {
		return d.Kind + " " + d.Address
	}
	return d.Kind + " " + d.Name + " (" + d.Address + ")"
}

func traceTrigger(t *model.TraceTrigger) string {
	what := t.Kind
	if t.Target != "" {
		what += " " + t.Target
	}
	if t.Detail != "" {
		return what + " " + t.Detail
	}
	if t.LossRatio > 0 {
		return what + " " + humanizePct(t.LossRatio)
	}
	return what
}

// destinationLoss is the loss of the trace's last hop when the destination answered.
func destinationLoss(r *model.TraceReport) string {
	if !r.Reached || len(r.Hops) == 0 {
		return "unreached"
	}
	return humanizePct(r.Hops[len(r.Hops)-1].LossRatio)
}

func formatTraceTexts(w io.Writer, reps []model.TraceReport) error {
	for i := range reps {
		if i > 0 {
			if _, err := fmt.Fprintln(w); err != nil {
				return err
			}
		}
		if _, err := fmt.Fprintf(w, "# %s\n%s", reps[i].ID, trace.Text(&reps[i])); err != nil {
			return err
		}
	}
	return nil
}

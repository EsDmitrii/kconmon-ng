package cli

import (
	"context"
	"fmt"
	"time"

	"github.com/spf13/cobra"
)

func newCheckCmd(opts *globalOptions) *cobra.Command {
	var (
		checkType string
		plane     string
		timeout   time.Duration
	)

	cmd := &cobra.Command{
		Use:   "check SRC DST",
		Short: "Run a one-shot connectivity diagnostic from SRC node to DST node",
		Long: `Dispatch a single diagnostic from the agent on the SRC node towards the DST
node, wait for the result, and print a one-line verdict plus the measured
numbers (RTT, loss, jitter or path MTU, depending on --type).

SRC and DST are Kubernetes node names (as shown by 'kubectl kconmon
topology'). For --type dns and --type http the probe runs the checker's
configured targets from the SRC node and DST is ignored. --type pmtu sends
full-size datagrams with DF set and reports the largest one that crosses the
pair; a black hole exits 2 like any failed check.

The wait is server-side: --timeout is passed to the controller (capped at
120s there); the client allows a small extra margin on top. Exit code is 2
when the check ran to completion but reported failure, so scripts can
distinguish "network broken" (2) from "couldn't ask" (1).`,
		Example: `  # ICMP is the default type
  kubectl kconmon check worker-3 worker-7

  # Specific protocol, longer wait
  kubectl kconmon check worker-3 worker-7 --type udp --timeout 90s

  # Path MTU: does a full-size datagram cross, and how big may it be
  kubectl kconmon check worker-3 worker-7 --type pmtu

  # DNS health as seen from one node (DST ignored, use any node name)
  kubectl kconmon check worker-3 worker-3 --type dns

  # In scripts: raw JSON on stdout, act on the exit code
  kubectl kconmon check a b --type tcp -o json > result.json || alert`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.validateOutput(); err != nil {
				return err
			}
			if plane != "pod" {
				return fmt.Errorf("invalid --plane %q: agents probe the pod network only", plane)
			}
			req := DiagnosticsRequest{
				Source:      args[0],
				Destination: args[1],
				Type:        checkType,
				Plane:       plane,
			}
			return withClient(cmd.Context(), opts, func(ctx context.Context, c *Client) error {
				res, raw, err := c.Diagnostics(ctx, req, timeout)
				if err != nil {
					return err
				}
				if opts.output == "json" {
					if err := writeJSON(cmd.OutOrStdout(), raw); err != nil {
						return err
					}
				} else if err := formatCheck(cmd.OutOrStdout(), res); err != nil {
					return err
				}
				if !res.Success {
					// Signals exit code 2 without printing anything extra.
					return fmt.Errorf("%s check %s -> %s failed: %w",
						req.Type, req.Source, req.Destination, errCheckFailed)
				}
				return nil
			})
		},
	}

	cmd.Flags().StringVar(&checkType, "type", "icmp", "check type: icmp|tcp|udp|pmtu|dns|http")
	cmd.Flags().StringVar(&plane, "plane", "pod", "network plane to test; pod is the only one agents probe")
	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "diagnostic timeout (controller caps at 120s)")
	return cmd
}

// An mtr of n cycles needs about n seconds plus the last probe's wait (as the controller counts it).
// The controller takes at most 100 cycles, so the longest trace still fits its 120s timeout.
const (
	mtrMaxCycles  = 100
	mtrCycleTime  = time.Second
	mtrCycleSlack = 5 * time.Second
	mtrTimeoutCap = 120 * time.Second
)

func newMTRCmd(opts *globalOptions) *cobra.Command {
	var timeout time.Duration
	var cycles int

	cmd := &cobra.Command{
		Use:   "mtr SRC DST",
		Short: "Run an MTR-style per-hop trace from SRC node to DST node",
		Long: `Trace the path from the SRC node's agent to the DST node's agent and print
per-hop RTT and loss. Hops that do not answer TTL-expired probes show as
'*' with 100% loss — common for bridges/overlay devices and not by itself a
problem; the verdict is the final hop reaching the destination.

Unlike the automatic MTR that fires when a scheduled probe fails, this
on-demand trace bypasses the per-pair cooldown and runs immediately.`,
		Example: `  kubectl kconmon mtr worker-3 worker-7
  kubectl kconmon mtr worker-3 worker-7 -o json | jq '.details.hops'`,
		Args: cobra.ExactArgs(2),
		RunE: func(cmd *cobra.Command, args []string) error {
			if err := opts.validateOutput(); err != nil {
				return err
			}
			if cycles < 0 || cycles > mtrMaxCycles {
				return fmt.Errorf("--cycles must be 1..%d", mtrMaxCycles)
			}
			req := DiagnosticsRequest{
				Source:      args[0],
				Destination: args[1],
				Type:        "mtr",
				Cycles:      cycles,
			}
			// More cycles need a longer wait; an explicit --timeout is the caller's to keep.
			if need := time.Duration(cycles)*mtrCycleTime + mtrCycleSlack; cycles > 0 && !cmd.Flags().Changed("timeout") && need > timeout {
				timeout = min(need, mtrTimeoutCap)
			}
			return withClient(cmd.Context(), opts, func(ctx context.Context, c *Client) error {
				res, raw, err := c.Diagnostics(ctx, req, timeout)
				if err != nil {
					return err
				}
				if opts.output == "json" {
					if err := writeJSON(cmd.OutOrStdout(), raw); err != nil {
						return err
					}
				} else if err := formatMTR(cmd.OutOrStdout(), res); err != nil {
					return err
				}
				if !res.Success {
					return fmt.Errorf("mtr %s -> %s failed: %w",
						req.Source, req.Destination, errCheckFailed)
				}
				return nil
			})
		},
	}

	cmd.Flags().DurationVar(&timeout, "timeout", 60*time.Second, "trace timeout (controller caps at 120s)")
	cmd.Flags().IntVar(&cycles, "cycles", 0, "trace cycles, 1..100 (default 10); the timeout grows to fit unless --timeout is set")
	return cmd
}

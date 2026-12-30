# Rule budget for 3.0.0

The budget applies to the all-on alert-sim render at 15s resolution and a
30s evaluation interval. It bounds expression size and the dependencies of
each alert. It does not set the evaluation interval, the pending period, or
the time allowed for queries. The independent 15,872-byte query limit and
the performance and episode tests still apply.

The previous measured file had SHA-256
`284414f0895f131379241d3cb7a16d8eb671b74d39e540132bda07a44442488c`.
The release retains the same 67 recording rules and the same 22 permitted
self-readers. All 30 alerts have individual ceilings at their measured
sizes. Seven ceilings decreased, six stayed unchanged and seventeen grew.
The old card allowances have been consumed. Task names still select the
same cards, with no second allowance for the merged work.

## Changes in expression size

| Alert | Previous bytes | 3.0.0 bytes | Behavior to preserve |
| --- | ---: | ---: | --- |
| ClusterNetworkDegraded | 2534 | 2841 | Check two fully armed evaluations before accepting late members. |
| ClusterNetworkDown | 3107 | 4181 | Use old pairs only if all fresh pairs are missing. Collapse the presence check to avoid matching two full matrices. |
| DNSChecksFailing | 8177 | 10206 | Distinguish a missing scrape from flat failure counters. Keep the historical count inline across gaps in recording rules. |
| DNSFailingClusterWide | 5622 | 7044 | Count registered nodes and preserve the population used at each point in the lookback. |
| ExternalChecksFailing | 7137 | 9443 | Check two samples of the same probe across pod replacement. |
| ExternalTargetDown | 4755 | 6117 | Match the failing sources with the observed population during a scrape gap. |
| KconmonAgentUnresponsive | 2411 | 2582 | Apply both incoming TCP thresholds and exclude uplink loss, starvation and the end of a TCP-wide incident. |
| KconmonAgentsMissing | 1171 | 1525 | Distinguish a missed fleet write from zero and a single departure from repeated departures. |
| KconmonControllerNotScraped | 808 | 1049 | Check the complete cluster-down window before suppressing the alert. |
| NodeLost | 5280 | 8039 | Preserve ownership across node and group recovery. |
| NodeNetworkDegraded | 3033 | 8776 | Resume pending after a recording gap only with independent evidence of loss. |
| NodeNetworkDown | 9031 | 9706 | Preserve the node through group handover and respect the flapping state. |
| NodesUnreachable | 1979 | 7481 | Verify the completed timer before transferring the remaining node to the group. |
| PathMTUBlackHole | 4995 | 5178 | Use the fallback only when the aligned fleet has no samples. |
| TCPChecksFailing | 5291 | 5422 | Keep policy recovery separate from a scrape interruption. |
| ZonePartition | 2767 | 3057 | Distinguish partial recovery from the absence of all fresh pairs. |
| ZonePathMTUBlackHole | 3761 | 3874 | Test fleet freshness before applying zone filters. Scale rates before summing to keep 36/360 at the threshold. |

## Dependency depth and windows

Only NodesUnreachable gains a level, from 9 to 10. During the handover at
fine resolution, the previous nodes_unreachable:bool samples distinguish a
completed timer from an interrupted one. With a 2m pending period the rule
requires five positive evaluations. A trailing zero is allowed only after
the required run. See nu-gap.yaml for missing and interrupted samples.

The render uses 61 distinct windows, up from 54. The added windows are:

- `12m` and `7m` for evidence before a gap in node degradation records.
- `1h:1h` and `30m:5m` for coverage and changes in the zone baseline.
- `30s` for a counter change on pod replacement and recent agent health.
- `3m30s` for pair recovery and prior uplink degradation.
- `6m45s` and `6m45s:30s` to validate a single agent departure.

The node episode fall record no longer reads `7m:30s`.

## Review procedure

Use the budget from the base revision. Only a base that predates the
budget file uses the pinned bootstrap digest in hack/gate.py. Check new
behavior against both engines before accepting any future delta. Compare
first firing, resolution and gaps between owners independently of query
duration. A faster expression can still delay a page by one evaluation.

CI also checks a digest of the parsed budget in
`test_budget_limits.py::BudgetLimits.test_approved_budget`. Rebuilding
`state-budget.yaml` from the current render alone cannot approve a change.
Review the diff, including card assignments, and document the reason for
each change here. After approval, update the expected digest in that test
and run `python3 hack/rules-test/test_budget_limits.py` from the repository
root. Keep the bootstrap digest in `hack/gate.py` tied to the initial file.

import { mergeTimeline, type RankedCause, type SignalSample, type TimelineEntry, type TimelineKind } from "./investigation";
import type {
  Alert,
  Annotation,
  AuditEntry,
  Incident,
  K8sEvent,
  LiveEvent,
  MaintenanceWindow,
  PathSnapshot,
  PinnedRef,
  PromResult,
  RunDetail,
} from "./types";
import { PROTOCOLS } from "./types";
import { getIncidents, scanIncidents } from "./api";
import { stampFull, type Locale, type Translate } from "./i18n";
import { enT, investigationSourcesDict, type InvestigationSourcesKey } from "./i18n/dict/investigation-sources";
import { METRICS_PREFIX } from "./matrix-promql";
import { PAIR_ARROW, escapeLabelValue, normalizePairInput } from "./utils";

/** T is this module's translator, spelled once. Every function that renders a
 *  sentence takes one as an OPTIONAL TRAILING parameter defaulting to `enT`,
 *  which is what keeps every existing call, fixture and English assertion
 *  answering the same bytes — the shape pages/alerting.tsx's parsePromDuration
 *  and pages/settings.tsx's parseBundle already use. */
type T = Translate<InvestigationSourcesKey>;

/**
 * investigation-sources.ts — the PURE half of Investigation Mode's page: the scope vocabulary and
 * its URL encoding.
 */

/* ── the scope vocabulary ───────────────────────────────────────────────── */

export type ScopeKind = "pair" | "node" | "target" | "zone-pair" | "cluster";

export const SCOPE_KINDS: ScopeKind[] = ["pair", "node", "target", "zone-pair", "cluster"];

/** PAIR_SEPARATOR is U+2192, the SAME arrow internal/console/events/
 *  live_event.go's pairScope and pages/pair-card.tsx's pairScope use. It is not
 *  cosmetic: a pair investigation filters GET /api/v1/events by exact scope
 *  equality, so a hyphen-arrow here would silently match nothing — which is why
 *  everything a HUMAN types goes through lib/utils.ts's normalizePairInput
 *  first, and why this constant is that module's arrow rather than a second
 *  copy of it. */
export const PAIR_SEPARATOR = PAIR_ARROW;

export interface InvestigationScope {
  kind: ScopeKind;
  /** node name | target name | source node | source zone. "" for cluster. */
  a: string;
  /** destination node | destination zone. "" for the single-object kinds. */
  b: string;
}

export interface InvestigationParams extends InvestigationScope {
  from: Date;
  to: Date;
}

export const DEFAULT_RANGE_SECONDS = 60 * 60;

export const RANGE_PRESETS = [
  { value: "15m", label: "15m", seconds: 15 * 60 },
  { value: "1h", label: "1h", seconds: 60 * 60 },
  { value: "6h", label: "6h", seconds: 6 * 60 * 60 },
  { value: "custom", label: "Custom", seconds: 0 },
] as const;

export type RangePreset = (typeof RANGE_PRESETS)[number]["value"];

function parseInstant(raw: string | null): Date | null {
  if (!raw) return null;
  const d = new Date(raw);
  return Number.isNaN(d.getTime()) ? null : d;
}

/**
 * MAX_TIME_MS is the widest instant a Date can hold (ECMA-262's ±8.64e15).
 *
 * One millisecond past it is an Invalid Date, and an Invalid Date is not a quiet
 * value on this page: every `toISOString()` it reaches THROWS RangeError, and
 * this page calls that on `params.from`/`params.to` to build its react-query
 * key, its permalink and its export payload. A thrown key is a blank page.
 */
export const MAX_TIME_MS = 8_640_000_000_000_000;

/**
 * shiftInstant moves an instant by `deltaMs` and CLAMPS the result back into the
 * representable range.
 *
 * `?from=+275760-09-13T00:00:00.000Z` — the top of the calendar, and a perfectly
 * ordinary thing to find in a hand-edited permalink — parses fine and then
 * derives `to = from + 1h`, which overflows to Invalid; the page rendered
 * nothing at all rather than saying anything. `?to=-271821-04-20T…` is the same
 * fact at the other end. Clamping keeps the arithmetic TOTAL, which is the
 * property parseInvestigationParams already promises: the degenerate window that
 * comes out (both edges on one instant) is then refused by commitWindow with a
 * sentence, which is what a link naming the end of time deserves.
 */
export function shiftInstant(base: Date, deltaMs: number): Date {
  const ms = base.getTime() + deltaMs;
  if (!Number.isFinite(ms)) return new Date(deltaMs < 0 ? -MAX_TIME_MS : MAX_TIME_MS);
  return new Date(Math.min(Math.max(ms, -MAX_TIME_MS), MAX_TIME_MS));
}

/**
 * parseInvestigationParams resolves a query string into the investigation it names; it is TOTAL:
 * every malformed input degrades to something the page can actually fetch rather than to an error
 * state.
 */
export function parseInvestigationParams(search: string, now: Date): InvestigationParams {
  const qs = new URLSearchParams(search);
  const rawKind = qs.get("kind") ?? "";
  const kind = (SCOPE_KINDS as string[]).includes(rawKind) ? (rawKind as ScopeKind) : "cluster";

  /* Normalised because a permalink is hand-EDITED as often as it is copied, and
     U+2192 is on no keyboard: `?scope=node-a->node-b` used to parse as one node
     called "node-a->node-b" with an empty peer, and the page then framed an
     investigation nobody had asked for without a word about it. */
  const rawScope = normalizePairInput(qs.get("scope") ?? "");
  let a = "";
  let b = "";
  if (kind === "pair" || kind === "zone-pair") {
    const i = rawScope.indexOf(PAIR_SEPARATOR);
    if (i === -1) a = rawScope;
    else {
      a = rawScope.slice(0, i);
      b = rawScope.slice(i + PAIR_SEPARATOR.length);
    }
  } else if (kind !== "cluster") {
    a = rawScope;
  }

  const parsedFrom = parseInstant(qs.get("from"));
  const parsedTo = parseInstant(qs.get("to"));
  const span = DEFAULT_RANGE_SECONDS * 1000;
  /* Both derivations go through shiftInstant: the parsed edge may sit at the very
     top or bottom of the calendar, and an hour either side of that is Invalid. */
  const to = parsedTo ?? (parsedFrom ? shiftInstant(parsedFrom, span) : now);
  const from = parsedFrom ?? shiftInstant(to, -span);

  return { kind, a, b, from, to };
}

/**
 * ignoredInvestigationParams names every parameter the URL carried that
 * parseInvestigationParams then THREW AWAY. The parser is total on purpose — a
 * `?kind=galaxy` renders the cluster rather than an error page — but total and
 * SILENT are two different things: an operator who mistyped a parameter got a
 * plausible default and no way to know their link was not being honoured
 * (QA scope 3, finding #14). Same contract lib/timemachine.tsx keeps for `?at=`,
 * which warns and then cleans the URL.
 *
 * Returned in URL order and empty for every well-formed link, including the bare
 * one: a default that was never overridden is not an ignored parameter.
 */
export function ignoredInvestigationParams(search: string): string[] {
  const qs = new URLSearchParams(search);
  const out: string[] = [];
  const rawKind = qs.get("kind");
  const kindOk = rawKind === null || (SCOPE_KINDS as string[]).includes(rawKind);
  if (!kindOk) out.push("kind");
  const rawScope = qs.get("scope");
  /* A scope is only ignored when the kind that survived has nowhere to put it:
     the cluster names no object. A scope alongside an unparseable kind is
     dropped for exactly that reason, so it is reported too. */
  if (rawScope !== null && rawScope !== "" && (kindOk ? rawKind === null || rawKind === "cluster" : true)) {
    out.push("scope");
  }
  for (const key of ["from", "to"] as const) {
    const raw = qs.get(key);
    if (raw !== null && parseInstant(raw) === null) out.push(key);
  }
  return out;
}

/**
 * exportFileName is the download's name. The instant is ISO with its COLONS
 * REPLACED (QA scope 3, finding #20): a colon is a path separator on classic
 * macOS, illegal in a Windows filename, and browsers silently mangle or refuse
 * such a download rather than saying so.
 */
export function exportFileName(from: Date): string {
  const iso = Number.isNaN(from.getTime()) ? "unknown" : from.toISOString().replace(/[:.]/g, "-");
  return `investigation-${iso}.json`;
}

/** scopeParamValue is the `?scope=` half of the permalink: the two-object kinds
 *  join with the arrow, the single-object kinds are the name itself, and the
 *  cluster has none. */
export function scopeParamValue(scope: InvestigationScope): string {
  if (scope.kind === "cluster") return "";
  if (scope.kind === "pair" || scope.kind === "zone-pair") {
    return scope.b === "" ? scope.a : `${scope.a}${PAIR_SEPARATOR}${scope.b}`;
  }
  return scope.a;
}

/** investigationParamsToSearch is parseInvestigationParams' exact inverse for
 *  every value the form can produce — the property a test pins, because a
 *  permalink that does not survive a reload is not a permalink. */
export function investigationParamsToSearch(p: InvestigationParams): string {
  const qs = new URLSearchParams();
  qs.set("kind", p.kind);
  const scope = scopeParamValue(p);
  if (scope !== "") qs.set("scope", scope);
  qs.set("from", p.from.toISOString());
  qs.set("to", p.to.toISOString());
  return `?${qs.toString()}`;
}

/* ── what the entry form is allowed to commit (QA round 3) ─────────────── */

/**
 * scopeIncompleteReason answers "may the Investigate button fire yet?" for a DRAFT scope; a pair of
 * one node with itself is refused too: the peer metric family carries no self-pair.
 */
export function scopeIncompleteReason(scope: InvestigationScope, t: T = enT): string | null {
  switch (scope.kind) {
    case "pair":
      if (scope.a === "") return t("scope.incomplete.sourceNode");
      if (scope.b === "") return t("scope.incomplete.destinationNode");
      if (scope.a === scope.b) return t("scope.incomplete.samePair");
      return null;
    case "zone-pair":
      if (scope.a === "") return t("scope.incomplete.sourceZone");
      if (scope.b === "") return t("scope.incomplete.destinationZone");
      return null;
    case "node":
      return scope.a === "" ? t("scope.incomplete.node") : null;
    case "target":
      return scope.a === "" ? t("scope.incomplete.target") : null;
    default:
      return null;
  }
}

/** WindowCommit is what commitWindow answers: the range to investigate, or the
 *  one sentence saying why there isn't one. `clamped` is true only when the
 *  Time Machine actually moved an edge — the banner is drawn from it, and a
 *  banner that appears when nothing changed is noise. */
export type WindowCommit =
  | { ok: true; from: Date; to: Date; clamped: boolean }
  | { ok: false; reason: string };

/**
 * PROMQL_MAX_RANGE_MS mirrors console.prometheus.maxRange, whose default is 24h
 * (internal/console/config/config.go) and whose refusal is
 * internal/console/promql/client.go's `end.Sub(start) > MaxRange`. It is a
 * CONSTANT rather than a value read from the API because /api/v1/config does not
 * publish the guards — it answers `prometheus: {configured}` and nothing more.
 *
 * It is deliberately NOT a commitWindow refusal. Only two of this page's nine
 * sources are range queries against Prometheus; the timeline's events,
 * annotations, audit rows, runs, path changes and maintenance windows are all
 * store-backed and have no such bound, so refusing a two-day window at the form
 * would take away an investigation the console can perfectly well answer in
 * order to spare two charts. The two charts state the bound themselves instead.
 */
export const PROMQL_MAX_RANGE_MS = 24 * 60 * 60 * 1000;

/** rangeExceedsPromBound answers whether the committed window is wider than a single query_range may be. */
export function rangeExceedsPromBound(from: Date, to: Date): boolean {
  return to.getTime() - from.getTime() > PROMQL_MAX_RANGE_MS;
}

/**
 * commitWindow is the ONE gate between the range fields and `params`; a window that lies ENTIRELY
 * after `t` cannot be clamped into anything meaningful (it would collapse to a point or invert).
 */
export function commitWindow(from: Date, to: Date, at: Date | null, t: T = enT): WindowCommit {
  /* An UNREADABLE window is refused with the same sentence an inverted one gets:
     every comparison below against a NaN answers false, so an Invalid edge would
     otherwise walk the whole gate and come out "ok, not clamped" — a window the
     page then cannot even name in its own query key. */
  if (!Number.isFinite(from.getTime()) || !Number.isFinite(to.getTime())) {
    return { ok: false, reason: t("window.inverted") };
  }
  if (from.getTime() >= to.getTime()) {
    return { ok: false, reason: t("window.inverted") };
  }
  /* Likewise an unreadable INSTANT is no gate at all — comparing both edges
     against NaN answers "not clamped" to everything, which is the one answer the
     Time Machine must never get from here. */
  const instant = at !== null && Number.isFinite(at.getTime()) ? at : null;
  if (instant === null) return { ok: true, from, to, clamped: false };
  if (from.getTime() >= instant.getTime()) {
    return { ok: false, reason: t("window.afterInstant") };
  }
  if (to.getTime() > instant.getTime()) return { ok: true, from, to: instant, clamped: true };
  return { ok: true, from, to, clamped: false };
}

/** The banner line the page shows under its header when commitWindow moved an edge. */
export const CLAMPED_BANNER = investigationSourcesDict.en["banner.clamped"];

/** scopeCaptionValue is what the annotation / maintenance bars should CALL the scope they are showing. */
export function scopeCaptionValue(scope: InvestigationScope, t: T = enT): string {
  return scopesToQuery(scope)[0] === undefined ? t("scope.allScopes") : scopeFilterValue(scope);
}

/* ── the scope selects' options (QA round 3, finding #5) ────────────────── */

/** The shape scopeNodeOptions/scopeZoneOptions read. Structural rather than
 *  lib/types.ts's Topology so a caller can pass a partial response (and a test
 *  a two-line fixture) without inventing the fields neither function reads. */
export interface ScopeOptionSource {
  nodes?: readonly { name: string; zone: string }[];
  agents?: readonly { nodeName: string; zone: string }[];
}

/** dedupeSorted drops "" (an absent name is not an option) and any repeat, and
 *  returns the rest in one stable order — the selects must not reshuffle
 *  between two renders of the same topology. */
function dedupeSorted(values: (string | undefined)[]): string[] {
  return [...new Set(values.filter((v): v is string => v !== undefined && v !== ""))].sort();
}

/** scopeNodeOptions is the node/pair selects' option list. */
export function scopeNodeOptions(topo: ScopeOptionSource | undefined): string[] {
  return dedupeSorted([...(topo?.nodes ?? []).map((n) => n.name), ...(topo?.agents ?? []).map((a) => a.nodeName)]);
}

/** scopeZoneOptions is the zone-pair selects' list, from the same two sources:
 *  agents carry their own `zone`, so a controller-less console can still name
 *  its failure domains. */
export function scopeZoneOptions(topo: ScopeOptionSource | undefined): string[] {
  return dedupeSorted([...(topo?.nodes ?? []).map((n) => n.zone), ...(topo?.agents ?? []).map((a) => a.zone)]);
}

/* ── the entry-point URL (plan Decision 11) ─────────────────────────────── */

export const INVESTIGATE_PATH = "/investigate";

/**
 * buildInvestigateURL is the SINGLE writer of an "Investigate this" link; it exists so the entry
 * contract has one spelling rather than four.
 */
export function buildInvestigateURL(
  scope: InvestigationScope,
  now: Date,
  rangeSeconds: number = DEFAULT_RANGE_SECONDS,
): string {
  const to = now;
  const from = new Date(to.getTime() - rangeSeconds * 1000);
  return `${INVESTIGATE_PATH}${investigationParamsToSearch({ ...scope, from, to })}`;
}

/* ── incident mode: the row is the authority (plan Decision 7) ──────────── */

/** incidentPermalink is /investigate?incident={id} — the ONLY parameter an incident link carries. */
export function incidentPermalink(id: string): string {
  return `${INVESTIGATE_PATH}?incident=${encodeURIComponent(id)}`;
}

/**
 * incidentOpenAt says whether an incident was open at `at`: declared by then and not resolved yet.
 * That is the lifecycle, not fromAt/toAt: those are the window the incident was saved with, and
 * Investigate saves one that ends at the save while the incident stays open for hours after it.
 */
export function incidentOpenAt(i: Pick<Incident, "createdAt" | "resolvedAt">, at: Date): boolean {
  const t = at.getTime();
  if (!(Date.parse(i.createdAt) <= t)) return false;
  return !i.resolvedAt || Date.parse(i.resolvedAt) > t;
}

/**
 * openIncidents is the newest `want` incidents open now, or, engaged, open at `at` (scanIncidents
 * over pages of `pageSize`). `truncated` is only ever set by that scan; the caller says so.
 */
export async function openIncidents(
  at: Date | null | undefined,
  want: number,
  pageSize = want,
): Promise<{ incidents: Incident[]; truncated: boolean }> {
  if (at) return scanIncidents({ limit: pageSize }, (i) => incidentOpenAt(i, at), want);
  return { incidents: (await getIncidents({ status: "open", limit: want })).incidents, truncated: false };
}

/* The API's own maxLengths (docs/console-api.yaml's Incident/PinnedRef), named
   here so the form's maxLength attribute and the counter beside it cite ONE
   number rather than three literals that can drift apart from the schema. */
export const INCIDENT_TITLE_MAX = 255;
export const INCIDENT_NOTES_MAX = 16384;
export const PIN_NOTE_MAX = 512;

/** PinKind is the store's CLOSED pin vocabulary (internal/console/store/
 *  incidents.go's pinnedKinds), narrowed straight off the generated schema so
 *  widening it server-side is a compile error here rather than a silent 422. */
export type PinKind = PinnedRef["kind"];

/**
 * PIN_KIND_BY_TIMELINE_KIND maps a timeline row's class onto that closed set; three of the ten are
 * deliberately UNPINNABLE.
 */
export const PIN_KIND_BY_TIMELINE_KIND: Record<TimelineKind, PinKind | null> = {
  event: "event",
  audit: "audit",
  annotation: "annotation",
  "path-change": "snapshot",
  run: "run",
  // An episode trace is a check_runs row, so it pins as a run. The run source leaves episode runs
  // out, so a ("run", id) pin finds its row in the Traces source and nowhere else.
  trace: "run",
  k8s: "k8s",
  maintenance: null,
  threshold: null,
  alert: null,
};

/** pinKey is the identity a pinned list is deduped and toggled by: the store
 *  kind and the id, joined for a Set. Two refs of different kinds may share an
 *  id (a bigint 7 is a plausible event AND k8s row), so the kind is part of the
 *  key, never the id alone. */
export function pinKey(ref: { kind: string; id: string }): string {
  return `${ref.kind}\u0000${ref.id}`;
}

/**
 * pinnedRefFor turns a timeline row into the PinnedRef the API stores, or null when this class of
 * row cannot be pinned at all.
 */
export function pinnedRefFor(entry: TimelineEntry): PinnedRef | null {
  const kind = PIN_KIND_BY_TIMELINE_KIND[entry.kind];
  if (kind === null || entry.ref === undefined || entry.ref.id === "") return null;
  return { kind, id: entry.ref.id };
}

/**
 * scopeFromIncidentScope reads an incident's stored `scope` back into the page's scope vocabulary;
 * without that permission the list is empty and a target incident reopens as a NODE scope.
 */
export function scopeFromIncidentScope(scope: string, targetNames: readonly string[]): InvestigationScope {
  if (scope === "") return { kind: "cluster", a: "", b: "" };
  const i = scope.indexOf(PAIR_SEPARATOR);
  if (i !== -1) {
    return { kind: "pair", a: scope.slice(0, i), b: scope.slice(i + PAIR_SEPARATOR.length) };
  }
  if (targetNames.includes(scope)) return { kind: "target", a: scope, b: "" };
  return { kind: "node", a: scope, b: "" };
}

/**
 * incidentParams is what `?incident={id}` hydrates the page with; an ABSENT toAt is an OPEN-ENDED
 * incident ("from then until further notice", the opposite of an annotation's absent endAt) and
 * frames to `now`.
 */
export function incidentParams(incident: Incident, targetNames: readonly string[], now: Date): InvestigationParams {
  const scope = scopeFromIncidentScope(incident.scope, targetNames);
  const parsedTo = incident.toAt === undefined ? null : parseInstant(incident.toAt);
  const to = parsedTo ?? now;
  const from = parseInstant(incident.fromAt) ?? shiftInstant(to, -DEFAULT_RANGE_SECONDS * 1000);
  return { ...scope, from, to };
}

/**
 * scopeFilterValue is the ANNOTATIONS/EVENTS scope vocabulary — "" global; a zone pair answers ""
 * because that vocabulary simply has no zone member: no annotation.
 */
export function scopeFilterValue(scope: InvestigationScope): string {
  switch (scope.kind) {
    case "pair":
      return `${scope.a}${PAIR_SEPARATOR}${scope.b}`;
    case "node":
    case "target":
      return scope.a;
    default:
      return "";
  }
}

/**
 * scopesToQuery turns a scope into the list of `scope` parameter values a three-state endpoint
 * (annotations, maintenance, incidents) must be asked for.
 */
export function scopesToQuery(scope: InvestigationScope): (string | undefined)[] {
  const value = scopeFilterValue(scope);
  return value === "" ? [undefined] : [value, ""];
}

/* ── the scope's own PromQL ─────────────────────────────────────────────── */

const RATE_WINDOW = "5m";

/**
 * peerSelector is the label selector for a scope inside the PEER metric family
 * ({source_node, destination_node, source_zone, destination_zone} — docs/
 * metrics.md). "" for the cluster: an empty selector is the whole fleet, and
 * emitting `{}` instead would be the same query with more punctuation.
 */
function peerSelector(scope: InvestigationScope): string {
  switch (scope.kind) {
    case "pair":
      return `source_node="${escapeLabelValue(scope.a)}",destination_node="${escapeLabelValue(scope.b)}"`;
    case "node":
      return `source_node="${escapeLabelValue(scope.a)}"`;
    case "zone-pair":
      return `source_zone="${escapeLabelValue(scope.a)}",destination_zone="${escapeLabelValue(scope.b)}"`;
    default:
      return "";
  }
}

/**
 * externalSelector is the EXTERNAL family's ({source_node, source_zone, target, target_kind}) — a
 * target scope's only home.
 */
function externalSelector(scope: InvestigationScope): string {
  return `target="${escapeLabelValue(scope.a)}"`;
}

const braces = (sel: string) => (sel === "" ? "" : `{${sel}}`);

const withResult = (sel: string, result: string) => (sel === "" ? `{result="${result}"}` : `{${sel},result="${result}"}`);

/**
 * tag adds a synthetic label so `or` unions the operands instead of letting the first non-empty one
 * shadow the rest.
 */
const tag = (expr: string, value: string) => `label_replace(${expr}, "signal", "${value}", "", "")`;

/**
 * investigationLossQuery is the scope's packet loss as ONE series; the empty-sum trap needs a
 * BINARY operator to bite, and there is none here.
 */
export function investigationLossQuery(scope: InvestigationScope): string {
  if (scope.kind === "target") {
    return `max(${METRICS_PREFIX}_external_packet_loss_ratio${braces(externalSelector(scope))})`;
  }
  const sel = braces(peerSelector(scope));
  return (
    "max(" +
    `${tag(`${METRICS_PREFIX}_icmp_packet_loss_ratio${sel}`, "icmp")} or ` +
    `${tag(`${METRICS_PREFIX}_udp_packet_loss_ratio${sel}`, "udp")}` +
    ")"
  );
}

/**
 * investigationRttQuery is the scope's RTT p95 as one series: the WORST of the
 * three peer protocols' p95s (a mesh runs whichever check types it was
 * configured for, and an ICMP-only query would read as "no RTT" on a TCP-only
 * fleet), or the external RTT histogram for a target.
 */
export function investigationRttQuery(scope: InvestigationScope): string {
  const p95 = (metric: string, sel: string) =>
    `histogram_quantile(0.95, sum by (le) (rate(${metric}${sel}[${RATE_WINDOW}])))`;
  if (scope.kind === "target") {
    return `max(${p95(`${METRICS_PREFIX}_external_rtt_seconds_bucket`, braces(externalSelector(scope)))})`;
  }
  const sel = braces(peerSelector(scope));
  return (
    "max(" +
    `${tag(p95(`${METRICS_PREFIX}_tcp_total_duration_seconds_bucket`, sel), "tcp")} or ` +
    `${tag(p95(`${METRICS_PREFIX}_udp_rtt_seconds_bucket`, sel), "udp")} or ` +
    `${tag(p95(`${METRICS_PREFIX}_icmp_rtt_seconds_bucket`, sel), "icmp")}` +
    ")"
  );
}

/**
 * orZero guards ONE aggregate against being absent; a bare `sum(rate(...))` over a metric family
 * that has no series at all evaluates to the EMPTY vector.
 */
const orZero = (expr: string) => `(${expr} or vector(0))`;

/** investigationFailRatioQuery is the matrix delta chip's number; every per-protocol sum wears orZero above. */
export function investigationFailRatioQuery(scope: InvestigationScope): string {
  if (scope.kind === "target") {
    const sel = externalSelector(scope);
    const m = `${METRICS_PREFIX}_external_results_total`;
    return (
      `${orZero(`sum(rate(${m}${withResult(sel, "fail")}[${RATE_WINDOW}]))`)} / ` +
      `${orZero(`sum(rate(${m}${braces(sel)}[${RATE_WINDOW}]))`)}`
    );
  }
  const sel = peerSelector(scope);
  const fails = PROTOCOLS
    .map((p) => orZero(`sum(rate(${METRICS_PREFIX}_${p}_results_total${withResult(sel, "fail")}[${RATE_WINDOW}]))`))
    .join(" + ");
  const totals = PROTOCOLS
    .map((p) => orZero(`sum(rate(${METRICS_PREFIX}_${p}_results_total${braces(sel)}[${RATE_WINDOW}]))`))
    .join(" + ");
  return `(${fails}) / (${totals})`;
}

/* ── PromQL responses → the lib's SignalSample[] ────────────────────────── */

interface MatrixSeriesEntry {
  metric: Record<string, string>;
  values: [number, string][];
}

function firstSeriesValues(res: PromResult | undefined): [number, string][] {
  if (!res || res.status !== "success" || res.data?.resultType !== "matrix") return [];
  const series = (res.data.result ?? []) as MatrixSeriesEntry[];
  return series[0]?.values ?? [];
}

/**
 * samplesFromMatrix folds the loss and RTT range responses onto ONE ascending series of samples for
 * lib/investigation.ts's thresholdCrossings; the two responses are merged BY TIMESTAMP rather than
 * zipped by index.
 */
export function samplesFromMatrix(loss: PromResult | undefined, rtt: PromResult | undefined): SignalSample[] {
  const byMs = new Map<number, SignalSample>();
  /**
   * The wire contract is `[<unix seconds as a NUMBER>, "<value>"]`, and this
   * checks it rather than trusting it. A `"abc"` there used to become
   * `new Date(NaN)`, which lib/investigation.ts's crossings then called
   * `.toISOString()` on to build a ref id — a thrown RangeError and a blank
   * page, from one malformed row in a proxied response. A `null` was worse than
   * a throw: `Number(null)` is 0, so it became a sample dated 1970 that
   * out-ranked every real one and became the investigation's anomaly onset.
   */
  const msOf = (seconds: unknown): number | null => {
    if (typeof seconds !== "number" || !Number.isFinite(seconds)) return null;
    const ms = Math.round(seconds * 1000);
    return Number.isFinite(ms) && Math.abs(ms) <= MAX_TIME_MS ? ms : null;
  };
  const at = (ms: number) => {
    let sample = byMs.get(ms);
    if (!sample) {
      sample = { at: new Date(ms) };
      byMs.set(ms, sample);
    }
    return sample;
  };
  const fold = (res: PromResult | undefined, apply: (s: SignalSample, v: number) => void) => {
    for (const row of firstSeriesValues(res)) {
      /* A row that is not a pair at all is skipped rather than destructured —
         `for (const [ts, raw] of …)` over a non-iterable member threw TypeError. */
      if (!Array.isArray(row)) continue;
      const ms = msOf(row[0]);
      if (ms === null) continue;
      const v = Number(row[1]);
      if (Number.isFinite(v)) apply(at(ms), v);
    }
  };
  fold(loss, (s, v) => {
    s.loss = v;
  });
  fold(rtt, (s, v) => {
    s.rttNs = v * 1e9;
  });
  return [...byMs.values()].sort((x, y) => x.at.getTime() - y.at.getTime());
}

/* ── sources → TimelineEntry[] ──────────────────────────────────────────── */

export const inRange = (d: Date, from: Date, to: Date) => d.getTime() >= from.getTime() && d.getTime() <= to.getTime();

/**
 * DASH is what a field the server did NOT send renders as, and `str`/`num` are
 * the two readers that put it there.
 *
 * A timeline row is assembled by string interpolation, and interpolating an
 * absent field spells the word "undefined" into an operator's evidence —
 * «Pod api-7: undefined», «undefined/undefined ok». It is not a hypothetical
 * shape: `omitempty` on the Go side drops a zero-valued field from the JSON
 * outright, and this console reads three event families it does not own the
 * schema of. A dash says "not sent"; "undefined" says the console is broken,
 * and both of those are worse than the truth only one of them tells.
 */
const DASH = "—";
const str = (v: unknown): string => (typeof v === "string" ? v : "");
const num = (v: unknown): string | number => (typeof v === "number" && Number.isFinite(v) ? v : DASH);

export function validAt(raw: string): Date | null {
  const d = new Date(raw);
  return Number.isNaN(d.getTime()) ? null : d;
}

/** eventEntries: the fleet's own live events (agent restarts, node NotReady,
 *  MTR triggers). The window and the scope are the SERVER's filter here, so
 *  nothing is re-filtered client-side. */
export function eventEntries(events: LiveEvent[]): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const e of events) {
    const at = validAt(e.timestamp);
    if (!at) continue;
    const scope = str(e.scope);
    out.push({
      at,
      kind: "event",
      severity: e.severity,
      title: str(e.summary),
      detail: scope === "" ? str(e.type) : `${str(e.type)} · ${scope}`,
      ref: { kind: "event", id: String(e.id) },
    });
  }
  return out;
}

/**
 * auditDetailLine renders the row's allow-listed `detail` map next to who did it; the map is
 * whatever the per-route allow-list let through.
 */
export function auditDetailLine(row: AuditEntry): string {
  const kv = Object.entries(row.detail ?? {})
    .map(([k, v]) => `${k}=${typeof v === "string" ? v : JSON.stringify(v)}`)
    .join(" ");
  /* subjectDisplay wins over the raw kind:id (M3-5); rows written before the
     field existed fall back to the old string, and rawAuditSubject keeps the
     id reachable as the row's tooltip. */
  const subject = str(row.subjectDisplay) !== "" ? str(row.subjectDisplay) : rawAuditSubject(row);
  return [subject, str(row.resource), str(row.outcome), kv].filter((s) => s !== "").join(" · ");
}

/** rawAuditSubject is the machine identity, "user:oidc:<uuid>"; "" when the row carries none. */
function rawAuditSubject(row: AuditEntry): string {
  return str(row.subjectKind) === "" && str(row.subjectId) === "" ? "" : `${str(row.subjectKind)}:${str(row.subjectId)}`;
}

/**
 * READ_ONLY_AUDIT_POSTS is the CLOSED list of POST routes that only read. A POST
 * is a change by default and this list is the exception the console makes for
 * itself: PromQL is expressed as a request body, so evaluating a query has to be
 * a POST even though it stores nothing. The check projection and the alert-rule
 * preview are the same shape: a draft goes in as a body, is rendered, and is
 * never stored — the forms send one on every debounced edit.
 *
 * THE CONSTRAINT, and it is the whole reason the list is spelled out rather than
 * pattern-matched: a route belongs here ONLY if it cannot change any state a
 * later request could observe. Adding a route that does write would hide a real
 * configuration change from the cause ranking, which is the most expensive kind
 * of wrong an investigation surface can be.
 */
const READ_ONLY_AUDIT_POSTS = [
  "/api/v1/promql/query",
  "/api/v1/promql/query_range",
  "/api/v1/checks/projection",
  "/api/v1/alert-rules/preview",
];

/** auditAction splits the row's `action`, which the API defines as a method plus a route pattern ("POST /api/v1/runs"). */
function auditAction(action: string): { method: string; route: string } {
  /* An absent `action` used to throw here — and this runs over EVERY audit row
     the scan returns, so one such row emptied the timeline instead of itself. */
  const text = str(action);
  const space = text.indexOf(" ");
  return {
    method: (space === -1 ? text : text.slice(0, space)).toUpperCase(),
    route: space === -1 ? "" : text.slice(space + 1).trim(),
  };
}

/**
 * isReadOnlyAudit answers "did this audited request only READ?" from the row's
 * `action`. GET, plus READ_ONLY_AUDIT_POSTS — nothing else.
 */
export function isReadOnlyAudit(action: string): boolean {
  const { method, route } = auditAction(action);
  if (method === "GET") return true;
  return method === "POST" && READ_ONLY_AUDIT_POSTS.includes(route);
}

/**
 * AUTH_AUDIT_POSTS are the session and credential routes. They write a session
 * or a password and nothing a probe, a check or an alert rule reads, so a
 * sign-in beside an onset is never its cause.
 */
const AUTH_AUDIT_POSTS = ["/api/v1/auth/login", "/api/v1/auth/logout", "/api/v1/auth/password"];

/**
 * auditLeftConfigAlone answers "could this audited request NOT have changed the
 * configuration?" for a row that is no read: the server refused it or it failed
 * (the audit log records both), or it only signed someone in or out or changed
 * a password.
 */
function auditLeftConfigAlone(row: AuditEntry): boolean {
  if (row.outcome !== "allowed") return true;
  const { method, route } = auditAction(row.action);
  return method === "POST" && AUTH_AUDIT_POSTS.includes(route);
}

/** auditEntries: configuration changes; CLIENT-SIDE window filtering, and the only source here that needs. */
export function auditEntries(rows: AuditEntry[], from: Date, to: Date): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const row of rows) {
    const at = validAt(row.at);
    if (!at || !inRange(at, from, to)) continue;
    out.push({
      at,
      kind: "audit",
      severity: row.outcome === "denied" ? "warn" : row.outcome === "error" ? "error" : "info",
      title: str(row.action) || DASH,
      detail: auditDetailLine(row),
      /* Only when a display name hides the raw subject does the tooltip carry it. */
      detailTitle: str(row.subjectDisplay) !== "" && rawAuditSubject(row) !== "" ? rawAuditSubject(row) : undefined,
      /* The row STAYS in the timeline — the badge already says "audit" out loud
         — and is only kept out of the cause candidates (finding #8). */
      readOnly: isReadOnlyAudit(row.action),
      notACause: auditLeftConfigAlone(row),
      ref: { kind: "audit", id: String(row.id) },
    });
  }
  return out;
}

/** annotationEntries: the operator notes already on this scope's charts, as
 *  rows. CAUSE_WEIGHTS scores them 0 — a note ABOUT a problem is never its
 *  cause — so they are context, never a suspect. */
export function annotationEntries(annotations: Annotation[], t: T = enT): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const a of annotations) {
    const at = validAt(a.startAt);
    if (!at) continue;
    out.push({
      at,
      kind: "annotation",
      severity: "info",
      /* The note's own text is the title, verbatim — an operator wrote it and
         this console does not paraphrase it. Only "" → «глобальная» moves. */
      title: str(a.text),
      detail: [str(a.scope) === "" ? t("scope.global") : str(a.scope), str(a.createdBy) || DASH].join(" · "),
      ref: { kind: "annotation", id: a.id },
    });
  }
  return out;
}

/** pathChangeEntries: one row per DISTINCT route the pair has taken, at the
 *  instant that route was first seen. Filtered to the window client-side — GET
 *  /api/v1/mtr/snapshots pages by last_seen and takes no time filter. */
export function pathChangeEntries(snapshots: PathSnapshot[], from: Date, to: Date, t: T = enT): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const s of snapshots) {
    const at = validAt(s.firstSeen);
    if (!at || !inRange(at, from, to)) continue;
    out.push({
      at,
      kind: "path-change",
      severity: "warn",
      title: t("entry.pathChange.title", { src: str(s.sourceNode), sep: PAIR_SEPARATOR, dst: str(s.destination) }),
      detail: t("entry.pathChange.detail", {
        /* `.slice` on an absent pathHash threw outright — one row without it
           took the whole page down. */
        hash: str(s.pathHash).slice(0, 12) || DASH,
        hops: num(s.hopCount),
        traces: num(s.traceCount),
      }),
      /* The id is the snapshot's, never the title's: mergeTimeline dedupes on
         it and a pin permalinks by it, so it must read the same in both
         languages. */
      ref: { kind: "path-change", id: s.id },
    });
  }
  return out;
}

const RUN_SEVERITY: Record<string, TimelineEntry["severity"]> = {
  failed: "error",
  partial: "warn",
  cancelled: "warn",
};

/** runEntries: the diagnostic runs that touched this scope. Weight 0 in
 *  CAUSE_WEIGHTS — a probe fired AT the problem is not what started it. */
export function runEntries(runs: RunDetail[], t: T = enT): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const r of runs) {
    const at = validAt(r.createdAt);
    if (!at) continue;
    out.push({
      at,
      /* `r.type` and `r.status` go through untranslated: they are the runs
         enum, the same tokens the Diagnostics page's badges and the API
         itself use. */
      kind: "run",
      severity: RUN_SEVERITY[r.status] ?? "info",
      title: t("entry.run.title", { type: str(r.type) || DASH, status: str(r.status) || DASH }),
      detail: t("entry.run.detail", {
        ok: num(r.pairOk),
        total: num(r.pairTotal),
        by: str(r.initiatorKind) === "" && str(r.initiatorId) === "" ? DASH : `${str(r.initiatorKind)}:${str(r.initiatorId)}`,
      }),
      ref: { kind: "run", id: r.id },
    });
  }
  return out;
}

/** episodeEnds reads an episode run's two ends off its spec (checks.EpisodeSpec): the node that
 *  traced and the label of what it traced (a node, an anchor, "gateway"). */
export function episodeEnds(spec: unknown): { source: string; destination: string } | null {
  if (typeof spec !== "object" || spec === null) return null;
  const s = spec as { Sources?: unknown; Destinations?: unknown };
  const first = (v: unknown): string => (Array.isArray(v) && typeof v[0] === "string" ? v[0] : "");
  const source = first(s.Sources);
  if (source === "") return null;
  return { source, destination: first(s.Destinations) };
}

/** traceTouchesScope is the Traces source's filter (uplink card 4.4): an episode run whose source or
 *  destination is in scope. A reverse trace names the traced node as its destination, so it is
 *  listed under both nodes. Node and pair scopes only; the source is not asked for the others. */
export function traceTouchesScope(spec: unknown, scope: InvestigationScope): boolean {
  const ends = episodeEnds(spec);
  if (ends === null) return false;
  const nodes = scope.kind === "node" ? [scope.a] : scope.kind === "pair" ? [scope.a, scope.b] : [];
  // Older specs only have the two label lists.
  const kind = (spec as { Episode?: { destination?: { kind?: string } } }).Episode?.destination?.kind;
  return nodes.includes(ends.source) || ((kind === undefined || kind === "peer") && nodes.includes(ends.destination));
}

/** traceEntries: the traces agents took on their own during a loss episode. Weight 0, as a run: the
 *  trace was fired by the problem, it did not start it. Its headline is the report's own trigger
 *  line, the words the console rendered for the provider. */
export function traceEntries(runs: RunDetail[], t: T = enT): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const r of runs) {
    const at = validAt(r.createdAt);
    const ends = episodeEnds(r.spec);
    if (!at || ends === null) continue;
    const res = r.results?.[0];
    const text = str(res?.reportText);
    const triggerLine = text.split("\n").find((l) => l.startsWith("Trigger: "));
    const report = (res?.result as { report?: { id?: unknown; cycles?: unknown; hops?: unknown } } | undefined)?.report;
    const hops = Array.isArray(report?.hops) ? (report.hops as { lossRatio?: unknown }[]) : [];
    const lastLoss = hops.length > 0 ? hops[hops.length - 1]?.lossRatio : undefined;
    const loss = typeof lastLoss === "number" && Number.isFinite(lastLoss) ? lastLoss : null;
    out.push({
      at,
      kind: "trace",
      severity: r.status === "failed" ? "error" : loss !== null && loss >= 0.02 ? "warn" : "info",
      title: t("entry.trace.title", {
        source: ends.source,
        destination: ends.destination || DASH,
        trigger: triggerLine === undefined ? DASH : triggerLine.slice("Trigger: ".length),
      }),
      detail: t("entry.trace.detail", {
        loss: loss === null ? DASH : `${(loss * 100).toFixed(1)}%`,
        cycles: num(report?.cycles),
        id: str(report?.id) || DASH,
      }),
      ref: { kind: "trace", id: r.id },
    });
  }
  return out;
}

/** k8sEntries: the cluster moving the infrastructure under the probe. Weight 3
 *  — nothing explains a network symptom more directly except the route itself
 *  moving. */
export function k8sEntries(events: K8sEvent[]): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const e of events) {
    const at = validAt(e.eventTime);
    if (!at) continue;
    /* Assembled from the parts the row actually HAS: a K8s event whose reason or
       message was omitted used to read «Pod api-7: undefined». */
    const object = [str(e.kind), str(e.name)].filter((s) => s !== "").join(" ");
    const reason = str(e.reason);
    const message = str(e.message);
    out.push({
      at,
      kind: "k8s",
      severity: e.type === "Warning" ? "warn" : "info",
      title: [object, reason].filter((s) => s !== "").join(": ") || DASH,
      detail: typeof e.count === "number" && e.count > 1 ? `${message} (×${e.count})` : message,
      ref: { kind: "k8s", id: String(e.id) },
    });
  }
  return out;
}

/** maintenanceEntries: one row at each declared window's START. */
export function maintenanceEntries(
  windows: MaintenanceWindow[],
  t: T = enT,
  locale: Locale = "en",
): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const w of windows) {
    const at = validAt(w.startAt);
    if (!at) continue;
    /* An UNREADABLE end is its own sentence, not a stamp (QA scope 4).
       `stampFull(new Date(undefined))` renders the literal string "Invalid Date"
       — three inches from a maintenance bar drawing the same window correctly —
       and no reader can tell whether that is the console or the window. */
    const end = validAt(str(w.endAt));
    out.push({
      at,
      kind: "maintenance",
      severity: "info",
      title: t("entry.maintenance.title", { reason: str(w.reason) || DASH }),
      /* The end stamp goes through lib/i18n's stampFull rather than a bare
         toLocaleString: it sits INSIDE a translated sentence, and the same
         window is drawn by the maintenance bar three inches away — one shape or
         the page is speaking two languages about one instant (finding #18). */
      detail: t(end === null ? "entry.maintenance.detail.noEnd" : "entry.maintenance.detail", {
        scope: str(w.scope) === "" ? t("scope.global") : str(w.scope),
        until: end === null ? DASH : stampFull(end, locale),
        by: str(w.createdBy) || DASH,
      }),
      ref: { kind: "maintenance", id: w.id },
    });
  }
  return out;
}

/* ── source 9: firing alerts (M7 Task 8, plan Decision 6) ────────────────── */

/**
 * ALERT_SEVERITY maps Prometheus's severity LABEL onto the timeline's three levels; the label is a
 * free string (a foreign rule may carry anything, or nothing).
 */
const ALERT_SEVERITY: Record<string, TimelineEntry["severity"]> = {
  critical: "error",
  warning: "warn",
  info: "info",
};

/** alertLabelLine renders the label set deterministically (sorted by key) so
 *  the same alert produces the same line — and the same ref id — on every
 *  render and in every permalink. */
function alertLabelLine(labels: Record<string, string> | null | undefined): string {
  /* Go marshals a nil map as JSON `null`, and this transport does not normalise
     it: `Object.keys(null)` threw TypeError and took the whole page with it, for
     an alert that merely had no labels left after grouping. */
  const set = labels ?? {};
  return Object.keys(set)
    .sort()
    .map((k) => `${k}=${str(set[k])}`)
    .join(" ");
}

/**
 * alertStartedBy is when an alert began, or null when alertEntries would draw no
 * row for it at all. Extracted so the split below can ask "would this one have a
 * row?" without keeping a second copy of the rule.
 */
function alertStartedBy(a: Alert, to: Date): Date | null {
  if (a.state !== "firing") return null;
  const started = a.activeAt === undefined ? null : validAt(a.activeAt);
  if (started === null || started.getTime() > to.getTime()) return null;
  return started;
}

/**
 * GET /api/v1/alerts serves current state and nothing else — no alert history endpoint exists
 * anywhere in this system.
 */
export function alertEntries(alerts: Alert[], from: Date, to: Date, t: T = enT): TimelineEntry[] {
  const out: TimelineEntry[] = [];
  for (const a of alerts) {
    const started = alertStartedBy(a, to);
    if (started === null) continue;

    const labels = alertLabelLine(a.labels);
    const severity = ALERT_SEVERITY[str(a.severity)] ?? "info";
    const name = str(a.name) || DASH;
    const before = started.getTime() < from.getTime();
    /* `a.severity` is the rule's own LABEL — a free string a foreign rule may
       have written — and renders verbatim. Only its ABSENCE is this console's
       word to choose. */
    const severityText = str(a.severity) === "" ? t("entry.alert.noSeverity") : str(a.severity);
    out.push({
      at: before ? from : started,
      kind: "alert",
      severity,
      title: before ? t("entry.alert.title.before", { name }) : t("entry.alert.title", { name }),
      detail: before
        ? t("entry.alert.detail.before", { severity: severityText, since: started.toISOString(), labels })
        : t("entry.alert.detail", { severity: severityText, labels }),
      /* The identity is the SERIES, not the rule: one rule fires once per label
         set, and keying on ruleId (or on the name) would let mergeTimeline
         dedupe two genuinely different firing pairs into one row. */
      ref: { kind: "alert", id: `${str(a.name)}{${labels}}` },
    });
  }
  return out;
}

/**
 * alertIsOurs is the OWNERSHIP question, and it is answered by the console's own
 * rule id rather than by anything about the alert's text.
 *
 * `ruleId` is lifted off the `kconmon_ng_rule_id` label that
 * internal/console/alerting/render.go stamps on every rule entry this console
 * renders, and internal/console/httpapi/alertrules.go strips that label from any
 * rule imported from outside — so it names the alert_rules row an alert came
 * from and is absent for a rule this console does not manage. The Overview
 * card's firing list already splits on exactly this and calls the other half
 * «не наше правило»; one discriminator, two surfaces.
 *
 * The alternative — "does it carry source_node/destination_node?" — is a SCOPE
 * question wearing an ownership costume, and it is wrong in both directions: a
 * foreign rule written over this product's metrics would pass it, and one of our
 * own fleet-wide rules that groups by nothing would fail it.
 */
export function alertIsOurs(a: Alert): boolean {
  return a.ruleId !== undefined && a.ruleId !== "";
}

/**
 * alertTouchesScope narrows OUR alerts the way runTouchesScope narrows runs: an
 * ABSENT label is "everywhere", never "nowhere", so a fleet-wide rule of ours
 * keeps its row in every scope. The two wide scopes narrow nothing, which is the
 * call runTouchesScope makes and the one scopeCaptionValue already says out loud.
 */
export function alertTouchesScope(
  labels: Record<string, string> | null | undefined,
  scope: InvestigationScope,
): boolean {
  if (scope.kind === "cluster" || scope.kind === "zone-pair") return true;
  /* `labels?.` for the same reason alertLabelLine carries its `?? {}` — a nil map
     off the wire is `null`, and an absent label set is "everywhere", never a
     crash. */
  const at = (key: string): string => str(labels?.[key]);
  const source = at("source_node");
  const destination = at("destination_node");
  const target = at("target");
  if (source === "" && destination === "" && target === "") return true;
  if (scope.kind === "target") return target === scope.a;
  if (scope.kind === "node") return source === scope.a || destination === scope.a;
  /* A pair named in full is directional; a half-labelled alert only has to name
     one end of the pair under investigation. */
  if (source !== "" && destination !== "") return source === scope.a && destination === scope.b;
  const ends = [scope.a, scope.b];
  return (source !== "" && ends.includes(source)) || (destination !== "" && ends.includes(destination));
}

/** What scopedAlertEntries drew, and the one thing it did not: nothing is left out without a number naming it. */
export interface ScopedAlerts {
  /** This console's own alerts, narrowed to the scope — one row each. */
  entries: TimelineEntry[];
  /** Ours that ARE firing in this window and the scope kept out. The caption owes the reader this number. */
  hiddenByScope: number;
}

/**
 * scopedAlertEntries is the timeline's alert source: OUR rules, narrowed to the
 * investigation scope.
 *
 * A foreign alert produces nothing here — not a row, not a summary, not a count.
 * kconmon-ng is not an aggregator of a cluster's whole firing state: a
 * kube-prometheus-stack backdrop of TargetDown, etcdMembersDown and Watchdog
 * belongs in Alertmanager and in Grafana, and on this page it only buries the
 * rows about the fleet this console probes. lib/api.ts asks the route for the
 * managed set alone, so foreign alerts do not reach the browser; alertIsOurs
 * stays in the pipeline as the local guarantee, one line that keeps the rule
 * true here rather than in a query string three files away.
 *
 * The SCOPE is the other half, and it is the half that has to be counted: an
 * alert of ours firing outside this scope is absent for a reason the reader can
 * act on, so the page says how many.
 */
export function scopedAlertEntries(
  alerts: Alert[],
  from: Date,
  to: Date,
  scope: InvestigationScope,
  t: T = enT,
): ScopedAlerts {
  const ours = alerts.filter(alertIsOurs);
  /* Hidden-by-SCOPE is the difference between the rows this window would have
     drawn and the rows it draws — both sides through the same pipeline, so an
     alert outside the WINDOW is never blamed on the scope, and a dedupe can
     never make the two disagree. */
  const wouldDraw = mergeTimeline(alertEntries(ours, from, to, t));
  const entries = mergeTimeline(
    alertEntries(ours.filter((a) => alertTouchesScope(a.labels, scope)), from, to, t),
  );
  return { entries, hiddenByScope: wouldDraw.length - entries.length };
}

/**
 * scopeFromAlertLabels reads an investigation scope out of an alert's labels; the label names are
 * the probe metrics' own (internal/metrics/prometheus.go, restated in
 * internal/console/alerting/render.go's groupBy lists).
 */
export function scopeFromAlertLabels(labels: Record<string, string> | null | undefined): InvestigationScope | null {
  const at = (key: string): string => str(labels?.[key]);
  const source = at("source_node");
  const destination = at("destination_node");
  const target = at("target");
  if (source !== "" && destination !== "") return { kind: "pair", a: source, b: destination };
  if (source !== "") return { kind: "node", a: source, b: "" };
  if (target !== "") return { kind: "target", a: target, b: "" };
  return null;
}

/** runTouchesScope filters already-fetched run details down to the ones whose SPEC names this scope. */
export function runTouchesScope(spec: unknown, scope: InvestigationScope): boolean {
  if (scope.kind === "cluster" || scope.kind === "zone-pair") return true;
  if (typeof spec !== "object" || spec === null) return false;
  const s = spec as { Sources?: unknown; Destinations?: unknown; TypedDestinations?: unknown };
  const names = (v: unknown): string[] => (Array.isArray(v) ? v.filter((x): x is string => typeof x === "string") : []);
  const sources = names(s.Sources);
  const destinations = names(s.Destinations);
  const covers = (list: string[], name: string) => list.length === 0 || list.includes(name);

  if (scope.kind === "target") {
    if (!Array.isArray(s.TypedDestinations)) return false;
    return s.TypedDestinations.some((d) => {
      if (typeof d !== "object" || d === null) return false;
      const dest = d as { kind?: unknown; name?: unknown };
      return dest.kind === "target" && dest.name === scope.a;
    });
  }
  if (scope.kind === "node") return covers(sources, scope.a) || covers(destinations, scope.a);
  return covers(sources, scope.a) && covers(destinations, scope.b);
}

/* ── export ─────────────────────────────────────────────────────────────── */

export interface ExportPayload {
  params: { kind: ScopeKind; scope: string; from: string; to: string };
  entries: {
    at: string;
    kind: string;
    severity: string;
    title: string;
    detail?: string;
    ref?: { kind: string; id: string };
  }[];
  causes: { at: string; kind: string; title: string; score: number }[];
}

/** buildExportPayload is what the Export button downloads: the parameters, the assembled timeline and the ranking. */
export function buildExportPayload(
  params: InvestigationParams,
  entries: TimelineEntry[],
  causes: RankedCause[],
): ExportPayload {
  return {
    params: {
      kind: params.kind,
      scope: scopeParamValue(params),
      from: params.from.toISOString(),
      to: params.to.toISOString(),
    },
    entries: entries.map((e) => ({
      at: e.at.toISOString(),
      kind: e.kind,
      severity: e.severity,
      title: e.title,
      detail: e.detail,
      ref: e.ref,
    })),
    causes: causes.map((c) => ({
      at: c.entry.at.toISOString(),
      kind: c.entry.kind,
      title: c.entry.title,
      score: c.score,
    })),
  };
}

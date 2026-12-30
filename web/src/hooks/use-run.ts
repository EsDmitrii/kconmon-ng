import { useCallback, useEffect, useMemo, useState } from "react";
import { useQuery, useQueryClient } from "@tanstack/react-query";
import { ApiError, getRun, isSettledClientError } from "@/lib/api";
import {
  RUN_TERMINAL_STATUSES,
  type RunDetail,
  type RunFinishedFrame,
  type RunProgressFrame,
  type RunResult,
} from "@/lib/types";
import { useCapabilities } from "./use-capabilities";
import { getWsClient } from "./use-ws-topic";

export const RUN_POLL_MS = 5_000;

/* A settled probe on the socket asks for the run again after this long, at most once per
   interval, so the REST-driven summary and timeline keep up with the frame-driven pair table. */
export const RUN_FRAME_REFETCH_MS = 1_000;

/** runTopic mirrors internal/console/ws.RunTopic("run:" + id) exactly. */
export function runTopic(runId: string): string {
  return `run:${runId}`;
}

/**
 * isTerminalRunStatus answers "is there anything left to poll for"; the set it reads
 * (RUN_TERMINAL_STATUSES) includes "cancelled": a cancelled run is FINISHED.
 */
export function isTerminalRunStatus(status: string | undefined): boolean {
  return status !== undefined && (RUN_TERMINAL_STATUSES as string[]).includes(status);
}

/** One merged row of the run's pair table -- see mergeRunPairs. */
export interface RunPairRow {
  source: string;
  destination: string;
  state: string;
  success?: boolean;
  durationNs?: number;
  error?: string;
  /** When the row's probe was recorded; absent on a row only a progress frame has reported. */
  recordedAt?: string;
  /** Set on a pmtu result: what the path MTU search found. */
  pmtu?: PMTUReading;
  /** Set on an episode run's result: the trace's report as `mtr -r` text. */
  reportText?: string;
}

/** PMTUReading is a pmtu result's details (internal/model PMTUDetails), read defensively. */
export interface PMTUReading {
  verdict: "ok" | "reduced" | "blackhole" | "unreachable";
  probeMtu: number;
  pathMtu: number;
  steps: number;
  truncated: boolean;
}

const PMTU_VERDICTS = new Set(["ok", "reduced", "blackhole", "unreachable"]);

/** pmtuReadingOf reads a pmtu result's details, or undefined for anything else or anything malformed. */
export function pmtuReadingOf(result: unknown): PMTUReading | undefined {
  if (typeof result !== "object" || result === null) return undefined;
  const r = result as { type?: unknown; details?: unknown };
  if (r.type !== "pmtu" || typeof r.details !== "object" || r.details === null) return undefined;
  const d = r.details as Record<string, unknown>;
  const num = (v: unknown) => (typeof v === "number" && Number.isFinite(v) ? v : 0);
  if (typeof d.verdict !== "string" || !PMTU_VERDICTS.has(d.verdict)) return undefined;
  return {
    verdict: d.verdict as PMTUReading["verdict"],
    probeMtu: num(d.probeMtu),
    pathMtu: num(d.pathMtu),
    steps: num(d.steps),
    truncated: d.truncated === true,
  };
}

// NUL keeps the composite key unambiguous, same convention as matrix.tsx's
// own pairKey.
function pairKey(source: string, destination: string): string {
  return `${source}\0${destination}`;
}

function fromResult(r: RunResult): RunPairRow {
  return {
    source: r.sourceNode,
    destination: r.destinationNode,
    state: r.success ? "succeeded" : "failed",
    success: r.success,
    durationNs: r.durationNs,
    error: r.error,
    recordedAt: r.recordedAt,
    pmtu: pmtuReadingOf(r.result),
    ...(typeof r.reportText === "string" && r.reportText !== "" ? { reportText: r.reportText } : {}),
  };
}

function fromFrame(f: RunProgressFrame): RunPairRow {
  return { source: f.source, destination: f.destination, state: f.state, success: f.success, durationNs: f.durationNs, error: f.error };
}

/**
 * mergeRunPairs combines the REST snapshot's recorded results with whatever per-pair progress
 * frames this tab has seen over the socket into one row per (source, destination).
 */
export function mergeRunPairs(results: RunResult[], frames: Map<string, RunProgressFrame>): RunPairRow[] {
  const rows = new Map<string, RunPairRow>();
  for (const f of frames.values()) rows.set(pairKey(f.source, f.destination), fromFrame(f));
  /* The type says array; a server that sends anything else must not throw during render. */
  for (const r of Array.isArray(results) ? results : []) rows.set(pairKey(r.sourceNode, r.destinationNode), fromResult(r));
  return [...rows.values()];
}

function isProgressFrame(data: unknown): data is RunProgressFrame {
  return typeof data === "object" && data !== null && "source" in data && "destination" in data;
}

export interface UseRunResult {
  run: RunDetail | undefined;
  pairs: RunPairRow[];
  isLoading: boolean;
  notFound: boolean;
  error: Error | null;
  live: boolean;
  /** The socket is enabled but has not yet opened or failed: neither live nor delayed is known. */
  connecting: boolean;
  /** Exists for POST /api/v1/runs/{id}/cancel: the 204 means only "accepted". */
  refetch: () => Promise<unknown>;
}

/**
 * useRun is the run permalink's data source; this subscribes directly through getWsClient --
 * live.tsx's own pattern, for the same reason.
 */
export function useRun(runId: string): UseRunResult {
  const { realtime } = useCapabilities();
  const queryClient = useQueryClient();
  const [frames, setFrames] = useState<Map<string, RunProgressFrame>>(() => new Map());
  const [socketDone, setSocketDone] = useState(false);
  /* Whether the socket is actually CONNECTED. `live` used to be the subscription's existence alone,
     so the permalink's badge said "Live" while the socket was down and the page was really being
     carried by the 5s poll — the one place a reader looks to know which of the two they are seeing.
     useWsTopic tracks the same state for the matrix and topology surfaces. */
  const [connected, setConnected] = useState(false);
  /* Whether the socket has opened or failed since this subscription began; until then "Delayed data"
     would be a claim about a connection still being dialled. */
  const [settled, setSettled] = useState(false);

  // A run switch must not carry over the previous run's accumulated frames
  // or its socket-done latch -- each permalink id gets its own fresh state.
  useEffect(() => {
    setFrames(new Map());
    setSocketDone(false);
  }, [runId]);

  const enabled = runId !== "";
  const query = useQuery({
    queryKey: ["run", runId],
    queryFn: () => getRun(runId),
    enabled,
    retry: false,
    // Stops on its own once the run is terminal (nothing left to poll for) and on a settled 4xx (a
    // 404 does not become fetchable by retrying on a timer -- see notFound below). A 5xx or network
    // error keeps the cadence: a console rollout must not freeze the permalink on "running".
    refetchInterval: (q) =>
      isTerminalRunStatus(q.state.data?.status) || isSettledClientError(q.state.error) ? false : RUN_POLL_MS,
  });

  const terminal = isTerminalRunStatus(query.data?.status);
  // Gated on query.data !== undefined too, not just !terminal.
  const socketEnabled = enabled && realtime && query.data !== undefined && !terminal && !socketDone;

  useEffect(() => {
    if (!socketEnabled) {
      setConnected(false);
      setSettled(false);
      return;
    }
    const topic = runTopic(runId);
    const ws = getWsClient();
    let refetchTimer: ReturnType<typeof setTimeout> | null = null;
    // The badge follows the CONNECTION, not the subscription; see `connected`.
    const offState = ws.onStateChange((state) => {
      setConnected(state === "open");
      if (state !== "connecting") setSettled(true);
    });
    // onStateChange does not replay: another page may have opened the shared socket already.
    setConnected(ws.state === "open");
    const off = ws.subscribe<RunProgressFrame | RunFinishedFrame>(topic, (env) => {
      if (env.type === "error") {
        // M2's "unknown topic" rejection (registry full, or this run's
        // topic was already reaped) -- polling alone takes over from here.
        setSocketDone(true);
        return;
      }
      if (env.type === "closed") {
        // ws.TypeClosed: nothing more is ever coming on this topic.
        setSocketDone(true);
        return;
      }
      if (isProgressFrame(env.data)) {
        const frame = env.data;
        const key = pairKey(frame.source, frame.destination);
        setFrames((prev) => {
          /* An interval run re-dispatches every pair each tick; the row keeps its last settled
             probe rather than dropping out of the ok count while the next one is in flight. */
          const held = prev.get(key);
          if (frame.state === "dispatched" && held !== undefined && held.state !== "dispatched") return prev;
          const next = new Map(prev);
          next.set(key, frame);
          return next;
        });
        if (frame.state !== "dispatched" && refetchTimer === null) {
          refetchTimer = setTimeout(() => {
            refetchTimer = null;
            void queryClient.refetchQueries({ queryKey: ["run", runId] });
          }, RUN_FRAME_REFETCH_MS);
        }
        return;
      }
      // The finished frame carries only {state:"finished",status} -- no
      // results -- so the authoritative run+results still comes from one
      // more REST read, not from this bare frame standing in for it.
      void queryClient.refetchQueries({ queryKey: ["run", runId] });
    });
    setSettled(ws.state !== "connecting");
    return () => {
      off();
      offState();
      if (refetchTimer !== null) clearTimeout(refetchTimer);
    };
  }, [socketEnabled, runId, queryClient]);

  const pairs = useMemo(() => mergeRunPairs(query.data?.results ?? [], frames), [query.data?.results, frames]);

  const notFound = query.error instanceof ApiError && query.error.problem.status === 404;

  const refetch = useCallback(() => query.refetch(), [query]);

  return {
    run: query.data,
    pairs,
    isLoading: query.isLoading,
    notFound,
    error: query.error,
    live: socketEnabled && connected,
    connecting: socketEnabled && !settled,
    refetch,
  };
}

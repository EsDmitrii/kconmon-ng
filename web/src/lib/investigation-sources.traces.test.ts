import { describe, expect, it } from "vitest";
import { episodeEnds, traceEntries, traceTouchesScope } from "./investigation-sources";
import type { RunDetail } from "./types";

const spec = (source: string, destination: string) => ({ Sources: [source], Destinations: [destination], Type: "mtr" });

describe("traceTouchesScope", () => {
  it("keeps an episode run whose source or destination is in scope", () => {
    const reverse = spec("n2", "n1");
    expect(traceTouchesScope(reverse, { kind: "node", a: "n1", b: "" })).toBe(true);
    expect(traceTouchesScope(reverse, { kind: "node", a: "n2", b: "" })).toBe(true);
    expect(traceTouchesScope(reverse, { kind: "node", a: "n3", b: "" })).toBe(false);
    expect(traceTouchesScope(spec("n1", "gateway"), { kind: "pair", a: "n1", b: "n2" })).toBe(true);
    expect(traceTouchesScope(spec("n3", "gateway"), { kind: "pair", a: "n1", b: "n2" })).toBe(false);
  });

  it("answers no outside node and pair scopes, and for a spec without a source", () => {
    expect(traceTouchesScope(spec("n1", "gateway"), { kind: "cluster", a: "", b: "" })).toBe(false);
    expect(traceTouchesScope({ Destinations: ["n1"] }, { kind: "node", a: "n1", b: "" })).toBe(false);
    expect(episodeEnds(null)).toBeNull();
  });
});

describe("traceEntries", () => {
  const run = (over: Partial<RunDetail>): RunDetail => ({
    id: "r1", createdAt: "2026-08-08T00:20:00Z", status: "succeeded", type: "mtr", plane: "pod",
    initiatorKind: "episode", initiatorId: "n1", pairTotal: 1, pairOk: 1, pairFailed: 0,
    spec: spec("n1", "cloudflare"), results: [], ...over,
  });

  it("titles the row with the report's own trigger line and grades it by the last hop", () => {
    const [e] = traceEntries([
      run({
        results: [{
          sourceNode: "n1", destinationNode: "cloudflare", success: true, durationNs: 1, recordedAt: "2026-08-08T00:23:20Z",
          sampleSeq: 0, result: { report: { id: "rep-1", cycles: 200, hops: [{ lossRatio: 0 }, { lossRatio: 0.04 }] } },
          reportText: "h\nTrigger: anchor cloudflare loss 4.0% over 60s at 2026-08-08T00:19:00Z\nStart: x\n",
        }],
      }),
    ]);
    expect(e.kind).toBe("trace");
    expect(e.severity).toBe("warn");
    expect(e.title).toBe("trace n1 → cloudflare: anchor cloudflare loss 4.0% over 60s at 2026-08-08T00:19:00Z");
    expect(e.detail).toBe("4.0% loss at the last hop · 200 cycles · report rep-1");
    expect(e.ref).toEqual({ kind: "trace", id: "r1" });
  });

  it("marks a failed trace and survives a run without results", () => {
    const [e] = traceEntries([run({ status: "failed" })]);
    expect(e.severity).toBe("error");
    expect(e.title).toBe("trace n1 → cloudflare: —");
    expect(traceEntries([run({ createdAt: "not a time" })])).toHaveLength(0);
  });
});
it("keeps an anchor named like another node out of that node's investigation", () => {
  const spec = {
    Sources: ["n1"],
    Destinations: ["edge"],
    Episode: { destination: { kind: "anchor", name: "edge", address: "192.0.2.1" } },
  };
  expect(traceTouchesScope(spec, { kind: "node", a: "edge", b: "" })).toBe(false);
});

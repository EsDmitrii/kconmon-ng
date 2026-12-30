import type { ComponentProps } from "react";
import { QueryClient, QueryClientProvider, onlineManager } from "@tanstack/react-query";
import { act, cleanup, fireEvent, render, screen, within } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import type { Edge } from "@xyflow/react";
import { ThemeProvider } from "@/components/theme-provider";
import { LOCALE_STORAGE_KEY, LocaleProvider, translate, type Translate } from "@/lib/i18n";
import { topologyDict, type TopologyKey } from "@/lib/i18n/dict/topology";
import { EXTERNAL_LABEL } from "@/lib/agents";
import {
  FIT_VIEW_OPTIONS,
  MAP_MIN_ZOOM,
  TopologyPage,
  buildFlow,
  mapNodes,
  nodeNavigationPath,
  unfoldableEmpty,
} from "./topology";
import type { Matrix, Topology } from "@/lib/types";
import { emulatePhone, lightThemeHazards, phoneOverflowHazards, resetTheme, restoreViewport, startInLight } from "@/lib/phone-and-light";

/* React Flow is REAL in this file — the tool-surface tests count its node boxes — but the props
   the page hands it are the map's contract: the zoom floor, the fit options, the label an edge
   gains under the pointer. A pass-through wrapper records the latest render's props, and
   useReactFlow is the one export replaced, so the "Fit the whole map" control can be watched
   calling in. Edges themselves never reach the DOM in jsdom (React Flow draws one only once both
   boxes have been measured), which is why the hover is exercised through the handler. */
const flowSpy = vi.hoisted(() => ({
  props: null as null | Record<string, unknown>,
  api: {
    fitView: vi.fn(async () => true),
    zoomIn: vi.fn(async () => true),
    zoomOut: vi.fn(async () => true),
  },
}));
vi.mock("@xyflow/react", async (importOriginal) => {
  const actual = await importOriginal<typeof import("@xyflow/react")>();
  const ReactFlow = (props: ComponentProps<typeof actual.ReactFlow>) => {
    flowSpy.props = props as unknown as Record<string, unknown>;
    return <actual.ReactFlow {...props} />;
  };
  return { ...actual, ReactFlow, useReactFlow: () => flowSpy.api };
});

/** The props of the most recent <ReactFlow> render, typed for what the tests below read. */
type FlowProps = {
  edges: Edge[];
  minZoom: number;
  fitViewOptions: unknown;
  elementsSelectable: boolean;
  onEdgeClick?: unknown;
  onEdgeMouseEnter: (event: unknown, edge: Edge) => void;
  onEdgeMouseLeave: (event: unknown, edge: Edge) => void;
};
const flowProps = () => flowSpy.props as unknown as FlowProps;

const topo: Topology = {
  nodes: [
    { name: "n1", zone: "z1", ready: true },
    { name: "n2", zone: "z2", ready: false },
  ],
  agents: [],
  timestamp: "t",
};
const matrix: Matrix = {
  protocol: "tcp", plane: "pod", nodes: ["n1", "n2"],
  cells: [{ source: "n1", destination: "n2", failRatio: 0.2 }],
  timestamp: "t",
};

describe("buildFlow", () => {
  it("creates one zone container per zone plus one node per cluster node", () => {
    const { nodes } = buildFlow(topo, matrix);
    const zones = nodes.filter((n) => n.type === "zone");
    expect(zones).toHaveLength(2);
    expect(zones[0].data).toMatchObject({ label: "z1", count: 1 });
    expect(nodes.filter((n) => n.parentId)).toHaveLength(2);
    expect(nodes.filter((n) => n.parentId).every((n) => n.type === "topoNode")).toBe(true);
  });

  it("colors not-ready and high-fail nodes as failing, and marks readiness in data", () => {
    const { nodes } = buildFlow(topo, matrix);
    expect(nodes.find((n) => n.id === "n1")?.className).toContain("failing"); // fail 0.2 >= 0.1
    expect(nodes.find((n) => n.id === "n2")?.className).toContain("failing"); // not ready
    expect(nodes.find((n) => n.id === "n2")?.data).toMatchObject({ ready: false });
  });

  it("draws edges only for problem pairs, without permanent labels", () => {
    const { edges, problemTotal } = buildFlow(topo, matrix);
    expect(edges).toHaveLength(1);
    expect(edges[0].id).toBe("n1->n2");
    expect(edges[0].label).toBeUndefined(); // percentage appears on hover only
    expect(edges[0].data).toMatchObject({ failLabel: "20.0%" });
    expect(problemTotal).toBe(1);
  });

  it("tips every edge with an arrowhead in the edge's own tier colour", () => {
    // 20% is failing: the arrowhead is the same red as the path it ends.
    const { edges } = buildFlow(topo, matrix);
    expect(edges[0].markerEnd).toEqual({ type: "arrowclosed", width: 14, height: 14, color: "hsl(var(--health-bad))" });
    expect(edges[0].className).toBe("topo-edge--failing");
    // 5% is degraded: amber path, amber arrowhead — never the library's default grey.
    const degraded = buildFlow(topo, { ...matrix, cells: [{ source: "n1", destination: "n2", failRatio: 0.05 }] });
    expect(degraded.edges[0].markerEnd).toMatchObject({ color: "hsl(var(--health-warn))" });
    expect(degraded.edges[0].className).toBe("topo-edge--degraded");
  });

  it("caps at the WORST paths, not the first encountered, and reports the total", () => {
    const names = Array.from({ length: 16 }, (_, i) => `m${i}`);
    const bigTopo: Topology = {
      nodes: names.map((name) => ({ name, zone: "z", ready: true })),
      agents: [],
      timestamp: "t",
    };
    // 15 problem cells with ascending failRatio 1%..15% — the worst one is LAST
    // in the input, so a naive first-N slice would drop it.
    const cells = Array.from({ length: 15 }, (_, i) => ({
      source: names[i],
      destination: names[i + 1],
      failRatio: (i + 1) / 100,
    }));
    const bigMatrix: Matrix = { protocol: "tcp", plane: "pod", nodes: names, cells, timestamp: "t" };

    const { edges, problemTotal } = buildFlow(bigTopo, bigMatrix);
    expect(problemTotal).toBe(15);
    expect(edges).toHaveLength(10);
    // Worst first, and the strongest failure (15%) survived the cap.
    expect(edges[0].data).toMatchObject({ failLabel: "15.0%" });
    const kept = edges.map((e) => (e.data as { failLabel: string }).failLabel);
    expect(kept).not.toContain("5.0%"); // the 5 weakest (1–5%) were dropped
    expect(kept).toContain("6.0%");
  });
});

describe("nodeNavigationPath", () => {
  it("builds /nodes/<name> for a real node, URL-encoding the name", () => {
    expect(nodeNavigationPath({ id: "node-a", type: "topoNode" })).toBe("/nodes/node-a");
  });

  it("round-trips a node name that needs URL encoding", () => {
    const name = "weird node/name äöü";
    expect(nodeNavigationPath({ id: name, type: "topoNode" })).toBe(`/nodes/${encodeURIComponent(name)}`);
    expect(decodeURIComponent(nodeNavigationPath({ id: name, type: "topoNode" })!.slice("/nodes/".length))).toBe(name);
  });

  it("ignores a zone container click", () => {
    expect(nodeNavigationPath({ id: "zone:z1", type: "zone" })).toBeUndefined();
  });

  it("carries the engaged instant to the node card", () => {
    const at = new Date("2026-08-01T12:00:00Z");
    expect(nodeNavigationPath({ id: "node-a", type: "topoNode" }, at)).toBe(
      `/nodes/node-a?at=${encodeURIComponent("2026-08-01T12:00:00Z")}`,
    );
  });

  it("adds nothing while Live", () => {
    expect(nodeNavigationPath({ id: "node-a", type: "topoNode" }, null)).toBe("/nodes/node-a");
  });
});

/* ── QA round 2, findings #1, #9 and #22 ─────────────────────────────────── */

describe("buildFlow — a pair measured without a failure ratio", () => {
  // Loss 5%, and the fail counter has never fired: exactly the state that used
  // to make the pair invisible on this map.
  const lossy: Matrix = {
    protocol: "udp", plane: "pod", nodes: ["n1", "n2"],
    cells: [{ source: "n1", destination: "n2", failRatio: null, rttP95: 2e6, lossRatio: 0.05 }],
    timestamp: "t",
  };

  it("draws the problem edge from packet loss alone", () => {
    const { edges, problemTotal } = buildFlow(topo, lossy);
    expect(problemTotal).toBe(1);
    expect(edges[0].id).toBe("n1->n2");
    expect(edges[0].className).toBe("topo-edge--degraded");
  });

  it("names the vector the percentage came from", () => {
    const { edges } = buildFlow(topo, lossy);
    expect(edges[0].data).toMatchObject({ failLabel: "5.0% loss" });
  });

  it("colours the source node from the loss it cannot see in the fail series", () => {
    const { nodes } = buildFlow(topo, lossy);
    expect(nodes.find((n) => n.id === "n1")?.className).toContain("degraded");
  });
});

describe("buildFlow — back edges", () => {
  const mutual: Matrix = {
    protocol: "tcp", plane: "pod", nodes: ["n1", "n2"],
    cells: [
      { source: "n1", destination: "n2", failRatio: 0.2 },
      { source: "n2", destination: "n1", failRatio: 0.15 },
    ],
    timestamp: "t",
  };

  it("gives opposite paths distinct lanes", () => {
    const { edges } = buildFlow(topo, mutual);
    const forward = edges.find((e) => e.id === "n1->n2");
    const back = edges.find((e) => e.id === "n2->n1");
    expect(forward).toMatchObject({ type: "gutter", interactionWidth: 8, data: { offset: 12 } });
    expect(back).toMatchObject({ type: "gutter", interactionWidth: 8, data: { offset: 20 } });
  });

  it("keeps a westbound path below the intervening node", () => {
    const nodes = [...topo.nodes, { name: "n3", zone: "z1", ready: true }];
    const { edges } = buildFlow({ ...topo, nodes }, { ...mutual, cells: [mutual.cells[1]] });
    expect(edges[0]).toMatchObject({
      source: "n2", target: "n1", type: "gutter", interactionWidth: 20, data: { viaX: undefined, offset: 12 },
    });
  });

  it("separates overlapping routes even with several destinations", () => {
    const nodes = Array.from({ length: 5 }, (_, i) => ({ name: "n" + i, zone: "z", ready: true }));
    const cells = nodes.flatMap(({ name: source }) =>
      nodes.map(({ name: destination }) => ({ source, destination, failRatio: 0.2 })),
    );
    const { edges } = buildFlow({ ...topo, nodes }, { ...mutual, cells });
    expect(edges).toHaveLength(10);
    expect(edges.every((edge) => edge.interactionWidth === 2)).toBe(true);
    expect(new Set(edges.map((edge) => edge.data?.offset)).size).toBe(edges.length);
  });

  it("uses the outer margin across independently packed rows", () => {
    const { edges } = buildFlow(topo, mutual, undefined, 0.6);
    const turns = edges.map((edge) => edge.data?.viaX);
    expect(new Set(turns).size).toBe(2);
    for (const x of turns) {
      expect(x).toBeGreaterThan(280);
      expect(x).toBeLessThan(300);
    }
  });
});

describe("buildFlow — node accessibility", () => {
  it("labels every node with who, where and how", () => {
    const { nodes } = buildFlow(topo, matrix);
    // n1's worst outbound path is 20%, so it reads failing; n2 is not ready.
    expect(nodes.find((n) => n.id === "n1")?.ariaLabel).toBe("n1, zone z1, failing");
    expect(nodes.find((n) => n.id === "n2")?.ariaLabel).toBe("n2, zone z2, failing, not ready");
  });

  it("says healthy in words rather than in the class name's vocabulary", () => {
    const quiet: Matrix = { protocol: "tcp", plane: "pod", nodes: ["n1"], cells: [], timestamp: "t" };
    const oneReady: Topology = { nodes: [{ name: "n1", zone: "z1", ready: true }], agents: [], timestamp: "t" };
    expect(buildFlow(oneReady, quiet).nodes.find((n) => n.id === "n1")?.ariaLabel).toBe("n1, zone z1, healthy");
  });
});

/* ── QA scope 2, findings #1 and #2: nodes:null, agents:full ─────────────── */

const agentsOnly: Topology = {
  nodes: [],
  agents: [
    { id: "a-1", nodeName: "n1", podIP: "10.0.0.1", zone: "z1" },
    { id: "a-2", nodeName: "n2", podIP: "10.0.0.2", zone: "z2" },
    /* A second agent on a node already seen — one lane, not two. */
    { id: "a-3", nodeName: "n1", podIP: "10.0.0.3", zone: "z1" },
  ],
  timestamp: "t",
};

describe("mapNodes ordering", () => {
  /* The controller answers in REGISTRATION order — whichever agent came up
     first — so the map's lanes reshuffled after every rollout and no node was
     ever where the operator last saw it. */
  const node = (name: string) => ({ name, zone: "z1", ready: true });

  /* m02 and m2 are the same NUMBER, so the collator calls them equal and the
     tie-break decides. It has to be the names themselves, not the order the
     controller happened to answer in — that is the very thing this sort exists to
     stop (lib/natural-name). */
  it("reads names the way an operator does, m10 last, and breaks a 02/2 tie the same way every time", () => {
    const registrationOrders = [
      [node("kconmon-prod-m10"), node("kconmon-prod-m2"), node("kconmon-prod-m02")],
      [node("kconmon-prod-m02"), node("kconmon-prod-m10"), node("kconmon-prod-m2")],
    ];

    // A plain codepoint sort puts m10 above m2, because "1" sorts before "2".
    for (const nodes of registrationOrders) {
      const mapped = mapNodes({ nodes, agents: [], timestamp: "t" } as never);
      expect(mapped.nodes.map((n) => n.name)).toEqual([
        "kconmon-prod-m02",
        "kconmon-prod-m2",
        "kconmon-prod-m10",
      ]);
    }
  });

  it("orders the agents-built map too, which is the same map by another route", () => {
    const { nodes, source } = mapNodes({
      nodes: [],
      agents: [
        { agentId: "a1", nodeName: "worker-10", zone: "z1", ready: true },
        { agentId: "a2", nodeName: "worker-2", zone: "z1", ready: true },
      ],
      timestamp: "t",
    } as never);

    expect(source).toBe("agents");
    expect(nodes.map((n) => n.name)).toEqual(["worker-2", "worker-10"]);
  });
});

describe("mapNodes", () => {
  it("prefers the Kubernetes node set whenever the controller has one", () => {
    const { nodes, source } = mapNodes(topo);
    expect(source).toBe("nodes");
    expect(nodes.map((n) => n.name)).toEqual(["n1", "n2"]);
    expect(nodes[1].ready).toBe(false);
  });

  it("falls back to the agents, deduped by node name, when nodes is empty", () => {
    const { nodes, source } = mapNodes(agentsOnly);
    expect(source).toBe("agents");
    expect(nodes.map((n) => n.name)).toEqual(["n1", "n2"]);
    expect(nodes.map((n) => n.zone)).toEqual(["z1", "z2"]);
  });

  it("leaves readiness UNDEFINED off-cluster rather than guessing either way", () => {
    expect(mapNodes(agentsOnly).nodes.every((n) => n.ready === undefined)).toBe(true);
  });

  it("has nothing to draw when both halves are empty", () => {
    expect(mapNodes({ nodes: [], agents: [], timestamp: "t" }).nodes).toHaveLength(0);
  });
});

describe("buildFlow — built from agents", () => {
  it("draws the zone lanes the old empty state said could not be drawn", () => {
    const { nodes, source } = buildFlow(agentsOnly, matrix);
    expect(source).toBe("agents");
    expect(nodes.filter((n) => n.type === "zone").map((n) => (n.data as { label: string }).label)).toEqual([
      "z1",
      "z2",
    ]);
    expect(nodes.filter((n) => n.type === "topoNode").map((n) => n.id)).toEqual(["n1", "n2"]);
  });

  it("takes per-node health from the matrix, the one signal that survives the fallback", () => {
    const { nodes } = buildFlow(agentsOnly, matrix);
    // n1's worst outbound path is 20%.
    expect(nodes.find((n) => n.id === "n1")?.className).toContain("failing");
    // n2 has no outbound problem and, crucially, is NOT condemned for an
    // unknown readiness the way `!n.ready` used to condemn it.
    expect(nodes.find((n) => n.id === "n2")?.className).toContain("topo-node--ok");
  });

  it("announces the readiness gap instead of sounding like a confirmed-ready node", () => {
    const { nodes } = buildFlow(agentsOnly, matrix);
    expect(nodes.find((n) => n.id === "n2")?.ariaLabel).toBe("n2, zone z2, healthy, readiness unknown");
  });

  it("still draws the problem edges between two agent-derived boxes", () => {
    const { edges, problemTotal } = buildFlow(agentsOnly, matrix);
    expect(problemTotal).toBe(1);
    expect(edges[0].id).toBe("n1->n2");
  });
});

describe("unfoldableEmpty", () => {
  it("stays silent when the map has boxes to draw, however they were built", () => {
    expect(
      unfoldableEmpty({ ...agentsOnly, historical: true, unfoldableEvents: 417, eventsFolded: 3 }),
    ).toBeNull();
  });

  it("still fires for a reconstruction with nothing on either side", () => {
    expect(
      unfoldableEmpty({ nodes: [], agents: [], timestamp: "t", historical: true, unfoldableEvents: 417, eventsFolded: 3 }),
    ).toEqual({ unfoldableEvents: 417, eventsFolded: 3 });
  });
});

/* ru The only case in this file that renders the page at all, and the only one with a LocaleProvider. */

const AT = "2026-08-01T12:00:00Z";

const json = (body: unknown) =>
  new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });

describe("TopologyPage — ru", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    /* onlineManager is module-global, so a paused-query case that did not reset it would pause every test after it. */
    onlineManager.setOnline(true);
    /* vitest.setup.ts backs localStorage with ONE Map per test FILE. */
    localStorage.removeItem(LOCALE_STORAGE_KEY);
  });

  it("renders the header and the unfoldable-history note in Russian", async () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, "ru");
    const unfoldable: Topology = {
      nodes: [],
      agents: [],
      timestamp: AT,
      historical: true,
      asOf: AT,
      eventsFolded: 3,
      unfoldableEvents: 417,
      truncated: false,
    };
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) return Promise.resolve(json(unfoldable));
        if (href.includes("/api/v1/promql/query")) {
          return Promise.resolve(json({ status: "success", data: { resultType: "vector", result: [] } }));
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <ThemeProvider>
          <LocaleProvider>
            <TopologyPage />
          </LocaleProvider>
        </ThemeProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByText("На этот момент восстанавливать нечего")).toBeInTheDocument();
    expect(screen.getByRole("heading", { name: "Топология", level: 1 })).toBeInTheDocument();
    expect(
      screen.getByText(
        /^Консоль нашла событий топологии на этот момент и раньше: 417, а свернуть в набор узлов смогла 3: остальные не называют узел, и строить карту не из чего\..*этот отрезок истории восстановить нельзя/,
      ),
    ).toBeInTheDocument();
  });

  /* A dead controller is the one failure an operator opening this page is most
     likely to hit, and the page answered it with a BLANK main: heading, subtitle
     and nothing else. Both branches are pinned — with and without a node set to
     fall back on — because they are two different honest answers, not one. */
  const problem = (status: number, title: string, detail: string) =>
    new Response(JSON.stringify({ type: "about:blank", title, status, detail }), {
      status,
      headers: { "Content-Type": "application/problem+json" },
    });

  it("shows the error card, not a blank page, when the controller is down and nothing was ever loaded", async () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, "ru");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) {
          return Promise.resolve(problem(502, "controller unavailable", "no controller leader answered after retries"));
        }
        if (href.includes("/api/v1/promql/query")) {
          return Promise.resolve(json({ status: "success", data: { resultType: "vector", result: [] } }));
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <ThemeProvider>
          <LocaleProvider>
            <TopologyPage />
          </LocaleProvider>
        </ThemeProvider>
      </QueryClientProvider>,
    );

    const alert = await screen.findByRole("alert");
    expect(alert).toHaveTextContent("Топология недоступна");
    /* The server's own detail, verbatim — that sentence is the only thing that
       tells the operator WHICH half of the system is down. */
    expect(screen.getByTestId("topology-problem")).toHaveTextContent("no controller leader answered after retries");
  });

  it("shows the error card for a proxy 502 that carries no problem+json body", async () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, "ru");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) {
          return Promise.resolve(
            new Response("<html>502 Bad Gateway</html>", {
              status: 502,
              statusText: "Bad Gateway",
              headers: { "Content-Type": "text/html" },
            }),
          );
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <ThemeProvider>
          <LocaleProvider>
            <TopologyPage />
          </LocaleProvider>
        </ThemeProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByRole("alert")).toHaveTextContent("Топология недоступна");
  });

  it("shows the error card when the request never reaches the console at all", async () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, "ru");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) return Promise.reject(new TypeError("Failed to fetch"));
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <ThemeProvider>
          <LocaleProvider>
            <TopologyPage />
          </LocaleProvider>
        </ThemeProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByRole("alert")).toHaveTextContent("Топология недоступна");
  });

  /* The state that actually produced the blank page: react-query's default
     networkMode pauses a query when the browser reports no connection, and a
     PAUSED query is pending WITHOUT fetching — so `isLoading` is false, there
     is no data and no error, and every branch on this page used to opt out at
     once. */
  it("says the request was never sent instead of going blank while the query is paused", async () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, "ru");
    onlineManager.setOnline(false);
    vi.stubGlobal("fetch", vi.fn(() => Promise.resolve(json({}))));
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <ThemeProvider>
          <LocaleProvider>
            <TopologyPage />
          </LocaleProvider>
        </ThemeProvider>
      </QueryClientProvider>,
    );

    expect(await screen.findByRole("alert")).toHaveTextContent("Браузер сообщает, что соединения нет");
  });

  /* The other half of finding #1: an error ON TOP of a node set that did load
     is not the same answer as an error with nothing behind it, and saying
     "Топология недоступна" over a map that is on screen is the dishonest one. */
  it("keeps the loaded node set and downgrades the error to a stale notice", async () => {
    localStorage.setItem(LOCALE_STORAGE_KEY, "ru");
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) {
          return Promise.resolve(problem(502, "controller unavailable", "no controller leader answered after retries"));
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    qc.setQueryData(["topology"], { nodes: [], agents: [], timestamp: AT } satisfies Topology);
    render(
      <QueryClientProvider client={qc}>
        <ThemeProvider>
          <LocaleProvider>
            <TopologyPage />
          </LocaleProvider>
        </ThemeProvider>
      </QueryClientProvider>,
    );

    /* The data-derived state survives the failed refresh… */
    expect(await screen.findByText("Контроллер пока не сообщил ни одного узла")).toBeInTheDocument();
    /* …and the failure is a notice about the REFRESH, not a claim that the page has nothing. */
    const stale = await screen.findByRole("status");
    expect(stale).toHaveTextContent("Данные не обновляются");
    expect(screen.getByTestId("topology-problem")).toHaveTextContent("no controller leader answered after retries");
    expect(screen.queryByText("Топология недоступна")).not.toBeInTheDocument();
  });
});

/* ── a payload the map cannot stand behind ─────────────────────────────────
 *
 * QA scope 4. The map drew whatever the two responses said, and four shapes got
 * through that need no hostile server behind them — three of them producing a
 * React Flow graph with colliding ids, which is a duplicate-key warning today
 * and a box that updates as its twin tomorrow.
 */
describe("buildFlow — a node list that repeats itself or names nothing", () => {
  const T = (over: Partial<Topology>): Topology => ({ nodes: [], agents: [], timestamp: "t", ...over });

  /* A node name IS the React Flow id and the /nodes/{name} link, so a repeat is
     not a second node — it is two boxes nothing can tell apart. The agents
     branch had always deduped; the Kubernetes branch had not. */
  it("draws one box per NAME, so the graph's ids stay unique", () => {
    const { nodes } = buildFlow(
      T({ nodes: [
        { name: "dup", zone: "z1", ready: true },
        { name: "dup", zone: "z2", ready: false },
        { name: "other", zone: "z1", ready: true },
      ] }),
    );

    const ids = nodes.map((n) => n.id);
    expect(new Set(ids).size).toBe(ids.length);
    expect(nodes.filter((n) => n.type === "topoNode").map((n) => n.id)).toEqual(["dup", "other"]);
  });

  it("steps over a row that is null or names no node at all", () => {
    const { nodes } = buildFlow(
      T({ nodes: [null, { name: "", zone: "z", ready: true }, { name: "real", zone: "z", ready: true }] as never }),
    );

    expect(nodes.filter((n) => n.type === "topoNode").map((n) => n.id)).toEqual(["real"]);
  });

  it("has nothing to draw, rather than throwing, when the halves are not lists", () => {
    const { nodes, edges } = buildFlow({ nodes: null, agents: "none", timestamp: "t" } as never);
    expect(nodes).toEqual([]);
    expect(edges).toEqual([]);
  });
});

describe("buildFlow — the lane for nodes with no reported zone", () => {
  /* Not a hypothetical: a cluster whose nodes carry no topology.kubernetes.io/zone
     label answers with `zone: ""` for every one of them, and the lane header
     «{zone} · N nodes» then read « · 10 nodes» — a heading naming nothing, in a
     row of headings that do. */
  const unzoned: Topology = {
    nodes: [{ name: "n1", zone: "", ready: true }, { name: "n2", zone: "", ready: true }],
    agents: [],
    timestamp: "t",
  };

  it("gives the lane a name instead of an empty string", () => {
    const zone = buildFlow(unzoned).nodes.find((n) => n.type === "zone");
    expect(zone?.data).toMatchObject({ label: "no zone reported", count: 2 });
    // The id stays the raw key — it is a handle, not a word.
    expect(zone?.id).toBe("zone:");
  });

  it("carries the same name into what a screen reader hears about the box", () => {
    const box = buildFlow(unzoned).nodes.find((n) => n.id === "n1");
    // The word "zone" belongs to the label, not to the value: it used to be said
    // twice — "zone no zone reported".
    expect(box?.ariaLabel).toBe("n1, no zone reported, healthy");
  });

  it("says it in Russian when that is the reader's language", () => {
    const ruT: Translate<TopologyKey> = (key, vars) => translate(topologyDict, "ru", key, vars);
    const { nodes } = buildFlow(unzoned, undefined, ruT);
    expect(nodes.find((n) => n.type === "zone")?.data).toMatchObject({ label: "зона не указана" });
    expect(nodes.find((n) => n.id === "n1")?.ariaLabel).toBe("n1, зона не указана, в норме");
  });

  it("leaves a zone the controller DID report exactly as it is", () => {
    const zone = buildFlow(topo).nodes.find((n) => n.type === "zone");
    expect(zone?.data).toMatchObject({ label: "z1" });
  });
});

describe("buildFlow — edges the matrix says twice, or names it cannot join", () => {
  const pair = (nodes: string[]): Topology => ({
    nodes: nodes.map((name) => ({ name, zone: "z", ready: true })),
    agents: [],
    timestamp: "t",
  });
  const m = (cells: Matrix["cells"]): Matrix => ({
    protocol: "tcp", plane: "pod", nodes: [], cells, timestamp: "t",
  });

  /* Two cells for one A→B is a matrix the console did not write and cannot
     arbitrate; drawing both gave React Flow two edges under one id and counted
     the same path twice in the "showing N of M" caption. */
  it("draws one edge per ordered pair, keeping the WORST reading of it", () => {
    const { edges, problemTotal } = buildFlow(pair(["a", "b"]), m([
      { source: "a", destination: "b", failRatio: 0.05 },
      { source: "a", destination: "b", failRatio: 0.4 },
    ]));

    expect(edges).toHaveLength(1);
    expect(problemTotal).toBe(1);
    expect(edges[0].data).toMatchObject({ failLabel: "40.0%" });
    expect(edges[0].className).toContain("failing");
  });

  /* `${source}->${destination}` is only injective while no name contains the
     arrow: "a->b"→"c" and "a"→"b->c" are both "a->b->c". */
  it("keeps the edge id injective when a node name contains the arrow", () => {
    const { edges } = buildFlow(pair(["a->b", "c", "a", "b->c"]), m([
      { source: "a->b", destination: "c", failRatio: 0.5 },
      { source: "a", destination: "b->c", failRatio: 0.4 },
    ]));

    expect(edges).toHaveLength(2);
    expect(new Set(edges.map((e) => e.id)).size).toBe(2);
  });

  it("leaves an ordinary pair's id in the shape it always had", () => {
    expect(buildFlow(topo, matrix).edges[0].id).toBe("n1->n2");
  });

  /* Same gate the grid reads its figures through: an edge labelled "NaN%" or
     "Infinity%" is worse than no edge at all. */
  it("refuses a severity that is not a finite number rather than labelling it Infinity", () => {
    const raw = JSON.parse('[{"source":"a","destination":"b","failRatio":1e999}]') as Matrix["cells"];
    const { edges, problemTotal } = buildFlow(pair(["a", "b"]), m(raw));

    expect(edges).toEqual([]);
    expect(problemTotal).toBe(0);
  });

  it("refuses a severity that arrived as a string", () => {
    const { edges } = buildFlow(pair(["a", "b"]), m([
      { source: "a", destination: "b", failRatio: "0.5" },
    ] as never));

    expect(edges).toEqual([]);
  });

  it("steps over a null cell instead of dereferencing it", () => {
    const { edges } = buildFlow(pair(["a", "b"]), m([
      null,
      { source: "a", destination: "b", failRatio: 0.3 },
    ] as never));

    expect(edges).toHaveLength(1);
  });

  it("colours a node from a loss ratio over 100%, which is a claim rather than a corruption", () => {
    const { nodes } = buildFlow(pair(["a", "b"]), m([
      { source: "a", destination: "b", failRatio: null, lossRatio: 1.5 },
    ]));

    expect(nodes.find((n) => n.id === "a")?.className).toContain("failing");
  });
});

describe("mapNodes — names that do not sort themselves", () => {
  const of = (...names: string[]) =>
    mapNodes({ nodes: names.map((name) => ({ name, zone: "z", ready: true })), agents: [], timestamp: "t" })
      .nodes.map((n) => n.name);

  it("reads a run of numbers as numbers, however long they get", () => {
    expect(of("m100", "m10", "m2", "m1")).toEqual(["m1", "m2", "m10", "m100"]);
  });

  it("does not let case decide the order", () => {
    expect(of("M3", "m1", "m2")).toEqual(["m1", "m2", "M3"]);
  });

  it("orders bare numbers and non-Latin names without falling over", () => {
    expect(of("10", "2", "узел-10", "узел-2")).toEqual(["2", "10", "узел-2", "узел-10"]);
  });
});

/* ── a stamp the controller mangled ────────────────────────────────────────
 *
 * `new Date` answers an Invalid Date for anything it cannot read rather than
 * throwing, and toLocaleString prints that verbatim: the header read "as of
 * Invalid Date" for one bad field on an otherwise perfectly good map.
 */
describe("TopologyPage — an asOf the console cannot read", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    onlineManager.setOnline(true);
    localStorage.removeItem(LOCALE_STORAGE_KEY);
  });

  const renderWith = (asOf: unknown) => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) {
          return Promise.resolve(
            json({ nodes: [{ name: "n1", zone: "z", ready: true }], agents: [], timestamp: "t", asOf }),
          );
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return render(
      <QueryClientProvider client={qc}>
        <ThemeProvider><TopologyPage /></ThemeProvider>
      </QueryClientProvider>,
    );
  };

  it("falls back to the Live sentence rather than printing Invalid Date", async () => {
    renderWith("not-a-date");
    expect(await screen.findByText(/^Live zone\/node map\./)).toBeInTheDocument();
    expect(document.body.textContent).not.toMatch(/Invalid Date/);
  });

  it("says the same for a stamp that is not even a string", async () => {
    renderWith(12345);
    expect(await screen.findByText(/^Live zone\/node map\./)).toBeInTheDocument();
    expect(document.body.textContent).not.toMatch(/Invalid Date|NaN/);
  });

  it("still quotes a stamp it CAN read", async () => {
    renderWith("2026-08-01T12:00:00Z");
    expect(await screen.findByText(/^Zone\/node map as of /)).toBeInTheDocument();
  });
});

describe("buildFlow — a fleet far bigger than the picture", () => {
  it("keeps every id unique and every box inside its own lane at 120 nodes", () => {
    const names = Array.from({ length: 120 }, (_, i) => `worker-${String(i).padStart(3, "0")}`);
    const big: Topology = {
      nodes: names.map((name, i) => ({ name, zone: `z${i % 3}`, ready: true })),
      agents: [],
      timestamp: "t",
    };
    /* Every ordered pair a problem, which is 14 280 cells — far past the cap,
       and the shape that used to make the caption count paths twice. */
    const cells = names.flatMap((s) =>
      names.filter((d) => d !== s).slice(0, 3).map((d) => ({ source: s, destination: d, failRatio: 0.5 })),
    );
    const { nodes, edges, problemTotal } = buildFlow(big, {
      protocol: "tcp", plane: "pod", nodes: names, cells, timestamp: "t",
    });

    const boxes = nodes.filter((n) => n.type === "topoNode");
    expect(boxes).toHaveLength(120);
    expect(new Set(nodes.map((n) => n.id)).size).toBe(nodes.length);
    expect(new Set(edges.map((e) => e.id)).size).toBe(edges.length);
    expect(edges).toHaveLength(10); // EDGE_CAP; the rest are counted, not drawn
    expect(problemTotal).toBe(360);
    expect(boxes.every((n) => n.parentId?.startsWith("zone:") && n.extent === "parent")).toBe(true);
  });
});

/*
 * The map, the grid and the cards print ONE number.
 *
 * The edge label rounded to whole percent while every other surface prints one decimal, so a path
 * measured at 9.6% was labelled "10%" and spoken as "10%" by its aria-label — while the edge was
 * drawn degraded and the legend two lines above read "Failing · ≥ 10%". It also collapsed 1.0%, 1.4%
 * and 1.9% into one indistinguishable "1%".
 */
describe("edge label precision", () => {
  it("prints the same one-decimal ratio the grid and the cards print", () => {
    const nearTopo: Topology = {
      nodes: [
        { name: "a", zone: "z", ready: true },
        { name: "b", zone: "z", ready: true },
      ],
      agents: [],
      timestamp: "t",
    };
    const nearMatrix: Matrix = {
      protocol: "tcp",
      plane: "pod",
      nodes: ["a", "b"],
      cells: [{ source: "a", destination: "b", failRatio: 0.096 }],
      timestamp: "t",
    };

    const { edges } = buildFlow(nearTopo, nearMatrix);
    expect(edges[0].data).toMatchObject({ failLabel: "9.6%" });
    // The class and the legend both say sub-10%; the label must not say 10%.
    expect(edges[0].className).toContain("degraded");
    expect(edges[0].ariaLabel).toContain("9.6%");
  });
});

/* ── zone packing: rows instead of one strip ───────────────────────────────
 *
 * All zone boxes went into ONE horizontal row, so 5+ zones overflowed the pane
 * sideways while the canvas above and below stayed empty. lib/zone-layout packs
 * them 2-3 per row; these tests pin the two acceptance shapes (6 zones → rows,
 * 2 zones → the old layout, to the pixel) on buildFlow's output, not the canvas.
 */
describe("buildFlow — zone packing", () => {
  const sixZones: Topology = {
    nodes: Array.from({ length: 6 }, (_, i) => ({ name: `n${i + 1}`, zone: `z${i + 1}`, ready: true })),
    agents: [],
    timestamp: "t",
  };

  it("packs 6 zones into two rows of three instead of one strip", () => {
    const zones = buildFlow(sixZones).nodes.filter((n) => n.type === "zone");
    expect(zones.map((n) => n.position)).toEqual([
      { x: 0, y: 0 },
      { x: 380, y: 0 },
      { x: 760, y: 0 },
      { x: 0, y: 208 },
      { x: 380, y: 208 },
      { x: 760, y: 208 },
    ]);
  });

  it("keeps 2 zones on the exact one-row layout the map always had", () => {
    const zones = buildFlow(topo).nodes.filter((n) => n.type === "zone");
    expect(zones.map((n) => n.position)).toEqual([
      { x: 0, y: 0 },
      { x: 380, y: 0 },
    ]);
  });

  it("keeps an inter-zone edge intact across the row wrap — edges carry ids, never coordinates", () => {
    const m: Matrix = {
      protocol: "tcp", plane: "pod", nodes: [],
      cells: [{ source: "n1", destination: "n4", failRatio: 0.2 }],
      timestamp: "t",
    };
    const { nodes, edges } = buildFlow(sixZones, m);
    /* React Flow recomputes every edge path from its endpoints' live positions
       on each render; buildFlow hands it ids only, so a wrapped row cannot
       orphan the edge. The endpoints really do sit on different rows: */
    const parentY = (id: string) => {
      const box = nodes.find((n) => n.id === id)!;
      return nodes.find((n) => n.id === box.parentId)!.position.y;
    };
    expect(edges).toHaveLength(1);
    expect(edges[0]).toMatchObject({ source: "n1", target: "n4" });
    expect(parentY("n1")).toBe(0);
    expect(parentY("n4")).toBe(208);
  });

  it("lets a 1-node zone keep its own height beside a tall one, and clears the TALL one for the next row", () => {
    /* The external-agent shape: z1 holds 4 nodes (580×192), z2..z5 one each
       (300×128). Two per row; the tiny z2 is top-aligned at its own 128, and
       the second row starts at 192 + 80, under the tall neighbour. */
    const mixed: Topology = {
      nodes: [
        ...["a1", "a2", "a3", "a4"].map((name) => ({ name, zone: "z1", ready: true })),
        ...["b2", "b3", "b4", "b5"].map((name, i) => ({ name, zone: `z${i + 2}`, ready: true })),
      ],
      agents: [],
      timestamp: "t",
    };
    const zones = buildFlow(mixed).nodes.filter((n) => n.type === "zone");
    expect(zones.map((n) => n.position)).toEqual([
      { x: 0, y: 0 },
      { x: 660, y: 0 },
      { x: 0, y: 272 },
      { x: 380, y: 272 },
      { x: 0, y: 480 },
    ]);
    expect(zones.find((n) => n.id === "zone:z1")?.style).toMatchObject({ width: 580, height: 192 });
    expect(zones.find((n) => n.id === "zone:z2")?.style).toMatchObject({ width: 300, height: 128 });
  });

  it("packs a Time-Machine reconstruction exactly like the live map — one buildFlow serves both", () => {
    const past: Topology = {
      ...sixZones,
      historical: true,
      asOf: "2026-08-01T12:00:00Z",
      eventsFolded: 6,
      unfoldableEvents: 0,
      truncated: false,
    };
    expect(buildFlow(past).nodes.map((n) => n.position)).toEqual(
      buildFlow(sixZones).nodes.map((n) => n.position),
    );
  });
});

/* ── M4-1/M4-5: the tool surface and the mono data face ──────────────────────
 *
 * Class pins, because jsdom lays nothing out: the map must sit straight on the
 * page (no Card between the shell's column and the working surface) under the
 * slim tool header, and the node labels — identifiers — must wear mono-data
 * (.topo-node's own 13px already matches the face's size, so nothing shifts).
 */
describe("TopologyPage — the tool surface", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    onlineManager.setOnline(true);
  });

  const renderDrawn = () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) {
          return Promise.resolve(
            json({ nodes: [{ name: "n1", zone: "z", ready: true }], agents: [], timestamp: "t" }),
          );
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return render(
      <QueryClientProvider client={qc}>
        <ThemeProvider><TopologyPage /></ThemeProvider>
      </QueryClientProvider>,
    );
  };

  it("draws the map on the page itself: slim tool header, no card around the working surface", async () => {
    const { container } = renderDrawn();
    await screen.findByTitle("n1");
    expect(screen.getByRole("heading", { level: 1 }).className).toContain("text-lg");
    const pane = container.querySelector(".react-flow");
    expect(pane).not.toBeNull();
    expect((pane as HTMLElement).closest(".shadow-card")).toBeNull();
  });

  it("sets the node labels in the mono data face", async () => {
    renderDrawn();
    const label = await screen.findByTitle("n1");
    expect(label.className).toContain("mono-data");
    expect(label).toHaveTextContent("n1");
  });
});

/* ── the map's zoom bounds, and the label an edge gains under the pointer ──
 *
 * React Flow's own zoom floor is 0.5 and fitView honours it, so on a 375px
 * phone the fitted map showed one corner of the fleet with the rest hanging
 * off the right edge. The floor is 0.1 now, on the map AND in the fit options
 * (fitView stops at whichever is higher), and the fit's maxZoom is 1 so a
 * one-box historical map is never inflated to twice its size. The control's
 * own fitView reads the same object, which is what keeps the two in step.
 */
describe("TopologyPage — the map's zoom bounds", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    flowSpy.props = null;
    flowSpy.api.fitView.mockClear();
  });

  const renderWithMatrix = () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) return Promise.resolve(json(topo));
        if (href.startsWith("/api/v1/matrix")) return Promise.resolve(json(matrix));
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return render(
      <QueryClientProvider client={qc}>
        <ThemeProvider><TopologyPage /></ThemeProvider>
      </QueryClientProvider>,
    );
  };

  it("lets the map zoom out to 0.1 and fits between that floor and 1", async () => {
    renderWithMatrix();
    await screen.findByTitle("n1");
    expect(flowProps().minZoom).toBe(0.1);
    expect(flowProps().fitViewOptions).toEqual({ padding: 0.15, minZoom: 0.1, maxZoom: 1 });
    // The two constants the page exports are the same numbers, by construction.
    expect(MAP_MIN_ZOOM).toBe(0.1);
    expect(FIT_VIEW_OPTIONS).toEqual({ padding: 0.15, minZoom: 0.1, maxZoom: 1 });
  });

  it("fits through the control with the very same options, so a one-box map is never inflated", async () => {
    renderWithMatrix();
    await screen.findByTitle("n1");
    fireEvent.click(screen.getByRole("button", { name: "Fit the whole map" }));
    expect(flowSpy.api.fitView).toHaveBeenCalledTimes(1);
    expect(flowSpy.api.fitView).toHaveBeenCalledWith({ padding: 0.15, minZoom: 0.1, maxZoom: 1 });
  });

  it("reveals the failure ratio while an edge is hovered and takes it back on leave, with no onEdgeClick to lean on", async () => {
    renderWithMatrix();
    await screen.findByTitle("n1");
    const edge = flowProps().edges.find((e) => e.id === "n1->n2");
    expect(edge).toBeDefined();
    // Quiet by default: the percentage is Progressive Disclosure, not a permanent label.
    expect(edge?.label).toBeUndefined();
    /* Hover is all the edge is asked for. React Flow marks every edge `inactive`
       (pointer-events: none) while the map is not selectable and has no
       onEdgeClick; index.css gives the edge its pointer events back, so the page
       must not paper over that with a click handler it does not want. */
    expect(flowProps().onEdgeClick).toBeUndefined();
    expect(flowProps().elementsSelectable).toBe(false);

    act(() => flowProps().onEdgeMouseEnter({}, edge as Edge));
    expect(flowProps().edges.find((e) => e.id === "n1->n2")?.label).toBe("20.0%");

    act(() => flowProps().onEdgeMouseLeave({}, edge as Edge));
    expect(flowProps().edges.find((e) => e.id === "n1->n2")?.label).toBeUndefined();
  });
});

/* ── an agent that has no Kubernetes node ──────────────────────────────────
 *
 * A bare host registers with the controller like any other agent, but no
 * informer will ever list a node for it. It used to be drawn ONLY when the
 * controller had no node view at all (the agents-built map); on kind/prod it
 * lived in agents[] and never reached the picture. The label is the one
 * evidence of a bare host (lib/agents.ts), and it decides the badge for a box
 * from either half of the response: the fold puts the host into nodes[] too.
 */
const withExternal: Topology = {
  nodes: [
    { name: "n1", zone: "z1", ready: true },
    { name: "n2", zone: "z2", ready: false },
  ],
  agents: [
    { id: "a-1", nodeName: "n1", podIP: "10.0.0.1", zone: "z1" },
    { id: "a-2", nodeName: "n2", podIP: "10.0.0.2", zone: "z2" },
    { id: "edge-01-agent", nodeName: "edge-01", podIP: "192.0.2.10", zone: "z1", labels: { [EXTERNAL_LABEL]: "true" } },
  ],
  timestamp: "t",
};

describe("mapNodes — an external agent beside the Kubernetes nodes", () => {
  it("draws the bare host into the node-built map without changing where the map came from", () => {
    const { nodes, source } = mapNodes(withExternal);
    expect(source).toBe("nodes");
    expect(nodes.map((n) => n.name)).toEqual(["edge-01", "n1", "n2"]);
  });

  it("marks it external, in the zone it registered with, and with readiness UNKNOWN", () => {
    const edge = mapNodes(withExternal).nodes.find((n) => n.name === "edge-01");
    expect(edge).toEqual({ name: "edge-01", zone: "z1", ready: undefined, external: true });
  });

  it("leaves the Kubernetes nodes exactly as the informer said", () => {
    const { nodes } = mapNodes(withExternal);
    expect(nodes.find((n) => n.name === "n1")).toEqual({ name: "n1", zone: "z1", ready: true, external: false });
    expect(nodes.find((n) => n.name === "n2")).toEqual({ name: "n2", zone: "z2", ready: false, external: false });
  });

  /* An agent the informer has not listed a node for yet is what an informer lag
     looks like; without the label there is no evidence of a bare host, and a
     transient box with a badge painted from absence would be a guess. */
  it("does not draw an UNLABELLED agent whose node is merely missing from the list", () => {
    const lagging: Topology = {
      ...withExternal,
      agents: [...withExternal.agents, { id: "a-9", nodeName: "n9", podIP: "10.0.0.9", zone: "z1" }],
    };
    expect(mapNodes(lagging).nodes.map((n) => n.name)).toEqual(["edge-01", "n1", "n2"]);
  });

  /* The Time Machine's shape: the fold lists every registered agent's node,
     ready: true because readiness there is presence-derived, and the label
     rides on the agent. A bare host has no Kubernetes node for readiness to
     come from, so the box may not carry that true. */
  it("badges a host the fold ALSO listed as a node, and drops the readiness the fold invented", () => {
    const folded: Topology = {
      nodes: [
        { name: "n1", zone: "z1", ready: true },
        { name: "edge-01", zone: "z1", ready: true },
      ],
      agents: [
        { id: "a-1", nodeName: "n1", podIP: "", zone: "z1" },
        { id: "edge-01-agent", nodeName: "edge-01", podIP: "", zone: "z1", labels: { [EXTERNAL_LABEL]: "true" } },
      ],
      timestamp: "t",
      historical: true,
    };
    const { nodes, source } = mapNodes(folded);
    expect(source).toBe("nodes");
    expect(nodes.find((n) => n.name === "edge-01")).toEqual({ name: "edge-01", zone: "z1", ready: undefined, external: true });
    expect(nodes.find((n) => n.name === "n1")).toEqual({ name: "n1", zone: "z1", ready: true, external: false });
  });

  it("badges the bare host on the agents-built map too", () => {
    const { nodes, source } = mapNodes({ ...withExternal, nodes: [] });
    expect(source).toBe("agents");
    expect(nodes.map((n) => [n.name, n.external])).toEqual([
      ["edge-01", true],
      ["n1", false],
      ["n2", false],
    ]);
  });
});

describe("buildFlow — an external agent beside the Kubernetes nodes", () => {
  it("draws the bare host in its zone's lane and writes external into the box", () => {
    const { nodes, source } = buildFlow(withExternal, matrix);
    expect(source).toBe("nodes");
    expect(nodes.find((n) => n.id === "zone:z1")?.data).toMatchObject({ label: "z1", count: 2 });
    const edge = nodes.find((n) => n.id === "edge-01");
    expect(edge?.parentId).toBe("zone:z1");
    expect(edge?.data).toEqual({ label: "edge-01", ready: undefined, health: "ok", external: true });
  });

  it("tells a screen reader it is an external agent, and why readiness is unknown", () => {
    const { nodes } = buildFlow(withExternal, matrix);
    expect(nodes.find((n) => n.id === "edge-01")?.ariaLabel).toBe("edge-01, zone z1, healthy, external agent, readiness unknown");
    // The in-cluster boxes are announced exactly as before.
    expect(nodes.find((n) => n.id === "n1")?.ariaLabel).toBe("n1, zone z1, failing");
    expect(nodes.find((n) => n.id === "n2")?.ariaLabel).toBe("n2, zone z2, failing, not ready");
  });

  it("says it in Russian when that is the reader's language", () => {
    const ruT: Translate<TopologyKey> = (key, vars) => translate(topologyDict, "ru", key, vars);
    const { nodes } = buildFlow(withExternal, matrix, ruT);
    expect(nodes.find((n) => n.id === "edge-01")?.ariaLabel).toBe("edge-01, зона z1, в норме, внешний агент, готовность неизвестна");
  });

  it("colours it from the matrix, the one signal a bare host has, and never condemns it for readiness", () => {
    const failing: Matrix = {
      protocol: "tcp", plane: "pod", nodes: ["edge-01", "n1"],
      cells: [{ source: "edge-01", destination: "n1", failRatio: 0.5 }],
      timestamp: "t",
    };
    expect(buildFlow(withExternal, failing).nodes.find((n) => n.id === "edge-01")?.className).toContain("failing");
    expect(buildFlow(withExternal, matrix).nodes.find((n) => n.id === "edge-01")?.className).toContain("topo-node--ok");
  });

  it("draws a problem edge to and from the bare host like any other box", () => {
    const both: Matrix = {
      protocol: "tcp", plane: "pod", nodes: ["edge-01", "n1"],
      cells: [
        { source: "edge-01", destination: "n1", failRatio: 0.5 },
        { source: "n1", destination: "edge-01", failRatio: 0.3 },
      ],
      timestamp: "t",
    };
    const { edges } = buildFlow(withExternal, both);
    expect(edges.map((e) => e.id).sort()).toEqual(["edge-01->n1", "n1->edge-01"]);
  });
});

describe("a fleet with no external agents", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  /* Every in-cluster agent's node is in nodes[], so nothing merges, and every
     box is the box it was: same ids, same order, same classes, same words.
     Pinned field by field rather than by snapshot so a change here names
     what moved. */
  const fleet: Topology = {
    ...topo,
    agents: [
      { id: "a-1", nodeName: "n1", podIP: "10.0.0.1", zone: "z1" },
      { id: "a-2", nodeName: "n2", podIP: "10.0.0.2", zone: "z2" },
    ],
  };

  it("builds the very same picture out of buildFlow", () => {
    for (const input of [topo, fleet]) {
      const { nodes, edges, source, problemTotal } = buildFlow(input, matrix);
      expect(source).toBe("nodes");
      expect(problemTotal).toBe(1);
      expect(nodes.map((n) => [n.id, n.type, n.parentId, n.className])).toEqual([
        ["zone:z1", "zone", undefined, "topo-zone"],
        ["zone:z2", "zone", undefined, "topo-zone"],
        ["n1", "topoNode", "zone:z1", "topo-node topo-node--failing"],
        ["n2", "topoNode", "zone:z2", "topo-node topo-node--failing"],
      ]);
      expect(nodes.map((n) => n.ariaLabel)).toEqual([undefined, undefined, "n1, zone z1, failing", "n2, zone z2, failing, not ready"]);
      expect(nodes.find((n) => n.id === "n1")?.data).toEqual({ label: "n1", ready: true, health: "failing", external: false });
      expect(nodes.find((n) => n.id === "n2")?.data).toEqual({ label: "n2", ready: false, health: "failing", external: false });
      expect(edges.map((e) => e.id)).toEqual(["n1->n2"]);
    }
  });

  it("puts no external badge and no provenance notice on the page", async () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) return Promise.resolve(json(fleet));
        if (href.includes("/api/v1/promql/query")) {
          return Promise.resolve(json({ status: "success", data: { resultType: "vector", result: [] } }));
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    render(
      <QueryClientProvider client={qc}>
        <ThemeProvider><TopologyPage /></ThemeProvider>
      </QueryClientProvider>,
    );
    await screen.findByTestId("edge-caption");
    expect(document.querySelectorAll(".react-flow__node.topo-node")).toHaveLength(2);
    expect(screen.queryByText("external")).not.toBeInTheDocument();
    expect(screen.queryByTestId("topology-from-agents")).not.toBeInTheDocument();
    expect(screen.getByLabelText("n1, zone z1, healthy")).toBeInTheDocument();
    expect(screen.getByLabelText("n2, zone z2, failing, not ready")).toBeInTheDocument();
  });
});

describe("TopologyPage — an external agent on the live map", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
  });

  const renderLive = (topology: Topology) => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) return Promise.resolve(json(topology));
        if (href.includes("/api/v1/promql/query")) {
          return Promise.resolve(json({ status: "success", data: { resultType: "vector", result: [] } }));
        }
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return render(
      <QueryClientProvider client={qc}>
        <ThemeProvider><TopologyPage /></ThemeProvider>
      </QueryClientProvider>,
    );
  };

  it("draws the bare host beside the Kubernetes nodes, wearing the external badge", async () => {
    renderLive(withExternal);
    await screen.findByTestId("edge-caption");
    const box = screen.getByLabelText("edge-01, zone z1, healthy, external agent, readiness unknown");
    expect(within(box).getByText("external")).toBeInTheDocument();
    expect(within(box).getByText("edge-01")).toBeInTheDocument();
    // The badge is identity, not a health tier: no "not ready", nothing red on a quiet host.
    expect(within(box).queryByText("not ready")).not.toBeInTheDocument();
    expect(box).toHaveClass("topo-node--ok");
  });

  it("keeps the map's provenance: no 'built from registered agents' notice for a fleet the informer listed", async () => {
    renderLive(withExternal);
    await screen.findByTestId("edge-caption");
    expect(screen.queryByTestId("topology-from-agents")).not.toBeInTheDocument();
    expect(document.querySelectorAll(".react-flow__node.topo-node")).toHaveLength(3);
  });

  it("badges the in-cluster boxes with nothing new", async () => {
    renderLive(withExternal);
    await screen.findByTestId("edge-caption");
    expect(screen.getAllByText("external")).toHaveLength(1);
    expect(within(screen.getByLabelText("n1, zone z1, healthy")).queryByText("external")).not.toBeInTheDocument();
  });
});

/* ── WB13: the page on a 375px phone and in the light theme ──────────────── */
describe("TopologyPage — on a phone and in the light theme", () => {
  afterEach(() => {
    cleanup();
    vi.unstubAllGlobals();
    restoreViewport();
    resetTheme();
  });

  const renderMap = () => {
    vi.stubGlobal(
      "fetch",
      vi.fn((url: string) => {
        const href = String(url);
        if (href.startsWith("/api/v1/topology")) return Promise.resolve(json(topo));
        if (href.startsWith("/api/v1/matrix")) return Promise.resolve(json(matrix));
        return Promise.resolve(json({}));
      }),
    );
    const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
    return render(
      <QueryClientProvider client={qc}>
        <ThemeProvider><TopologyPage /></ThemeProvider>
      </QueryClientProvider>,
    );
  };

  it("keeps everything wider than a 375px phone inside a scroller of its own", async () => {
    emulatePhone();
    renderMap();
    await screen.findByTitle("n1");
    expect(phoneOverflowHazards(document.body)).toEqual([]);
  });

  it("stacks the zones in one column on a portrait screen and keeps them in a row otherwise", async () => {
    const zoneX = () =>
      ((flowSpy.props as unknown as { nodes: { type?: string; position: { x: number; y: number } }[] }).nodes ?? [])
        .filter((n) => n.type === "zone")
        .map((n) => n.position);

    renderMap();
    await screen.findByTitle("n1");
    const landscape = zoneX();
    expect(landscape).toHaveLength(2);
    expect(landscape[0].y).toBe(landscape[1].y);
    cleanup();

    vi.stubGlobal("matchMedia", (query: string) => ({
      matches: query === "(orientation: portrait)",
      media: query,
      onchange: null,
      addEventListener: () => {},
      removeEventListener: () => {},
      addListener: () => {},
      removeListener: () => {},
      dispatchEvent: () => false,
    }));
    renderMap();
    await screen.findByTitle("n1");
    const portrait = zoneX();
    expect(portrait).toHaveLength(2);
    expect(portrait[0].x).toBe(portrait[1].x);
    expect(portrait[1].y).toBeGreaterThan(portrait[0].y);
  });

  it("draws every colour from a token the light theme restyles", async () => {
    startInLight();
    renderMap();
    await screen.findByTitle("n1");
    expect(document.documentElement).toHaveClass("light");
    expect(lightThemeHazards(document.body)).toEqual([]);
  });
});

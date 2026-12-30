import { QueryClient, QueryClientProvider } from "@tanstack/react-query";
import { cleanup, fireEvent, render, screen, waitFor } from "@testing-library/react";
import { afterEach, describe, expect, it, vi } from "vitest";
import { LocaleProvider } from "@/lib/i18n";
import { mtrDetailDict } from "@/lib/i18n/dict/mtr-detail";
import { investigateDict } from "@/lib/i18n/dict/investigate";
import { investigationSourcesDict } from "@/lib/i18n/dict/investigation-sources";
import { TraceList } from "./mtr-trace-list";
import { episodeTriggerLine } from "./copy-report-button";

/* A hop address is whatever answered the probe: markup, quotes, a bidi override and a lone
   surrogate-free emoji must reach the clipboard exactly as the console rendered them. */
const HOSTILE = `<img src=x onerror=alert(1)>"&'‮🛰`;

/* The console's rendering of a report: three header lines and `mtr -r`, trailing spaces and the
   final newline included. The page must not trim, escape or re-wrap any of it. */
const REPORT_TEXT =
  "kconmon-ng 3.0.0 trace: ICMP echo, 1000 bytes, 200 cycles at 1s, host network\n" +
  "Trigger: gateway loss 6.0% over 60s at 2026-11-30T11:10:51Z\n" +
  "Start: 2026-11-30T11:11:42+0000\n" +
  "HOST: adm-kuber-10                Loss%   Snt   Last   Avg  Best  Wrst StDev\n" +
  "  1.|-- 213.133.96.127             1.7%   200    9.2  10.5   0.2  43.9  10.9\n" +
  `  2.|-- ${HOSTILE}  5.0%   200   11.0  11.0   0.3  40.0   9.0\n` +
  "  3.|-- ???                       100.0   200    0.0   0.0   0.0   0.0   0.0\n";

const json = (body: unknown) =>
  new Response(JSON.stringify(body), { status: 200, headers: { "Content-Type": "application/json" } });

function renderList() {
  const fetchMock = vi.fn((url: string) => {
    if (url.includes("/api/v1/mtr/snapshots/s-1/traces")) {
      return Promise.resolve(
        json({
          traces: [
            {
              id: 2,
              recordedAt: "2026-11-30T11:15:02Z",
              success: true,
              durationNs: 200_000_000_000,
              hops: [{ number: 1, ip: "213.133.96.127", rtt: 10_500_000, lossRatio: 0.017 }],
              runId: "2b0c6a0e-6f0a-4a63-9d4f-111111111111",
              episode: {
                reportId: "2b0c6a0e-6f0a-4a63-9d4f-111111111111",
                trigger: { kind: "gateway", lossRatio: 0.06, window: 60_000_000_000, at: "2026-11-30T11:10:51Z" },
                text: REPORT_TEXT,
              },
            },
            {
              id: 1,
              recordedAt: "2026-11-30T10:00:00Z",
              success: true,
              durationNs: 12_000_000_000,
              hops: [{ number: 1, ip: "213.133.96.127", rtt: 10_000_000, lossRatio: 0 }],
              runId: "c3",
            },
          ],
          nextCursor: "",
          scanned: 2,
        }),
      );
    }
    return Promise.resolve(new Response("not found", { status: 404 }));
  });
  vi.stubGlobal("fetch", fetchMock);
  const qc = new QueryClient({ defaultOptions: { queries: { retry: false } } });
  return render(
    <QueryClientProvider client={qc}>
      <LocaleProvider>
        <TraceList snapshotID="s-1" traceCount={2} />
      </LocaleProvider>
    </QueryClientProvider>,
  );
}

afterEach(() => {
  cleanup();
  vi.unstubAllGlobals();
  vi.restoreAllMocks();
});

describe("episode traces on the MTR page", () => {
  it("badges an episode trace and copies its report byte for byte", async () => {
    const writeText = vi.fn(() => Promise.resolve());
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText } });
    const { container } = renderList();

    const badges = await screen.findAllByText("episode");
    expect(badges).toHaveLength(1);
    expect(badges[0].getAttribute("title")).toBe(
      "Taken by the agent during a loss episode: gateway loss 6.0% over 60s at 2026-11-30T11:10:51Z",
    );

    const rows = screen.getAllByRole("button", { expanded: false });
    fireEvent.click(rows[0]);
    fireEvent.click(await screen.findByRole("button", { name: "Copy as mtr report" }));
    await waitFor(() => expect(writeText).toHaveBeenCalledTimes(1));
    expect(writeText.mock.calls[0]).toEqual([REPORT_TEXT]);
    expect(await screen.findByText("Copied")).toBeTruthy();
    // The hostile hop went to the clipboard, not into the page as markup.
    expect(container.querySelector("img")).toBeNull();
  });

  it("offers no copy for a trace the console dispatched", async () => {
    renderList();
    await screen.findByText("episode");
    const rows = screen.getAllByRole("button", { expanded: false });
    fireEvent.click(rows[1]);
    await waitFor(() => expect(screen.getAllByRole("button", { expanded: true })).toHaveLength(1));
    expect(screen.queryByRole("button", { name: "Copy as mtr report" })).toBeNull();
  });

  it("says so when the browser refuses the clipboard", async () => {
    vi.stubGlobal("navigator", { ...navigator, clipboard: { writeText: () => Promise.reject(new Error("denied")) } });
    renderList();
    await screen.findByText("episode");
    fireEvent.click(screen.getAllByRole("button", { expanded: false })[0]);
    fireEvent.click(await screen.findByRole("button", { name: "Copy as mtr report" }));
    expect(await screen.findByText("The browser refused the clipboard")).toBeTruthy();
  });

  it("reads the trigger off the report's own line", () => {
    expect(episodeTriggerLine(REPORT_TEXT)).toBe("gateway loss 6.0% over 60s at 2026-11-30T11:10:51Z");
    expect(episodeTriggerLine("no header")).toBe("");
  });
});

describe("the trace keys exist in every dictionary", () => {
  const cases: [string, Record<string, Record<string, string>>, string[]][] = [
    [
      "mtr-detail",
      mtrDetailDict as unknown as Record<string, Record<string, string>>,
      ["traces.episode", "traces.episode.title", "traces.copy", "traces.copied", "traces.copy.refused", "traces.copy.noClipboard"],
    ],
    ["investigate", investigateDict as unknown as Record<string, Record<string, string>>, ["kind.trace", "source.name.traces"]],
    [
      "investigation-sources",
      investigationSourcesDict as unknown as Record<string, Record<string, string>>,
      ["entry.trace.title", "entry.trace.detail"],
    ],
  ];
  for (const [name, dict, keys] of cases) {
    it(name, () => {
      const locales = Object.keys(dict);
      expect(locales.length).toBeGreaterThanOrEqual(2);
      for (const locale of locales) {
        for (const key of keys) {
          expect(typeof dict[locale][key], `${name} ${locale} ${key}`).toBe("string");
          expect(dict[locale][key].length, `${name} ${locale} ${key}`).toBeGreaterThan(0);
        }
      }
    });
  }
});

import { useCallback, useEffect, useRef, useState } from "react";
import { Button } from "@/components/ui/button";
import { useT } from "@/lib/i18n";
import { mtrDetailDict } from "@/lib/i18n/dict/mtr-detail";

const NOTE_TTL_MS = 2500;

/** episodeTriggerLine is the report's own "Trigger:" line without its label: the console rendered
 *  it, so the page never re-derives the wording. */
export function episodeTriggerLine(text: string): string {
  const line = text.split("\n").find((l) => l.startsWith("Trigger: "));
  return line === undefined ? "" : line.slice("Trigger: ".length);
}

/**
 * CopyReportButton puts an episode trace on the clipboard exactly as the console rendered it — the
 * three header lines and `mtr -r` — because a provider ticket wants it attached as it is, never
 * retyped (uplink card A.7). The text is handed over untouched: no trimming, no escaping.
 */
export function CopyReportButton({ text }: { text: string }) {
  const t = useT(mtrDetailDict);
  const [note, setNote] = useState<string | undefined>();
  const timer = useRef<ReturnType<typeof setTimeout> | undefined>(undefined);
  useEffect(() => () => clearTimeout(timer.current), []);

  const copy = useCallback(async () => {
    clearTimeout(timer.current);
    const clipboard = navigator.clipboard;
    if (!clipboard || typeof clipboard.writeText !== "function") {
      setNote(t("traces.copy.noClipboard"));
      return;
    }
    try {
      await clipboard.writeText(text);
      setNote(t("traces.copied"));
      timer.current = setTimeout(() => setNote(undefined), NOTE_TTL_MS);
    } catch {
      setNote(t("traces.copy.refused"));
    }
  }, [t, text]);

  return (
    <span className="inline-flex items-center gap-2">
      <Button type="button" variant="outline" size="sm" onClick={() => void copy()}>
        {t("traces.copy")}
      </Button>
      <span role="status" aria-live="polite" className="text-xs text-muted-foreground">
        {note ?? ""}
      </span>
    </span>
  );
}

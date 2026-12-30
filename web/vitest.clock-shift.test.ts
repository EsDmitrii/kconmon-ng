import { afterEach, describe, expect, it, vi } from "vitest";
import { realDate } from "./vitest.clock-shift";

const DAY = 86_400_000;
const clockShiftDays = Number(process.env.KCONMON_TEST_CLOCK_SHIFT_DAYS ?? 0);
// `|| 0`: Date() drops the milliseconds, and Math.round of a few negative ms is -0.
const daysAhead = (ms: number) => Math.round((ms - realDate.now()) / DAY) || 0;

// The nightly run would pass on an unshifted clock just as well, so this checks that the variable
// it sets still moves the clock every test sees.
describe("the suite clock", () => {
  afterEach(() => {
    vi.useRealTimers();
  });

  it("runs KCONMON_TEST_CLOCK_SHIFT_DAYS ahead of the wall clock", () => {
    expect(daysAhead(Date.now())).toBe(clockShiftDays);
    expect(daysAhead(new Date().getTime())).toBe(clockShiftDays);
    expect(daysAhead(realDate.parse(Date()))).toBe(clockShiftDays);
    expect(new Date(0).getTime()).toBe(0);
    expect(new Date()).toBeInstanceOf(Date);
  });

  it("starts fake timers from the shifted now and keeps the shift after them", () => {
    vi.useFakeTimers();
    expect(daysAhead(Date.now())).toBe(clockShiftDays);
    vi.advanceTimersByTime(DAY);
    expect(daysAhead(Date.now())).toBe(clockShiftDays + 1);
    vi.useRealTimers();
    expect(daysAhead(Date.now())).toBe(clockShiftDays);
  });

  it("gives a test that pins the time exactly that time", () => {
    vi.setSystemTime(new Date("2026-03-01T12:00:00Z"));
    expect(new Date().toISOString()).toBe("2026-03-01T12:00:00.000Z");
    vi.useRealTimers();
    expect(daysAhead(Date.now())).toBe(clockShiftDays);
  });
});

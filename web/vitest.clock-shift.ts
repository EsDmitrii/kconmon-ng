// KCONMON_TEST_CLOCK_SHIFT_DAYS moves the suite's wall clock that many days ahead; the nightly
// workflow runs every test a year on to find date bombs (a hardcoded year, a fixture that expires,
// a "now" a test assumes). Only Date moves: timers and performance.now() keep real time. Fake
// timers start from the shifted now, and vi.setSystemTime still gives a test exactly the time it
// pins.
const raw = process.env.KCONMON_TEST_CLOCK_SHIFT_DAYS;

export const realDate = globalThis.Date;
export const clockShiftDays = raw ? Number(raw) : 0;

if (!Number.isFinite(clockShiftDays)) {
  throw new Error(`KCONMON_TEST_CLOCK_SHIFT_DAYS=${raw} is not a number of days`);
}

if (clockShiftDays !== 0) {
  const shiftMs = clockShiftDays * 86_400_000;
  const now = () => realDate.now() + shiftMs;
  globalThis.Date = new Proxy(realDate, {
    construct(target, args, newTarget) {
      return Reflect.construct(target, args.length === 0 ? [now()] : args, newTarget);
    },
    apply() {
      return new realDate(now()).toString();
    },
    get(target, prop, receiver) {
      return prop === "now" ? now : Reflect.get(target, prop, receiver);
    },
  });
}

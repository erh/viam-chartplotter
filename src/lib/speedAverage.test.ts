import { describe, it, expect } from "vitest";
import { SpeedAverager, etaWindowMs, etaMinutes } from "./speedAverage";

// Ported to mobile/test/speed_average_test.dart — keep the cases in sync.

// One reading per second from t = 0 to `secs` (inclusive).
function feed(a: SpeedAverager, secs: number, v: (i: number) => number, from = 0) {
  for (let i = from; i <= secs; i++) a.add(i * 1000, v(i));
}

describe("etaWindowMs", () => {
  it("10 s under an hour, 30 s under 12 h, 60 s beyond", () => {
    expect(etaWindowMs(5)).toBe(10_000);
    expect(etaWindowMs(59.9)).toBe(10_000);
    expect(etaWindowMs(60)).toBe(30_000);
    expect(etaWindowMs(12 * 60 - 1)).toBe(30_000);
    expect(etaWindowMs(12 * 60)).toBe(60_000);
    expect(etaWindowMs(Infinity)).toBe(60_000);
  });
});

describe("SpeedAverager", () => {
  it("is null before any sample", () => {
    expect(new SpeedAverager().average()).toBeNull();
  });

  it("is null until readings span 10 s", () => {
    const a = new SpeedAverager();
    feed(a, 9, () => 6);
    expect(a.warm).toBe(false);
    expect(a.average()).toBeNull();
    a.add(10_000, 6);
    expect(a.warm).toBe(true);
    expect(a.average()).toBeCloseTo(6);
  });

  it("averages only the requested window", () => {
    const a = new SpeedAverager();
    feed(a, 60, (i) => (i <= 30 ? 2 : 8)); // 2 kn for 30 s, then 8 kn
    expect(a.average(10_000)).toBeCloseTo(8);
    expect(a.average(30_000)).toBeCloseTo(8);
    // 60 s window: t = 1..60 → 30 samples of 2, 30 of 8.
    expect(a.average(60_000)).toBeCloseTo(5);
  });

  it("uses what it has when the window is longer than the history", () => {
    const a = new SpeedAverager();
    feed(a, 10, (i) => (i % 2 === 0 ? 5 : 7)); // 11 samples, six 5s and five 7s
    expect(a.average(60_000)).toBeCloseTo((6 * 5 + 5 * 7) / 11);
  });

  it("ignores non-finite readings", () => {
    const a = new SpeedAverager();
    feed(a, 10, () => 5);
    a.add(11_000, NaN);
    a.add(12_000, Infinity);
    expect(a.average()).toBeCloseTo(5);
  });

  it("starts over (and warms up again) when time steps backwards", () => {
    const a = new SpeedAverager();
    feed(a, 20, () => 100);
    a.add(5000, 4);
    expect(a.average()).toBeNull();
    feed(a, 15, () => 4, 6);
    expect(a.average()).toBeCloseTo(4);
  });

  it("smooths jitter: 1 Hz readings alternating 5/7 kn average 6", () => {
    const a = new SpeedAverager();
    feed(a, 29, (i) => (i % 2 === 0 ? 5 : 7));
    expect(a.average()).toBeCloseTo(6);
  });
});

describe("etaMinutes", () => {
  const minutesFor = (nm: number) => (v: number) => (nm / v) * 60;

  it("is null while warming up or stopped", () => {
    const a = new SpeedAverager();
    feed(a, 5, () => 6);
    expect(etaMinutes(a, minutesFor(3), 0.1)).toBeNull();
    const b = new SpeedAverager();
    feed(b, 20, () => 0.05);
    expect(etaMinutes(b, minutesFor(3), 0.1)).toBeNull();
  });

  // 2 kn for the first 30 s, then 8 kn: the 10 s and 30 s windows see 8 kn,
  // the 60 s window sees 5 kn.
  const a = new SpeedAverager();
  feed(a, 60, (i) => (i <= 30 ? 2 : 8));

  it("short trip (< 1 h) uses the 10 s window", () => {
    expect(etaMinutes(a, minutesFor(4), 0.1)).toBeCloseTo(30); // 4 nm @ 8 kn
  });

  it("medium trip (< 12 h) uses the 30 s window", () => {
    expect(etaMinutes(a, minutesFor(40), 0.1)).toBeCloseTo(300); // 40 nm @ 8 kn
  });

  it("long trip (12 h+) uses the 60 s window", () => {
    // Rough ETA 120 nm @ 8 kn = 15 h → 60 s window → 5 kn → 24 h.
    expect(etaMinutes(a, minutesFor(120), 0.1)).toBeCloseTo(24 * 60);
  });
});

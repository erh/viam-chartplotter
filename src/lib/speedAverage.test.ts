import { describe, it, expect } from "vitest";
import { SpeedAverager, ETA_SPEED_WINDOW_MS } from "./speedAverage";

// Ported to mobile/test/speed_average_test.dart — keep the cases in sync.

describe("SpeedAverager", () => {
  it("window is 10 seconds", () => {
    expect(ETA_SPEED_WINDOW_MS).toBe(10_000);
  });

  it("is null before any sample", () => {
    expect(new SpeedAverager().average()).toBeNull();
  });

  it("averages every sample inside the window", () => {
    const a = new SpeedAverager();
    a.add(0, 4);
    a.add(1000, 6);
    a.add(2000, 8);
    expect(a.average()).toBeCloseTo(6);
  });

  it("drops samples 10 s or more older than the newest", () => {
    const a = new SpeedAverager();
    a.add(0, 100); // falls out exactly at t = 10 s
    a.add(5000, 4);
    a.add(10_000, 6);
    expect(a.average()).toBeCloseTo(5);
  });

  it("keeps the last average when the feed pauses", () => {
    const a = new SpeedAverager();
    a.add(0, 5);
    a.add(1000, 7);
    expect(a.average()).toBeCloseTo(6);
  });

  it("ignores non-finite readings", () => {
    const a = new SpeedAverager();
    a.add(0, 5);
    a.add(1000, NaN);
    a.add(2000, Infinity);
    expect(a.average()).toBeCloseTo(5);
  });

  it("starts over when time steps backwards", () => {
    const a = new SpeedAverager();
    a.add(10_000, 100);
    a.add(5000, 4);
    expect(a.average()).toBeCloseTo(4);
  });

  it("smooths jitter: 1 Hz readings alternating 5/7 kn average 6", () => {
    const a = new SpeedAverager();
    for (let i = 0; i < 30; i++) a.add(i * 1000, i % 2 === 0 ? 5 : 7);
    expect(a.average()).toBeCloseTo(6);
  });
});

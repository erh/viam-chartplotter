import { describe, it, expect } from "vitest";
import {
  BUCKET_MINUTES,
  bucketMinutesFor,
  bucketExprs,
  validateRange,
  toLocalInput,
  fromLocalInput,
  rangeFromParams,
  writeRangeParams,
  timeChunks,
  mergeGaugeRows,
  loadTuningFromParams,
  runPool,
} from "./historyRange";

const H = 3600 * 1000;
const D = 24 * H;

describe("bucketMinutesFor", () => {
  it("keeps 1-minute buckets when they fit", () => {
    expect(bucketMinutesFor(2 * H, 10000)).toBe(1);
    expect(bucketMinutesFor(6 * D, 10000)).toBe(1);
  });

  it("picks the smallest size that fits the cap", () => {
    // 24h at 96 buckets → exactly 15 min, matching the live gauge graphs.
    expect(bucketMinutesFor(D, 96)).toBe(15);
    // 30 days of track at 10k points → 4.32 min → 5.
    expect(bucketMinutesFor(30 * D, 10000)).toBe(5);
    // A week of gauges at 200 buckets → 50.4 min → 60.
    expect(bucketMinutesFor(7 * D, 200)).toBe(60);
    // A month of gauges at 200 buckets → 216 min → 240 (4 h).
    expect(bucketMinutesFor(30 * D, 200)).toBe(240);
  });

  it("honours a minimum bucket", () => {
    expect(bucketMinutesFor(2 * H, 10000, 5)).toBe(5);
    expect(bucketMinutesFor(30 * D, 200, 5)).toBe(240);
    expect(bucketMinutesFor(D, 10000, 4.5)).toBe(5);
  });

  it("clamps to a day", () => {
    expect(bucketMinutesFor(5 * 365 * D, 200)).toBe(1440);
  });

  it("handles zero and negative ranges", () => {
    expect(bucketMinutesFor(0, 100)).toBe(1);
    expect(bucketMinutesFor(-5, 100)).toBe(1);
  });

  it("only returns sizes that tile an hour or a day", () => {
    for (const m of BUCKET_MINUTES) {
      if (m <= 60) expect(60 % m).toBe(0);
      else expect(1440 % m).toBe(0);
    }
  });
});

describe("bucketExprs", () => {
  it("1 min: plain minute, plain hour", () => {
    const e = bucketExprs(1);
    expect(e.hourExpr).toBeNull();
    expect(e.minuteExpr).toEqual({ $toString: { $minute: "$time_received" } });
  });

  it("sub-hour: floors the minute", () => {
    const e = bucketExprs(15);
    expect(e.hourExpr).toBeNull();
    expect(JSON.stringify(e.minuteExpr)).toContain('"$multiply":[15');
  });

  it("hourly: minute pinned to 0, plain hour", () => {
    const e = bucketExprs(60);
    expect(e.hourExpr).toBeNull();
    expect(e.minuteExpr).toBe("0");
  });

  it("multi-hour: floors the hour", () => {
    const e = bucketExprs(240);
    expect(JSON.stringify(e.hourExpr)).toContain('"$multiply":[4');
    expect(e.minuteExpr).toBe("0");
  });
});

describe("validateRange", () => {
  const now = new Date("2026-12-17T12:00:00Z");
  it("accepts a past window", () => {
    expect(
      validateRange(new Date("2026-12-01T00:00:00Z"), new Date("2026-12-02T00:00:00Z"), now)
    ).toBeNull();
  });
  it("accepts a window ending in the future", () => {
    expect(
      validateRange(new Date("2026-12-17T00:00:00Z"), new Date("2026-12-18T00:00:00Z"), now)
    ).toBeNull();
  });
  it("rejects missing, reversed and future windows", () => {
    expect(validateRange(null, new Date(), now)).toMatch(/start/);
    expect(validateRange(new Date(), null, now)).toMatch(/end/);
    const t = new Date("2026-12-01T00:00:00Z");
    expect(validateRange(t, t, now)).toMatch(/after/);
    expect(
      validateRange(new Date("2026-12-20T00:00:00Z"), new Date("2026-12-21T00:00:00Z"), now)
    ).toMatch(/future/);
  });
});

describe("local input round trip", () => {
  it("formats and parses local time", () => {
    const d = new Date(2026, 11, 3, 9, 5);
    expect(toLocalInput(d)).toBe("2026-12-03T09:05");
    expect(fromLocalInput("2026-12-03T09:05")?.getTime()).toBe(d.getTime());
    expect(fromLocalInput("")).toBeNull();
    expect(fromLocalInput("nope")).toBeNull();
  });
});

describe("URL params", () => {
  it("round-trips a range", () => {
    const p = new URLSearchParams("shortGraph=1");
    const r = { start: new Date("2026-12-01T00:00:00Z"), end: new Date("2026-12-02T06:30:00Z") };
    writeRangeParams(p, r);
    expect(rangeFromParams(p)).toEqual(r);
    expect(p.get("shortGraph")).toBe("1");
    writeRangeParams(p, null);
    expect(p.has("histStart")).toBe(false);
    expect(rangeFromParams(p)).toBeNull();
  });
  it("ignores bad params", () => {
    expect(rangeFromParams(new URLSearchParams("histStart=x&histEnd=y"))).toBeNull();
    expect(
      rangeFromParams(
        new URLSearchParams("histStart=2026-12-02T00:00:00Z&histEnd=2026-12-01T00:00:00Z")
      )
    ).toBeNull();
  });
});

describe("timeChunks", () => {
  const S = new Date("2026-12-01T15:45:00Z");
  const E = new Date("2026-12-03T06:00:00Z");
  const iso = (c: { start: Date; end: Date }[]) =>
    c.map((r) => [r.start.toISOString(), r.end.toISOString()]);
  it("whole window when hours <= 0", () => {
    expect(timeChunks(S, E, 0)).toHaveLength(1);
  });
  it("splits at UTC midnight for 24", () => {
    expect(iso(timeChunks(S, E, 24))).toEqual([
      ["2026-12-01T15:45:00.000Z", "2026-12-02T00:00:00.000Z"],
      ["2026-12-02T00:00:00.000Z", "2026-12-03T00:00:00.000Z"],
      ["2026-12-03T00:00:00.000Z", "2026-12-03T06:00:00.000Z"],
    ]);
  });
  it("splits at UTC multiples of 6h", () => {
    const c = timeChunks(S, new Date("2026-12-02T01:00:00Z"), 6);
    expect(iso(c)).toEqual([
      ["2026-12-01T15:45:00.000Z", "2026-12-01T18:00:00.000Z"],
      ["2026-12-01T18:00:00.000Z", "2026-12-02T00:00:00.000Z"],
      ["2026-12-02T00:00:00.000Z", "2026-12-02T01:00:00.000Z"],
    ]);
  });
  it("empty range", () => {
    expect(timeChunks(S, S, 24)).toHaveLength(0);
  });
});

describe("mergeGaugeRows", () => {
  it("combines rows sharing a bucket", () => {
    const m = mergeGaugeRows([
      { _id: "b", ts: "2026-12-01T01:00:00Z", min: 5, max: 9 },
      { _id: "a", ts: "2026-12-01T00:30:00Z", min: 3, max: 4 },
      { _id: "a", ts: "2026-12-01T00:00:00Z", min: 4, max: 6 },
    ]);
    expect(m.map((r) => [r._id, r.ts.toISOString(), r.min, r.max])).toEqual([
      ["a", "2026-12-01T00:00:00.000Z", 3, 6],
      ["b", "2026-12-01T01:00:00.000Z", 5, 9],
    ]);
  });
});

describe("loadTuningFromParams", () => {
  it("defaults and clamps", () => {
    expect(loadTuningFromParams(new URLSearchParams(""))).toEqual({
      chunkHours: 0,
      concurrency: 3,
    });
    expect(loadTuningFromParams(new URLSearchParams("histChunkHours=6&histConcurrency=1"))).toEqual(
      {
        chunkHours: 6,
        concurrency: 1,
      }
    );
    expect(
      loadTuningFromParams(new URLSearchParams("histChunkHours=x&histConcurrency=99"))
    ).toEqual({
      chunkHours: 0,
      concurrency: 10,
    });
  });
});

describe("runPool", () => {
  it("caps concurrency, keeps order, reports each result", async () => {
    let inFlight = 0;
    let peak = 0;
    const seen: number[] = [];
    const tasks = [30, 10, 20, 5, 15].map((ms, i) => async () => {
      inFlight++;
      peak = Math.max(peak, inFlight);
      await new Promise((r) => setTimeout(r, ms));
      inFlight--;
      if (i === 3) throw new Error("boom");
      return i;
    });
    const res = await runPool(tasks, 3, (i) => seen.push(i));
    expect(peak).toBe(3);
    expect(res.slice(0, 3)).toEqual([0, 1, 2]);
    expect(res[3]).toBeInstanceOf(Error);
    expect(res[4]).toBe(4);
    expect(seen.sort()).toEqual([0, 1, 2, 3, 4]);
  });
});

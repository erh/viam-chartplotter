import { describe, expect, it } from "vitest";
import { buildTrackRuns, depthBucket, MAX_RUN_SEGMENTS, nearestSegmentIndex } from "./trackRuns";
import type { PositionPoint } from "./BoatInfo";

const T0 = Date.UTC(2026, 0, 1);
// Points a minute apart heading north, ~0.06 nm between them.
function line(n: number, depth?: (i: number) => number | undefined): PositionPoint[] {
  return Array.from({ length: n }, (_, i) => ({
    lat: 25 + i * 0.001,
    lng: -77,
    ts: new Date(T0 + i * 60000),
    depth: depth?.(i),
  }));
}

describe("depthBucket", () => {
  it("rounds to half a foot inside the colour scale", () => {
    expect(depthBucket(3.2)).toBe(3);
    expect(depthBucket(3.3)).toBe(3.5);
  });
  it("clamps to the 0..10 ft colour scale", () => {
    expect(depthBucket(-2)).toBe(0);
    expect(depthBucket(10)).toBe(10);
    expect(depthBucket(480)).toBe(10);
  });
  it("has no bucket for a missing reading", () => {
    expect(depthBucket(undefined)).toBeUndefined();
    expect(depthBucket(null)).toBeUndefined();
    expect(depthBucket(NaN)).toBeUndefined();
  });
});

describe("buildTrackRuns", () => {
  it("returns nothing for fewer than two points", () => {
    expect(buildTrackRuns([])).toEqual([]);
    expect(buildTrackRuns(line(1))).toEqual([]);
  });

  it("joins a steady track into one run with a sample per segment", () => {
    const runs = buildTrackRuns(line(5));
    expect(runs).toHaveLength(1);
    expect(runs[0].coords).toHaveLength(5);
    expect(runs[0].isGap).toBe(false);
    expect(runs[0].samples.ts).toEqual([1, 2, 3, 4].map((i) => T0 + i * 60000));
    // 0.001 deg of latitude a minute is ~3.6 kn.
    expect(runs[0].samples.speedKn[0]).toBeCloseTo(3.6, 1);
  });

  it("keeps the exact depth per segment and colours the run by its bucket", () => {
    const runs = buildTrackRuns(line(4, () => 30.2));
    expect(runs).toHaveLength(1);
    expect(runs[0].depth).toBe(10);
    expect(runs[0].samples.depth).toEqual([30.2, 30.2, 30.2]);
  });

  it("starts a new run where the depth colour changes, sharing the vertex", () => {
    // Segments end at points 1..4, with depths 2, 2, 6, 6.
    const runs = buildTrackRuns(line(5, (i) => (i < 3 ? 2 : 6)));
    expect(runs.map((r) => r.depth)).toEqual([2, 6]);
    expect(runs[0].coords).toHaveLength(3);
    expect(runs[1].coords).toHaveLength(3);
    expect(runs[1].coords[0]).toEqual(runs[0].coords[2]);
  });

  it("draws a 10 nm jump as its own gap run with no speed", () => {
    const pts = line(3);
    const far = line(3).map((p) => ({
      ...p,
      lat: p.lat + 1,
      ts: new Date(p.ts.getTime() + 3600000),
    }));
    const runs = buildTrackRuns([...pts, ...far]);
    expect(runs.map((r) => r.isGap)).toEqual([false, true, false]);
    expect(runs[1].coords).toHaveLength(2);
    expect(runs[1].samples.speedKn).toEqual([undefined]);
    // The track carries on from the far side of the gap.
    expect(runs[2].coords[0]).toEqual(runs[1].coords[1]);
  });

  it("leaves out skipped segments and breaks the run there", () => {
    const pts = line(6);
    const skipTs = pts[3].ts.getTime();
    const runs = buildTrackRuns(pts, (ts) => ts === skipTs);
    expect(runs).toHaveLength(2);
    // 0-1-2, then (2-3 skipped) 3-4-5.
    expect(runs[0].coords).toHaveLength(3);
    expect(runs[1].coords).toHaveLength(3);
    expect(runs[1].coords[0]).toEqual([pts[3].lng, pts[3].lat]);
  });

  it("never skips a point that has no timestamp", () => {
    const pts = line(3).map((p) => ({ ...p, ts: undefined as unknown as Date }));
    const runs = buildTrackRuns(pts, () => true);
    expect(runs).toHaveLength(1);
    expect(runs[0].samples.ts).toEqual([undefined, undefined]);
    expect(runs[0].samples.speedKn).toEqual([undefined, undefined]);
  });

  it("caps the length of a run", () => {
    const runs = buildTrackRuns(line(MAX_RUN_SEGMENTS * 2 + 2));
    expect(runs.map((r) => r.samples.ts.length)).toEqual([MAX_RUN_SEGMENTS, MAX_RUN_SEGMENTS, 1]);
  });

  it("works on newest-first history", () => {
    const runs = buildTrackRuns(line(4).reverse());
    expect(runs).toHaveLength(1);
    expect(runs[0].samples.speedKn[0]).toBeCloseTo(3.6, 1);
  });
});

describe("nearestSegmentIndex", () => {
  const coords = [
    [0, 0],
    [1, 0],
    [1, 1],
  ];
  it("finds the segment under the point", () => {
    expect(nearestSegmentIndex(coords, [0.4, 0.05])).toBe(0);
    expect(nearestSegmentIndex(coords, [1.05, 0.6])).toBe(1);
  });
  it("returns -1 when there is no segment", () => {
    expect(nearestSegmentIndex([[0, 0]], [0, 0])).toBe(-1);
  });
});

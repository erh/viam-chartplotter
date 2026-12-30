// Track lines are drawn as "runs": one map feature holding many consecutive
// track segments, with the per-segment values (time, depth, speed) kept in
// plain arrays beside it. One feature per segment — the earlier shape — cost
// several kB each, which at a segment a second is ~12 MB an hour.
//
// A run ends where the drawing has to change: at a gap (drawn dashed), where
// the depth colour changes, or where a segment is left out.

import type { PositionPoint } from "./BoatInfo";

/** Per-segment values of a run. Entry i describes coords[i] -> coords[i+1]. */
export interface TrackSamples {
  /** Millis the boat arrived at the end of the segment. */
  ts: (number | undefined)[];
  /** Depth in feet at the end of the segment. */
  depth: (number | undefined)[];
  /** Speed over the segment, knots. */
  speedKn: (number | undefined)[];
}

export interface TrackRun {
  /** [lng, lat] vertices; always one more than the number of segments. */
  coords: number[][];
  /** A single segment across an offline stretch, drawn dashed. */
  isGap: boolean;
  /** Depth every segment of the run is coloured by (see depthBucket). */
  depth: number | undefined;
  samples: TrackSamples;
}

/** Points further apart than this are joined by a gap segment. */
export const TRACK_GAP_NM = 10;

/** Longest run, in segments. Bounds the work of a redraw or a hover lookup. */
export const MAX_RUN_SEGMENTS = 500;

/**
 * The depth a segment is coloured by. The colour scale runs from 0 ft (red) to
 * 10 ft (green) and is flat beyond, so depths are clamped to that range and
 * rounded to half a foot: 21 colours instead of one per reading, which is what
 * lets neighbouring segments share a run.
 */
export function depthBucket(depth: number | null | undefined): number | undefined {
  if (depth === null || depth === undefined || !Number.isFinite(depth)) return undefined;
  return Math.round(Math.min(Math.max(depth, 0), 10) * 2) / 2;
}

// Great-circle distance in nautical miles (haversine).
export function distanceNM(lat1: number, lng1: number, lat2: number, lng2: number): number {
  const R = 3440.065;
  const dLat = ((lat2 - lat1) * Math.PI) / 180;
  const dLng = ((lng2 - lng1) * Math.PI) / 180;
  const a =
    Math.sin(dLat / 2) * Math.sin(dLat / 2) +
    Math.cos((lat1 * Math.PI) / 180) *
      Math.cos((lat2 * Math.PI) / 180) *
      Math.sin(dLng / 2) *
      Math.sin(dLng / 2);
  return R * 2 * Math.atan2(Math.sqrt(a), Math.sqrt(1 - a));
}

function pointTs(p: PositionPoint): number | null {
  if (!(p.ts instanceof Date)) return null;
  const t = p.ts.getTime();
  return Number.isNaN(t) ? null : t;
}

/**
 * Turn a position history into runs.
 *
 * `skip(ts)` leaves out the segment ending at a point with that timestamp (the
 * map uses it where the live track already covers the moment). Points without
 * a usable timestamp are never skipped.
 */
export function buildTrackRuns(
  history: PositionPoint[],
  skip: (ts: number) => boolean = () => false
): TrackRun[] {
  const runs: TrackRun[] = [];
  let open: TrackRun | null = null;
  let prev: PositionPoint | null = null;
  let prevTs: number | null = null;

  for (const p of history) {
    const ts = pointTs(p);
    if (prev) {
      if (ts !== null && skip(ts)) {
        open = null;
      } else {
        const nm = distanceNM(prev.lat, prev.lng, p.lat, p.lng);
        const isGap = nm >= TRACK_GAP_NM;
        // A gap's "speed" would be a meaningless crawl across the offline
        // stretch. History can arrive newest-first, hence the magnitude.
        let speedKn: number | undefined;
        if (!isGap && ts !== null && prevTs !== null && ts !== prevTs) {
          speedKn = nm / (Math.abs(ts - prevTs) / 3600000);
        }
        const bucket = depthBucket(p.depth);
        const joins: boolean =
          open !== null &&
          !isGap &&
          !open.isGap &&
          open.depth === bucket &&
          open.samples.ts.length < MAX_RUN_SEGMENTS;
        if (!joins) {
          open = {
            coords: [[prev.lng, prev.lat]],
            isGap,
            depth: bucket,
            samples: { ts: [], depth: [], speedKn: [] },
          };
          runs.push(open);
        }
        const run = open as TrackRun;
        run.coords.push([p.lng, p.lat]);
        run.samples.ts.push(ts ?? undefined);
        run.samples.depth.push(p.depth);
        run.samples.speedKn.push(speedKn);
      }
    }
    prev = p;
    prevTs = ts;
  }
  return runs;
}

/**
 * Index of the segment of `coords` nearest `pt`, or -1 if there is none.
 * Plain planar distance: only the ordering matters.
 */
export function nearestSegmentIndex(coords: number[][], pt: number[]): number {
  let best = -1;
  let bestDist = Infinity;
  for (let i = 0; i < coords.length - 1; i++) {
    const a = coords[i];
    const b = coords[i + 1];
    const dx = b[0] - a[0];
    const dy = b[1] - a[1];
    const lenSq = dx * dx + dy * dy;
    let t = lenSq === 0 ? 0 : ((pt[0] - a[0]) * dx + (pt[1] - a[1]) * dy) / lenSq;
    t = Math.max(0, Math.min(1, t));
    const ex = pt[0] - (a[0] + t * dx);
    const ey = pt[1] - (a[1] + t * dy);
    const d = ex * ex + ey * ey;
    if (d < bestDist) {
      bestDist = d;
      best = i;
    }
  }
  return best;
}

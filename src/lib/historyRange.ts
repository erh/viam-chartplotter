// Pure helpers for the "historical date range" view: the user picks a past
// [start, end] window and the app loads the boat's track, depth and gauge
// history for it from Viam's cold store instead of the live, rolling window.
//
// The MQL queries bucket readings by a "yy-m-d h:mm" string (see
// bucketIdConcat in App.svelte), so a bucket size is expressed as whole
// minutes that tile an hour (1..60) or whole hours that tile a day (2..24 h).
// Anything coarser than a day is clamped to a day.

// Bucket sizes, in minutes, that line up with the hour/day boundaries the
// string bucket id is built from.
export const BUCKET_MINUTES = [
  1, 2, 3, 4, 5, 6, 10, 12, 15, 20, 30, 60, 120, 180, 240, 360, 480, 720, 1440,
] as const;

// Smallest bucket (in minutes) that keeps a [start, end] window at or under
// `maxBuckets` buckets. Windows that would need more than a day per bucket
// get a day (the largest supported size).
// `minMinutes` sets a floor (the history view rolls up to at least 5 min).
export function bucketMinutesFor(rangeMs: number, maxBuckets: number, minMinutes = 1): number {
  const rangeMin = Math.max(0, rangeMs) / 60000;
  const need = Math.max(minMinutes, rangeMin / Math.max(1, maxBuckets));
  for (const m of BUCKET_MINUTES) {
    if (m >= need) return m;
  }
  return BUCKET_MINUTES[BUCKET_MINUTES.length - 1];
}

// MQL expressions for the hour and minute parts of the bucket id, for a
// bucket size from BUCKET_MINUTES. A null hour expression means "use the
// plain $hour" (sub-hour buckets).
export function bucketExprs(bucketMinutes: number): { hourExpr: any | null; minuteExpr: any } {
  if (bucketMinutes <= 1) {
    return { hourExpr: null, minuteExpr: { $toString: { $minute: "$time_received" } } };
  }
  if (bucketMinutes < 60) {
    return {
      hourExpr: null,
      minuteExpr: {
        $toString: {
          $multiply: [
            bucketMinutes,
            { $floor: { $divide: [{ $minute: "$time_received" }, bucketMinutes] } },
          ],
        },
      },
    };
  }
  const hours = Math.round(bucketMinutes / 60);
  return {
    hourExpr:
      hours <= 1
        ? null
        : {
            $toString: {
              $multiply: [hours, { $floor: { $divide: [{ $hour: "$time_received" }, hours] } }],
            },
          },
    minuteExpr: "0",
  };
}

export interface HistoryRange {
  start: Date;
  end: Date;
}

// Validate a user-entered window. Returns an error string for the UI, or null
// if the window is usable. `now` is injectable for tests.
export function validateRange(
  start: Date | null,
  end: Date | null,
  now: Date = new Date()
): string | null {
  if (!start || Number.isNaN(start.getTime())) return "Pick a start time.";
  if (!end || Number.isNaN(end.getTime())) return "Pick an end time.";
  if (end.getTime() <= start.getTime()) return "The end has to be after the start.";
  if (start.getTime() > now.getTime()) return "The start is in the future.";
  return null;
}

// datetime-local <-> Date (local time, no timezone suffix).
export function toLocalInput(d: Date): string {
  const pad = (n: number) => String(n).padStart(2, "0");
  return `${d.getFullYear()}-${pad(d.getMonth() + 1)}-${pad(d.getDate())}T${pad(d.getHours())}:${pad(d.getMinutes())}`;
}

export function fromLocalInput(s: string): Date | null {
  if (!s) return null;
  const d = new Date(s);
  return Number.isNaN(d.getTime()) ? null : d;
}

// URL round-trip so a history view can be bookmarked or shared:
// ?histStart=<ISO>&histEnd=<ISO>. Returns null unless both parse and form a
// valid window.
export function rangeFromParams(params: URLSearchParams): HistoryRange | null {
  const s = params.get("histStart");
  const e = params.get("histEnd");
  if (!s || !e) return null;
  const start = new Date(s);
  const end = new Date(e);
  if (Number.isNaN(start.getTime()) || Number.isNaN(end.getTime())) return null;
  if (end.getTime() <= start.getTime()) return null;
  return { start, end };
}

export function writeRangeParams(params: URLSearchParams, range: HistoryRange | null): void {
  if (range) {
    params.set("histStart", range.start.toISOString());
    params.set("histEnd", range.end.toISOString());
  } else {
    params.delete("histStart");
    params.delete("histEnd");
  }
}

// Short human label for the active window, e.g. "Dec 3 09:00 – Dec 5 18:30".
export function formatRange(r: HistoryRange, locale?: string): string {
  const fmt = (d: Date) =>
    d.toLocaleString(locale, {
      month: "short",
      day: "numeric",
      hour: "2-digit",
      minute: "2-digit",
      hour12: false,
    });
  return `${fmt(r.start)} – ${fmt(r.end)}`;
}

// Split [start, end] into chunks of `hours`, cut at UTC multiples of that
// size (so 24 → UTC midnights, 6 → 00/06/12/18Z). hours <= 0 → one chunk.
// Chunks that tile a day keep the sub-day bucket sizes in BUCKET_MINUTES from
// straddling two chunks; anything else may split a bucket, which
// mergeGaugeRows / the track's _id map absorb.
export function timeChunks(start: Date, end: Date, hours: number): HistoryRange[] {
  const s = start.getTime();
  const e = end.getTime();
  if (e <= s) return [];
  if (!(hours > 0)) return [{ start: new Date(s), end: new Date(e) }];
  const step = hours * 3600 * 1000;
  const out: HistoryRange[] = [];
  let t = s;
  while (t < e) {
    const stop = Math.min((Math.floor(t / step) + 1) * step, e);
    out.push({ start: new Date(t), end: new Date(stop) });
    t = stop;
  }
  return out;
}

// Merge gauge rows ({_id, ts, min, max}) from chunks that may share a bucket
// _id: min of mins, max of maxes, earliest ts. Returned sorted by ts.
export function mergeGaugeRows(rows: { _id: string; ts: any; min: number; max: number }[]) {
  const by = new Map<string, { _id: string; ts: Date; min: number; max: number }>();
  for (const r of rows) {
    const ts = r.ts instanceof Date ? r.ts : new Date(r.ts);
    const cur = by.get(r._id);
    if (!cur) {
      by.set(r._id, { _id: r._id, ts, min: r.min, max: r.max });
    } else {
      if (ts < cur.ts) cur.ts = ts;
      if (r.min < cur.min) cur.min = r.min;
      if (r.max > cur.max) cur.max = r.max;
    }
  }
  return [...by.values()].sort((a, b) => a.ts.getTime() - b.ts.getTime());
}

// Tuning knobs for the load, from the URL so they can be tried without a
// rebuild: ?histChunkHours=N (0 = whole window in one query; default) and
// ?histConcurrency=N (default 3).
export function loadTuningFromParams(params: URLSearchParams): {
  chunkHours: number;
  concurrency: number;
} {
  const ch = Number(params.get("histChunkHours"));
  const cc = Number(params.get("histConcurrency"));
  return {
    chunkHours: Number.isFinite(ch) && ch > 0 ? ch : 0,
    concurrency: Number.isFinite(cc) && cc >= 1 ? Math.min(10, Math.floor(cc)) : 3,
  };
}

// Run async tasks with at most `limit` in flight, calling onResult as each
// finishes (in completion order). Resolves with results in task order. A task
// that throws yields its error in that slot instead of rejecting the pool.
export async function runPool<T>(
  tasks: (() => Promise<T>)[],
  limit: number,
  onResult?: (index: number, result: T | Error) => void
): Promise<(T | Error)[]> {
  const results: (T | Error)[] = new Array(tasks.length);
  let next = 0;
  async function worker() {
    while (next < tasks.length) {
      const i = next++;
      let r: T | Error;
      try {
        r = await tasks[i]();
      } catch (e) {
        r = e instanceof Error ? e : new Error(String(e));
      }
      results[i] = r;
      onResult?.(i, r);
    }
  }
  const n = Math.max(1, Math.min(limit, tasks.length));
  await Promise.all(Array.from({ length: n }, worker));
  return results;
}

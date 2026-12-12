// Rolling average of speed for ETA math.
//
// Raw SOG jitters a knot or two from one reading to the next, which makes a
// time-to-go / clock ETA jump around every second. ETAs instead use the mean
// of recent samples, over a window that grows with the trip:
//
//   rough ETA < 1 h   → 10 s window
//   rough ETA < 12 h  → 30 s window
//   otherwise         → 60 s window
//
// "Rough ETA" is the ETA at the 10 s average. Until 10 s of readings have
// arrived there is no ETA at all (null, shown as "—"): one or two readings
// are exactly the jitter we're trying to hide. Past that warm-up, a longer
// window uses whatever history it has, up to its full length.
//
// Windows are anchored on the newest sample, not the wall clock, so a feed
// that pauses keeps its last average instead of going blank.
//
// Ported to mobile (mobile/lib/routes/speed_average.dart) and tvOS
// (tvos/ChartplotterTV/Models.swift, SpeedAverager) — keep the three in sync.

export const ETA_WARMUP_MS = 10_000;
export const ETA_MAX_WINDOW_MS = 60_000;

/** Averaging window for an ETA of roughly `roughMinutes`. */
export function etaWindowMs(roughMinutes: number): number {
  if (roughMinutes < 60) return 10_000;
  if (roughMinutes < 12 * 60) return 30_000;
  return 60_000;
}

export class SpeedAverager {
  private samples: { t: number; v: number }[] = [];
  private firstT: number | null = null;

  /** Record a speed reading taken at time `t` (ms). Non-finite values are ignored. */
  add(t: number, speed: number): void {
    if (!Number.isFinite(speed) || !Number.isFinite(t)) return;
    // A clock that steps backwards would leave the window anchored in the
    // future; start over rather than average across the jump.
    const last = this.samples[this.samples.length - 1];
    if (last && t < last.t) this.clear();
    if (this.firstT === null) this.firstT = t;
    this.samples.push({ t, v: speed });
    const cutoff = t - ETA_MAX_WINDOW_MS;
    while (this.samples.length > 0 && this.samples[0].t <= cutoff) this.samples.shift();
  }

  /** True once readings span the warm-up period. */
  get warm(): boolean {
    const last = this.samples[this.samples.length - 1];
    return !!last && this.firstT !== null && last.t - this.firstT >= ETA_WARMUP_MS;
  }

  /**
   * Mean of the samples within `windowMs` of the newest, or null while still
   * warming up.
   */
  average(windowMs: number = ETA_WARMUP_MS): number | null {
    if (!this.warm) return null;
    const cutoff = this.samples[this.samples.length - 1].t - windowMs;
    let sum = 0;
    let n = 0;
    for (const s of this.samples) {
      if (s.t <= cutoff) continue;
      sum += s.v;
      n++;
    }
    return n > 0 ? sum / n : null;
  }

  clear(): void {
    this.samples = [];
    this.firstT = null;
  }
}

/**
 * ETA in minutes using the scaled window. `minutesAt(speed)` turns a speed
 * into minutes to go (e.g. `v => nm / v * 60`); speeds at or below `minSpeed`
 * mean "not really moving" and give null.
 */
export function etaMinutes(
  avg: SpeedAverager,
  minutesAt: (speed: number) => number,
  minSpeed: number
): number | null {
  const base = avg.average(ETA_WARMUP_MS);
  if (base === null || base <= minSpeed) return null;
  const v = avg.average(etaWindowMs(minutesAt(base))) ?? base;
  return v > minSpeed ? minutesAt(v) : null;
}

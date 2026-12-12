// Rolling average of speed over ground for ETA math.
//
// Raw SOG jitters a knot or two from one reading to the next, which makes a
// time-to-go / clock ETA jump around every second. ETAs instead use the mean
// of every sample from the last ETA_SPEED_WINDOW_MS. The window is anchored on
// the newest sample, not the wall clock, so a feed that pauses keeps its last
// average instead of going blank.
//
// Ported to mobile (mobile/lib/routes/speed_average.dart) and tvOS
// (tvos/ChartplotterTV/Models.swift, SpeedAverager) — keep the three in sync.

export const ETA_SPEED_WINDOW_MS = 10_000;

export class SpeedAverager {
  private samples: { t: number; v: number }[] = [];

  constructor(private readonly windowMs: number = ETA_SPEED_WINDOW_MS) {}

  /** Record a speed reading taken at time `t` (ms). Non-finite values are ignored. */
  add(t: number, speed: number): void {
    if (!Number.isFinite(speed) || !Number.isFinite(t)) return;
    // A clock that steps backwards would leave the window anchored in the
    // future; start over rather than average across the jump.
    const last = this.samples[this.samples.length - 1];
    if (last && t < last.t) this.samples = [];
    this.samples.push({ t, v: speed });
    const cutoff = t - this.windowMs;
    while (this.samples.length > 0 && this.samples[0].t <= cutoff) this.samples.shift();
  }

  /** Mean of the samples in the window, or null before the first sample. */
  average(): number | null {
    if (this.samples.length === 0) return null;
    let sum = 0;
    for (const s of this.samples) sum += s.v;
    return sum / this.samples.length;
  }

  clear(): void {
    this.samples = [];
  }
}

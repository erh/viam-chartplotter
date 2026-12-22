// Pure logic for the anchor alarm (AnchorPanel.svelte and the map overlay):
// the erh:viam-chartplotter:anchor-alarm sensor's readings, in metres on the
// wire and feet on screen.

const FEET_PER_METRE = 3.28084;

export interface AnchorStatus {
  alarm: boolean;
  reason: string;
  gpsOk: boolean;
  /** The dropped anchor; null when the alarm isn't set. */
  anchor: { lat: number; lng: number; radiusM: number } | null;
  /** Null until the sensor has had a GPS fix. */
  distanceM: number | null;
  maxDistanceM: number | null;
}

/** The status in a set of readings, or null if they aren't an anchor alarm's. */
export function parseAnchorReadings(r: any): AnchorStatus | null {
  if (typeof r?.armed !== "boolean") return null;
  const num = (v: unknown) => (typeof v === "number" ? v : null);
  return {
    alarm: r.alarm === true,
    reason: r.reason ?? "",
    gpsOk: r.gps_ok === true,
    anchor: r.armed
      ? { lat: r.anchor_latitude, lng: r.anchor_longitude, radiusM: r.radius_m }
      : null,
    distanceM: num(r.distance_m),
    maxDistanceM: num(r.max_distance_m),
  };
}

export function metresToFeet(m: number): number {
  return Math.round(m * FEET_PER_METRE);
}

export function feetToMetres(ft: number): number {
  return ft / FEET_PER_METRE;
}

export function anchorAlarmText(s: AnchorStatus): string {
  if (s.reason === "no_gps") return "ANCHOR ALARM: no GPS position";
  if (s.distanceM == null || !s.anchor) return "ANCHOR ALARM";
  return `ANCHOR ALARM: ${metresToFeet(s.distanceM)} ft from the anchor (limit ${metresToFeet(s.anchor.radiusM)} ft)`;
}

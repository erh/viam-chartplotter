import { getDistance } from "ol/sphere.js";
import type { BoatInfo } from "./BoatInfo";

/** Targets that will pass within this distance are a collision risk. */
export const COLLISION_RISK_NM = 1;

/** At or below this speed (knots) a vessel counts as stopped, because its
 *  course is GPS noise. Same cutoff as the AIS projection line. */
const MOVING_MIN_KN = 1;

// Closest Point of Approach. Flat-earth approx (good to ~1% within typical
// AIS range) — projects positions to local north/east meters around own
// boat, then solves for the time t that minimises |(P_tgt + V_tgt*t) -
// (P_own + V_own*t)|. Returns null if relative velocity is ~0 (parallel
// tracks, no closing) or if any input is missing/invalid. A negative tcpaMin
// means the closest point is already behind them.
export function computeCpa(
  ownLat: number,
  ownLng: number,
  ownCogDeg: number | null | undefined,
  ownSpdKn: number,
  tgtLat: number,
  tgtLng: number,
  tgtCogDeg: number | null | undefined,
  tgtSpdKn: number
): { cpaNm: number; tcpaMin: number } | null {
  if (ownCogDeg == null || tgtCogDeg == null) return null;
  if (!Number.isFinite(ownSpdKn) || !Number.isFinite(tgtSpdKn)) return null;
  const lat0 = (ownLat * Math.PI) / 180;
  const mPerDegLat = 111132.92 - 559.82 * Math.cos(2 * lat0);
  const mPerDegLng = 111412.84 * Math.cos(lat0);
  const dN = (tgtLat - ownLat) * mPerDegLat;
  const dE = (tgtLng - ownLng) * mPerDegLng;
  const knToMs = 0.514444;
  const ownVN = ownSpdKn * knToMs * Math.cos((ownCogDeg * Math.PI) / 180);
  const ownVE = ownSpdKn * knToMs * Math.sin((ownCogDeg * Math.PI) / 180);
  const tgtVN = tgtSpdKn * knToMs * Math.cos((tgtCogDeg * Math.PI) / 180);
  const tgtVE = tgtSpdKn * knToMs * Math.sin((tgtCogDeg * Math.PI) / 180);
  const dvN = tgtVN - ownVN;
  const dvE = tgtVE - ownVE;
  const dvSq = dvN * dvN + dvE * dvE;
  if (dvSq < 1e-6) return null; // no relative motion
  const tcpaSec = -(dN * dvN + dE * dvE) / dvSq;
  const futN = dN + dvN * tcpaSec;
  const futE = dE + dvE * tcpaSec;
  const cpaM = Math.sqrt(futN * futN + futE * futE);
  return { cpaNm: cpaM / 1852, tcpaMin: tcpaSec / 60 };
}

type Vessel = Pick<BoatInfo, "location" | "speed" | "heading" | "cog">;

/** True when both vessels are moving and, holding course and speed, they are
 *  within COLLISION_RISK_NM of each other now or at any later time. */
export function isCollisionRisk(own: Vessel, target: Vessel): boolean {
  if (!(own.speed > MOVING_MIN_KN) || !(target.speed > MOVING_MIN_KN)) return false;
  // AIS sends COG 360 and SOG 102.3 for "not available".
  if (target.cog == null || !(target.cog < 360) || target.speed >= 102.3) return false;

  const [ownLat, ownLng] = own.location;
  const [tgtLat, tgtLng] = target.location;
  if (getDistance([ownLng, ownLat], [tgtLng, tgtLat]) <= COLLISION_RISK_NM * 1852) return true;

  const r = computeCpa(
    ownLat,
    ownLng,
    own.cog ?? own.heading,
    own.speed,
    tgtLat,
    tgtLng,
    target.cog,
    target.speed
  );
  return r != null && r.tcpaMin >= 0 && r.cpaNm <= COLLISION_RISK_NM;
}

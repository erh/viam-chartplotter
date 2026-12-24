import { describe, expect, it } from "vitest";
import { computeCpa, isCollisionRisk } from "./cpa";

const NM = 1 / 60; // degrees of latitude
const NM_LNG = NM / Math.cos((41 * Math.PI) / 180); // degrees of longitude at 41°N

// The computeCpa cases mirror mobile/test/cpa_test.dart.
describe("computeCpa", () => {
  it("head-on closing: CPA ~0, TCPA = distance / closing speed", () => {
    const r = computeCpa(41, -72, 0, 10, 41 + 2 * NM, -72, 180, 10)!;
    expect(r.cpaNm).toBeCloseTo(0, 1);
    expect(r.tcpaMin).toBeCloseTo(6, 1);
  });

  it("same course and speed: no relative motion", () => {
    expect(computeCpa(41, -72, 90, 8, 41.01, -72, 90, 8)).toBeNull();
  });

  it("parallel target keeps its lateral distance as CPA", () => {
    const r = computeCpa(41, -72, 0, 5, 41, -72 + NM_LNG, 0, 10)!;
    expect(r.cpaNm).toBeCloseTo(1, 1);
  });

  it("diverging target reports a negative TCPA", () => {
    expect(computeCpa(41, -72, 0, 5, 41 + 2 * NM, -72, 0, 15)!.tcpaMin).toBeLessThan(0);
  });

  it("missing COG on either vessel", () => {
    expect(computeCpa(41, -72, null, 5, 41.1, -72, 90, 5)).toBeNull();
    expect(computeCpa(41, -72, 0, 5, 41.1, -72, null, 5)).toBeNull();
  });
});

describe("isCollisionRisk", () => {
  const vessel = (north: number, east: number, cog: number | undefined, speed: number) => ({
    location: [41 + north * NM, -72 + east * NM_LNG] as [number, number],
    speed,
    heading: cog ?? 0,
    cog,
  });
  const own = vessel(0, 0, 0, 10);

  it("flags a target that will pass within 1 nm", () => {
    expect(isCollisionRisk(own, vessel(6, 0, 180, 10))).toBe(true);
    expect(isCollisionRisk(own, vessel(6, 0.9, 180, 10))).toBe(true);
    expect(isCollisionRisk(own, vessel(5, 5, 270, 10))).toBe(true);
  });

  it("ignores a target that will pass farther off", () => {
    expect(isCollisionRisk(own, vessel(6, 1.1, 180, 10))).toBe(false);
  });

  it("ignores a target whose closest point is behind it", () => {
    expect(isCollisionRisk(own, vessel(-3, 0, 180, 10))).toBe(false);
  });

  it("needs both vessels moving", () => {
    expect(isCollisionRisk(vessel(0, 0, 0, 0.5), vessel(3, 0, 180, 10))).toBe(false);
    expect(isCollisionRisk(own, vessel(3, 0, 180, 0.5))).toBe(false);
  });

  it("within 1 nm, flags only targets that are still closing", () => {
    expect(isCollisionRisk(own, vessel(0.5, 0, 180, 10))).toBe(true);
    // Passed astern and opening.
    expect(isCollisionRisk(own, vessel(-0.5, 0, 180, 10))).toBe(false);
    // Own boat heading NE, target close astern heading NW.
    expect(isCollisionRisk(vessel(0, 0, 60, 10), vessel(-0.3, -0.2, 315, 8))).toBe(false);
    // Running in company, neither closing nor opening.
    expect(isCollisionRisk(own, vessel(0, 0.5, 0, 10))).toBe(false);
  });

  it("ignores targets with no usable course or speed", () => {
    expect(isCollisionRisk(own, vessel(3, 0, undefined, 10))).toBe(false);
    expect(isCollisionRisk(own, vessel(-3, 0, 360, 20))).toBe(false);
    expect(isCollisionRisk(own, vessel(3, 0, 180, 102.3))).toBe(false);
  });

  it("falls back to own heading when own COG is missing", () => {
    expect(isCollisionRisk({ ...own, cog: undefined }, vessel(6, 0, 180, 10))).toBe(true);
  });
});

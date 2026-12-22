import { describe, it, expect } from "vitest";
import { anchorAlarmText, feetToMetres, metresToFeet, parseAnchorReadings } from "./anchorAlarm";

const dragging = {
  armed: true,
  alarm: true,
  reason: "outside_radius",
  gps_ok: true,
  anchor_latitude: 41,
  anchor_longitude: -71,
  radius_m: 50,
  distance_m: 80,
  max_distance_m: 85,
};

describe("parseAnchorReadings", () => {
  it("reads a set alarm", () => {
    expect(parseAnchorReadings(dragging)).toEqual({
      alarm: true,
      reason: "outside_radius",
      gpsOk: true,
      anchor: { lat: 41, lng: -71, radiusM: 50 },
      distanceM: 80,
      maxDistanceM: 85,
    });
  });
  it("has no anchor when it isn't set", () => {
    const s = parseAnchorReadings({ armed: false, alarm: false, reason: "" });
    expect(s?.anchor).toBeNull();
    expect(s?.alarm).toBe(false);
  });
  it("rejects some other sensor's readings", () => {
    expect(parseAnchorReadings({ Depth: 3 })).toBeNull();
    expect(parseAnchorReadings(undefined)).toBeNull();
  });
});

describe("anchorAlarmText", () => {
  it("says how far the boat is", () => {
    expect(anchorAlarmText(parseAnchorReadings(dragging)!)).toBe(
      "ANCHOR ALARM: 262 ft from the anchor (limit 164 ft)"
    );
  });
  it("says when GPS is lost", () => {
    const s = parseAnchorReadings({ ...dragging, reason: "no_gps" })!;
    expect(anchorAlarmText(s)).toBe("ANCHOR ALARM: no GPS position");
  });
});

it("feet survive the round trip through metres", () => {
  for (const ft of [20, 150, 333]) expect(metresToFeet(feetToMetres(ft))).toBe(ft);
});

import { describe, expect, it } from "vitest";
import { tileAt, tileFullyInUSWaters } from "./encCoverage";

function inUS(lon: number, lat: number, z: number): boolean {
  const t = tileAt(lon, lat, z);
  return tileFullyInUSWaters(z, t.x, t.y);
}

describe("tileFullyInUSWaters", () => {
  it("skips OSM in plainly US waters", () => {
    expect(inUS(-72.6, 41.1, 9)).toBe(true); // Long Island Sound
    expect(inUS(-122.45, 37.8, 10)).toBe(true); // San Francisco Bay
    expect(inUS(-90.0, 29.5, 9)).toBe(true); // Louisiana coast
    expect(inUS(-81.8, 24.55, 10)).toBe(true); // Key West
    expect(inUS(-87.0, 43.0, 9)).toBe(true); // Lake Michigan
    expect(inUS(-157.9, 21.3, 9)).toBe(true); // Oahu
    expect(inUS(-66.1, 18.5, 10)).toBe(true); // San Juan
    expect(inUS(-64.93, 18.33, 13)).toBe(true); // Charlotte Amalie, St Thomas
    expect(inUS(-64.75, 17.75, 10)).toBe(true); // St Croix
    expect(inUS(-170.7, -14.3, 11)).toBe(true); // Pago Pago
  });

  it("loads OSM in the British Virgin Islands next to USVI", () => {
    expect(inUS(-64.62, 18.42, 12)).toBe(false); // Road Town, Tortola
    expect(inUS(-64.75, 18.45, 12)).toBe(false); // Jost Van Dyke
    expect(inUS(-64.4, 18.5, 12)).toBe(false); // Virgin Gorda
    expect(inUS(-64.33, 18.73, 11)).toBe(false); // Anegada
    expect(inUS(-64.6, 18.45, 9)).toBe(false); // the whole BVI at overview zoom
  });

  it("loads OSM in other neighbours the old rectangles swallowed", () => {
    expect(inUS(-79.25, 25.73, 11)).toBe(false); // Bimini, Bahamas
    expect(inUS(-78.7, 26.6, 10)).toBe(false); // Grand Bahama
    expect(inUS(-82.35, 23.15, 10)).toBe(false); // Havana
    expect(inUS(-64.78, 32.3, 10)).toBe(false); // Bermuda
    expect(inUS(-97.3, 23.0, 9)).toBe(false); // Tamaulipas coast, Mexico
    expect(inUS(-123.37, 48.42, 11)).toBe(false); // Victoria, BC
    expect(inUS(-125.5, 49.5, 9)).toBe(false); // Vancouver Island west coast
    expect(inUS(-66.0, 45.2, 10)).toBe(false); // Bay of Fundy
    expect(inUS(-79.4, 43.6, 10)).toBe(false); // Toronto, Lake Ontario
    expect(inUS(-132.0, 53.3, 9)).toBe(false); // Haida Gwaii
    expect(inUS(-173.0, 64.5, 9)).toBe(false); // Chukotka, Russia
    expect(inUS(-171.75, -13.85, 11)).toBe(false); // Apia, Samoa
    expect(inUS(-68.5, 18.5, 10)).toBe(false); // Dominican Republic east coast
  });

  it("loads OSM inland, where there are no ENC cells", () => {
    expect(inUS(-98.0, 39.0, 9)).toBe(false); // Kansas
  });

  it("loads OSM for a tile straddling a coverage edge", () => {
    expect(inUS(-126.0, 40.0, 5)).toBe(false);
    // The chart itself stops here, short of the US limit.
    expect(inUS(-64.93, 18.36, 12)).toBe(false); // north shore of St Thomas
    expect(inUS(-64.35, 17.6, 12)).toBe(false); // southeast of St Croix
  });

  it("keeps the Aleutians on both sides of the dateline", () => {
    expect(inUS(175.0, 52.5, 8)).toBe(true);
    expect(inUS(-175.0, 52.5, 8)).toBe(true);
  });

  it("loads OSM far from the US", () => {
    expect(inUS(-40.0, 35.0, 9)).toBe(false); // mid-Atlantic
    expect(inUS(9.19, 41.9, 9)).toBe(false); // Tyrrhenian Sea
  });
});

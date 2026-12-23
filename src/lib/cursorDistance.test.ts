import { describe, expect, it } from "vitest";
import { cursorDistance } from "./cursorDistance";

describe("cursorDistance", () => {
  it("uses whole feet under 1000 ft", () => {
    expect(cursorDistance(0)).toEqual({ value: "0", unit: "ft" });
    expect(cursorDistance(100)).toEqual({ value: "328", unit: "ft" });
    expect(cursorDistance(999 / 3.28084)).toEqual({ value: "999", unit: "ft" });
  });

  it("uses nautical miles from 1000 ft up", () => {
    expect(cursorDistance(1000 / 3.28084)).toEqual({ value: "0.16", unit: "nm" });
    expect(cursorDistance(1852)).toEqual({ value: "1.00", unit: "nm" });
  });

  it("never shows 1000 ft when rounding up", () => {
    expect(cursorDistance(999.7 / 3.28084).unit).toBe("nm");
  });
});

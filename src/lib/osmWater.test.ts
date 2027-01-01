import { describe, expect, it } from "vitest";
import { whitenWater } from "./osmWater";

describe("whitenWater", () => {
  it("whitens water and nothing else", () => {
    const px = new Uint8ClampedArray([
      0xaa,
      0xd3,
      0xdf,
      255, // water
      0xac,
      0xd2,
      0xdd,
      255, // water, a little off
      0xf2,
      0xef,
      0xe9,
      255, // land
      0xad,
      0xd1,
      0x9e,
      255, // forest
      0x66,
      0x66,
      0xff,
      255, // ferry line
    ]);
    whitenWater(px);
    expect([...px]).toEqual([
      255, 255, 255, 255, 255, 255, 255, 255, 0xf2, 0xef, 0xe9, 255, 0xad, 0xd1, 0x9e, 255, 0x66,
      0x66, 0xff, 255,
    ]);
  });
});

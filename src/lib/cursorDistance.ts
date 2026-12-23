const FEET_PER_METRE = 3.28084;
const METRES_PER_NM = 1852;

/** Boat-to-cursor distance for display: whole feet under 1000 ft, else nm. */
export function cursorDistance(meters: number): { value: string; unit: "ft" | "nm" } {
  const feet = Math.round(meters * FEET_PER_METRE);
  if (feet < 1000) return { value: String(feet), unit: "ft" };
  return { value: (meters / METRES_PER_NM).toFixed(2), unit: "nm" };
}

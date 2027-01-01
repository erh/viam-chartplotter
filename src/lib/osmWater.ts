// The OpenStreetMap base shows through the chart where no chart covers. Its blue
// water would read as shallow next to a chart, which draws deep water white, so
// under a chart its water is white too.

const WATER = [0xaa, 0xd3, 0xdf];
const TOLERANCE = 6;

/** Turns water white in RGBA pixels, in place. */
export function whitenWater(px: Uint8ClampedArray): void {
  for (let i = 0; i < px.length; i += 4) {
    if (
      Math.abs(px[i] - WATER[0]) <= TOLERANCE &&
      Math.abs(px[i + 1] - WATER[1]) <= TOLERANCE &&
      Math.abs(px[i + 2] - WATER[2]) <= TOLERANCE
    ) {
      px[i] = px[i + 1] = px[i + 2] = 255;
    }
  }
}

/** Loads a tile image with its water white. */
export async function loadWhiteWaterTile(src: string): Promise<HTMLCanvasElement> {
  const img = new Image();
  img.crossOrigin = "anonymous"; // or its pixels can't be read
  img.src = src;
  await img.decode();
  const canvas = document.createElement("canvas");
  canvas.width = img.naturalWidth;
  canvas.height = img.naturalHeight;
  const ctx = canvas.getContext("2d", { willReadFrequently: true });
  if (!ctx) throw new Error("no 2d canvas");
  ctx.drawImage(img, 0, 0);
  const data = ctx.getImageData(0, 0, canvas.width, canvas.height);
  whitenWater(data.data);
  ctx.putImageData(data, 0, 0);
  return canvas;
}

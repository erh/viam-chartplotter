import { afterEach, beforeEach, describe, expect, it, vi } from "vitest";

const start = { lat: 41.0, lng: -71.5 };
const end = { lat: 41.1, lng: -71.4 };

/** Stubs fetch: `config` answers /app-config, everything else gets `{}`. */
function stubFetch(config: () => Response) {
  const urls: string[] = [];
  vi.stubGlobal(
    "fetch",
    vi.fn(async (url: string) => {
      urls.push(url);
      return url === "/app-config" ? config() : new Response("{}");
    })
  );
  return urls;
}

const HOSTED = "https://nycmaps.checkmatemaps.com";

describe("chart API origin", () => {
  // The answer is cached per page load, so each test loads the modules fresh.
  beforeEach(() => vi.resetModules());
  afterEach(() => vi.unstubAllGlobals());

  it.each([
    ["has its own charts", ""],
    ["forwards to another server", "http://charts.example"],
  ])("uses our own origin when the module %s", async (_name, tileServerBaseURL) => {
    const urls = stubFetch(() => Response.json({ tileServerBaseURL }));
    const { planAutoRoute } = await import("./autoRoute");
    await planAutoRoute({ start, end });
    expect(urls[1]).toMatch(/^\/noaa-enc\/autoroute\?/);
  });

  it.each([
    ["a 404", () => new Response("nope", { status: 404 })],
    ["an HTML page", () => new Response("<!doctype html>")],
  ])("uses the hosted server when /app-config is %s", async (_name, config) => {
    const urls = stubFetch(config);
    const { planAutoRoute, optimizeRoute } = await import("./autoRoute");
    const { searchChart } = await import("./chartSearch");
    await planAutoRoute({ start, end });
    await optimizeRoute({ waypoints: [start, end] });
    await searchChart("montauk");
    expect(urls.filter((u) => u === "/app-config")).toHaveLength(1);
    expect(urls[1].startsWith(`${HOSTED}/noaa-enc/autoroute?`)).toBe(true);
    expect(urls[2]).toBe(`${HOSTED}/noaa-enc/optimize`);
    expect(urls[3].startsWith(`${HOSTED}/noaa-enc/search?`)).toBe(true);
  });

  it("asks again after a network failure instead of caching it", async () => {
    let up = false;
    stubFetch(() => {
      if (!up) throw new TypeError("network");
      return Response.json({ tileServerBaseURL: "" });
    });
    const { chartApiBase } = await import("./chartServer");
    expect(await chartApiBase()).toBe(HOSTED);
    up = true;
    expect(await chartApiBase()).toBe("");
  });
});

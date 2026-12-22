// Which origin answers the chart APIs (/noaa-enc/*, /noaa-weather/*).

/**
 * Hosted chart server used when the app is a pure static deploy (Viam
 * Applications, GitHub Pages) with no chartplotter module behind its origin.
 */
export const HOSTED_CHART_SERVER = "https://nycmaps.checkmatemaps.com";

let cached: Promise<string> | null = null;

/**
 * Where the JSON chart APIs (auto-route, optimize, search) live.
 *
 * A chartplotter server answers /app-config, and always serves these endpoints
 * itself: from its own database, or by forwarding them to the server that has
 * one (Go: render/proxy.go). So when /app-config answers, use our own origin,
 * which keeps a boat whose uplink only reaches the module working. When it
 * doesn't, there is no server here and the hosted one has to be asked directly,
 * the same fallback the map tiles use.
 */
export function chartApiBase(): Promise<string> {
  cached ??= detect();
  return cached;
}

async function detect(): Promise<string> {
  let resp: Response;
  try {
    resp = await fetch("/app-config");
  } catch {
    // A network failure may be momentary, so ask again next time.
    cached = null;
    return HOSTED_CHART_SERVER;
  }
  if (!resp.ok) return HOSTED_CHART_SERVER;
  try {
    // A static host can answer any path with 200 and an HTML page.
    const cfg = await resp.json();
    return typeof cfg?.tileServerBaseURL === "string" ? "" : HOSTED_CHART_SERVER;
  } catch {
    return HOSTED_CHART_SERVER;
  }
}

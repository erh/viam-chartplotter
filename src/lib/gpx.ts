// GPX export and import of routes.
//
// Export is GPX 1.1 of a waypoint list, shaped for chartplotter import (Garmin
// units read routes from Garmin/GPX/*.gpx on a memory card). The route is
// emitted as one <rte> whose <rtept>s carry sequential names so they're easy
// to identify after import.
import { simplifyTrack, type LatLng } from "./simplify";

function escapeXml(s: string): string {
  return s
    .replace(/&/g, "&amp;")
    .replace(/</g, "&lt;")
    .replace(/>/g, "&gt;")
    .replace(/"/g, "&quot;")
    .replace(/'/g, "&apos;");
}

// Waypoint names inside the route: "<prefix> 01", "<prefix> 02", … where the
// prefix is the route name truncated to keep names short on plotter screens.
function pointName(routeName: string, i: number): string {
  const prefix = routeName.trim().slice(0, 20) || "WP";
  return `${prefix} ${String(i + 1).padStart(2, "0")}`;
}

export function routeToGpx(name: string, waypoints: LatLng[]): string {
  const displayName = name.trim() || "Route";
  const pts = waypoints
    .map(
      (w, i) =>
        `    <rtept lat="${w.lat.toFixed(7)}" lon="${w.lng.toFixed(7)}">\n` +
        `      <name>${escapeXml(pointName(displayName, i))}</name>\n` +
        `    </rtept>`
    )
    .join("\n");
  return (
    `<?xml version="1.0" encoding="UTF-8"?>\n` +
    `<gpx version="1.1" creator="viam-chartplotter" xmlns="http://www.topografix.com/GPX/1/1">\n` +
    `  <rte>\n` +
    `    <name>${escapeXml(displayName)}</name>\n` +
    pts +
    `\n  </rte>\n` +
    `</gpx>\n`
  );
}

// Filesystem-safe download name derived from the route name.
export function gpxFilename(name: string): string {
  const slug = name
    .trim()
    .toLowerCase()
    .replace(/[^a-z0-9]+/g, "-")
    .replace(/^-+|-+$/g, "");
  return `${slug || "route"}.gpx`;
}

export function downloadGpx(name: string, waypoints: LatLng[]): void {
  const blob = new Blob([routeToGpx(name, waypoints)], { type: "application/gpx+xml" });
  const url = URL.createObjectURL(blob);
  const a = document.createElement("a");
  a.href = url;
  a.download = gpxFilename(name);
  document.body.appendChild(a);
  a.click();
  a.remove();
  URL.revokeObjectURL(url);
}

// ---- Import ---------------------------------------------------------------

// Track imports are thinned to waypoints with the same helper as the "save
// track as route" form; finer than its 200 m default because an imported track
// is usually wanted for the shape of a channel or harbor entrance.
const TRACK_GRANULARITY_M = 50;
const TRACK_MAX_POINTS = 500;

export type GpxKind = "route" | "track" | "waypoints";

export interface GpxImport {
  kind: GpxKind;
  name: string;
  waypoints: LatLng[];
  /** Usable points in the file, before a track is thinned. */
  sourceCount: number;
}

// GPX 1.0, 1.1 and un-namespaced files all turn up in practice, so elements are
// matched on local name only.
function descendants(el: Document | Element, name: string): Element[] {
  return Array.from(el.getElementsByTagNameNS("*", name));
}

function childText(el: Element, name: string): string {
  const child = Array.from(el.children).find((c) => c.localName === name);
  return child?.textContent?.replace(/\s+/g, " ").trim() ?? "";
}

function points(els: Element[]): LatLng[] {
  const out: LatLng[] = [];
  for (const el of els) {
    const lat = parseFloat(el.getAttribute("lat") ?? "");
    const lng = parseFloat(el.getAttribute("lon") ?? "");
    if (Math.abs(lat) <= 90 && Math.abs(lng) <= 180) out.push({ lat, lng });
  }
  return out;
}

/**
 * Everything in a GPX file that can become a saved route: each <rte> as-is,
 * each <trk> (segments joined) thinned to waypoints, and the loose <wpt>s in
 * file order. Entries with fewer than 2 usable points are skipped. Throws when
 * the text isn't GPX or holds nothing importable.
 */
export function parseGpx(text: string, filename = ""): GpxImport[] {
  const doc = new DOMParser().parseFromString(text.replace(/^\uFEFF/, "").trim(), "text/xml");
  if (descendants(doc, "parsererror").length > 0 || doc.documentElement?.localName !== "gpx") {
    throw new Error("Not a valid GPX file.");
  }

  const fallbackName = filename.replace(/\.[^.]*$/, "").trim() || "Imported route";
  const found: GpxImport[] = [];
  const add = (kind: GpxKind, name: string, pts: LatLng[]) => {
    if (pts.length < 2) return;
    const waypoints =
      kind === "track"
        ? simplifyTrack(pts, {
            granularityMeters: TRACK_GRANULARITY_M,
            toleranceMeters: TRACK_GRANULARITY_M / 5,
            maxPoints: TRACK_MAX_POINTS,
          }).waypoints
        : pts;
    if (waypoints.length < 2) return;
    found.push({ kind, name: name || fallbackName, waypoints, sourceCount: pts.length });
  };

  for (const rte of descendants(doc, "rte")) {
    add("route", childText(rte, "name"), points(descendants(rte, "rtept")));
  }
  for (const trk of descendants(doc, "trk")) {
    add("track", childText(trk, "name"), points(descendants(trk, "trkpt")));
  }
  add("waypoints", "", points(descendants(doc, "wpt")));

  if (found.length === 0) {
    throw new Error("No route, track or waypoints with at least 2 points in this file.");
  }
  return found;
}

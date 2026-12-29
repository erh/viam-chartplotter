// @vitest-environment jsdom
import { describe, it, expect } from "vitest";
import { parseGpx, routeToGpx, gpxFilename } from "./gpx";

describe("routeToGpx", () => {
  it("emits a route with named points and 1e-7 precision", () => {
    const xml = routeToGpx("Block Island Run", [
      { lat: 41.1631, lng: -71.5784 },
      { lat: 41.2042, lng: -71.5511 },
    ]);
    expect(xml).toContain(`<gpx version="1.1"`);
    expect(xml).toContain("<name>Block Island Run</name>");
    expect(xml).toContain(`<rtept lat="41.1631000" lon="-71.5784000">`);
    expect(xml).toContain("<name>Block Island Run 01</name>");
    expect(xml).toContain("<name>Block Island Run 02</name>");
    expect((xml.match(/<rtept /g) ?? []).length).toBe(2);
  });

  it("escapes XML in names", () => {
    const xml = routeToGpx(`Tom & Jerry's <run>`, [{ lat: 1, lng: 2 }]);
    expect(xml).toContain("<name>Tom &amp; Jerry&apos;s &lt;run&gt;</name>");
    expect(xml).not.toContain("<run>");
  });

  it("falls back to a default name", () => {
    const xml = routeToGpx("  ", [{ lat: 1, lng: 2 }]);
    expect(xml).toContain("<name>Route</name>");
    expect(xml).toContain("<name>Route 01</name>");
  });
});

describe("gpxFilename", () => {
  it("slugifies", () => {
    expect(gpxFilename("Block Island Run")).toBe("block-island-run.gpx");
    expect(gpxFilename("  A / B?  ")).toBe("a-b.gpx");
    expect(gpxFilename("!!!")).toBe("route.gpx");
  });
});

describe("parseGpx", () => {
  const gpx = (body: string, attrs = `version="1.1" xmlns="http://www.topografix.com/GPX/1/1"`) =>
    `<?xml version="1.0" encoding="UTF-8"?>\n<gpx ${attrs}>${body}</gpx>`;

  it("round-trips an exported route", () => {
    const waypoints = [
      { lat: 41.1631, lng: -71.5784 },
      { lat: 41.2042, lng: -71.5511 },
    ];
    expect(parseGpx(routeToGpx("Tom & Jerry's <run>", waypoints))).toEqual([
      { kind: "route", name: "Tom & Jerry's <run>", waypoints, sourceCount: 2 },
    ]);
  });

  it("reads every route, and names unnamed ones after the file, not a point", () => {
    const pts = `<rtept lat="1" lon="2"><name>A</name></rtept><rtept lat="3" lon="4"/>`;
    const got = parseGpx(gpx(`<rte><name> Out </name>${pts}</rte><rte>${pts}</rte>`), "trip.gpx");
    expect(got.map((g) => g.name)).toEqual(["Out", "trip"]);
  });

  it("joins track segments and thins them", () => {
    const seg = (from: number) =>
      `<trkseg>${Array.from({ length: 100 }, (_, i) => `<trkpt lat="41" lon="${-71 + (from + i) * 0.0001}"/>`).join("")}</trkseg>`;
    const [t] = parseGpx(gpx(`<trk><name>T</name>${seg(0)}${seg(100)}</trk>`));
    expect(t.kind).toBe("track");
    expect(t.sourceCount).toBe(200);
    expect(t.waypoints).toHaveLength(2);
    expect(t.waypoints[1].lng).toBeCloseTo(-70.9801, 6);
  });

  it("offers loose waypoints in file order", () => {
    const got = parseGpx(gpx(`<wpt lat="1" lon="2"/><wpt lat="3" lon="4"/>`), "marks.gpx");
    expect(got).toEqual([
      {
        kind: "waypoints",
        name: "marks",
        waypoints: [
          { lat: 1, lng: 2 },
          { lat: 3, lng: 4 },
        ],
        sourceCount: 2,
      },
    ]);
  });

  it("accepts GPX 1.0, no namespace, prefixes and a BOM", () => {
    const rte = `<rte><rtept lat="1" lon="2"/><rtept lat="3" lon="4"/></rte>`;
    expect(parseGpx(gpx(rte, `xmlns="http://www.topografix.com/GPX/1/0"`))).toHaveLength(1);
    expect(parseGpx("\uFEFF" + gpx(rte, ""))).toHaveLength(1);
    const prefixed = `<g:gpx xmlns:g="http://www.topografix.com/GPX/1/1"><g:rte><g:name>P</g:name><g:rtept lat="1" lon="2"/><g:rtept lat="3" lon="4"/></g:rte></g:gpx>`;
    expect(parseGpx(prefixed)[0].name).toBe("P");
  });

  it("skips points with missing or out-of-range coordinates", () => {
    const [r] = parseGpx(
      gpx(
        `<rte><rtept lat="1" lon="2"/><rtept lat="" lon="2"/><rtept lon="2"/><rtept lat="95" lon="2"/><rtept lat="3" lon="4"/></rte>`
      )
    );
    expect(r.waypoints).toEqual([
      { lat: 1, lng: 2 },
      { lat: 3, lng: 4 },
    ]);
  });

  it("rejects files that aren't GPX or have nothing to import", () => {
    expect(() => parseGpx("hello")).toThrow("Not a valid GPX file.");
    expect(() => parseGpx("<kml></kml>")).toThrow("Not a valid GPX file.");
    expect(() => parseGpx(gpx(`<rte><rtept lat="1" lon="2"/></rte>`))).toThrow("at least 2 points");
  });
});

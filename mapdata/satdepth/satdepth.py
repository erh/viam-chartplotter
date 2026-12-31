#!/usr/bin/env python3
"""Estimate shallow-water depth from Sentinel-2 images and a boat's soundings.

See README.md. Needs numpy, scipy, scikit-learn, rasterio and pillow.
"""
import argparse, gzip, json, os, re, urllib.request, warnings
from concurrent.futures import ThreadPoolExecutor
from pathlib import Path

import numpy as np
import rasterio
from PIL import Image
from rasterio.enums import Resampling
from rasterio.warp import transform
from scipy.ndimage import binary_erosion, label, map_coordinates, uniform_filter
from scipy.spatial import cKDTree
from sklearn.linear_model import HuberRegressor

warnings.filterwarnings("ignore", category=RuntimeWarning)
os.environ.update(GDAL_DISABLE_READDIR_ON_OPEN="EMPTY_DIR", CPL_VSIL_CURL_ALLOWED_EXTENSIONS=".tif")

BUCKET = "https://sentinel-cogs.s3.us-west-2.amazonaws.com/"
SIZE = 5490  # a Sentinel-2 tile at 20 m
BANDS = ("B02", "B03", "B04", "B08", "SCL")
# Tidal constituents, degrees per hour.
SPEEDS = np.array([28.9841042, 30.0, 28.4397295, 15.0410686, 13.9430356])  # M2 S2 N2 K1 O1
MAX_FIT_M = 12.0    # the colour stops changing with depth around here
MAX_SHOWN_M = 10.0  # and errors grow before that
VISIBLE_LN_GREEN = 5.9  # darker green than this is water too deep to see through
MARGIN_M = 0.3      # taken off every estimate, to err shallow
LAND, DEEP, NODATA = 253, 254, 255  # DEEP: the image shows no bottom


def get(url):
    return urllib.request.urlopen(url, timeout=30).read().decode()


# --- images ---------------------------------------------------------------

def images(tile, out, count, years):
    """Pick the clearest scenes and save their per-pixel median, after matching
    each scene's brightness to the rest so scene edges don't show."""
    base = f"sentinel-s2-l2a-cogs/{int(tile[:2])}/{tile[2]}/{tile[3:]}/"

    def listing(ym):
        p = f"{base}{ym[0]}/{ym[1]}/"
        return re.findall(r"<Prefix>(" + re.escape(p) + r"S2[^<]+/)</Prefix>",
                          get(f"{BUCKET}?list-type=2&delimiter=/&prefix={p}"))

    def score(p):
        try:
            q = json.loads(get(BUCKET + p + p.rstrip("/").split("/")[-1] + ".json"))["properties"]
        except OSError:
            return None
        orbit = re.search(r"_(R\d{3})_", q.get("s2:product_uri") or "")
        empty = q.get("s2:nodata_pixel_percentage") or 0
        return None if empty > 98 else (q["eo:cloud_cover"], p, orbit and orbit[1])

    def read(job):
        with rasterio.open(BUCKET + job[0] + job[1] + ".tif") as s:
            how = Resampling.nearest if job[1] == "SCL" else Resampling.average
            tr = s.transform * s.transform.scale(s.width / SIZE, s.height / SIZE)
            return s.read(1, out_shape=(SIZE, SIZE), resampling=how), tr, s.crs.to_string()

    with ThreadPoolExecutor(16) as ex:
        found = [p for r in ex.map(listing, [(y, m) for y in years for m in range(1, 13)]) for p in r]
        # Each orbit covers a different part of the tile, so take the clearest of each.
        orbits = {}
        for _, p, orbit in sorted((x for x in ex.map(score, found) if x), key=lambda x: x[:2]):
            orbits.setdefault(orbit, []).append(p)
        scenes = [p for ps in orbits.values() for p in ps[:count]]
        jobs = [(p, b) for p in scenes for b in BANDS]
        got = dict(zip(jobs, ex.map(read, jobs)))
    px = {b: np.stack([got[(p, b)][0] for p in scenes]) for b in BANDS}
    tr, crs = got[jobs[0]][1:]
    del got

    bad = (px["B02"] == 0) | (px["B08"] > 600) | np.isin(px["SCL"], (8, 9, 10))  # empty, land or glint, cloud

    def ln(band, rows, cols):
        v = np.log(px[band][:, rows, cols].astype("f4") + 100)
        v[bad[:, rows, cols]] = np.nan
        return v

    sub = slice(5, None, 12)
    green = np.nanmedian(ln("B03", sub, sub), 0)
    shallow = (green > 6) & (green < 7.6)
    offsets = {}
    for b in BANDS[:3]:
        v, o = ln(b, sub, sub), np.zeros(len(scenes), "f4")
        for _ in range(8):
            ref = np.nanmedian(v - o[:, None, None], 0)
            o = np.nan_to_num(np.nanmedian(np.where(shallow, v - ref, np.nan).reshape(len(scenes), -1), 1))
            o -= np.median(o)
        offsets[b] = o

    def strip(i):
        rows, every = slice(i, i + 305), slice(None)
        f = [np.nanmedian(ln(b, rows, every) - offsets[b][:, None, None], 0) for b in BANDS[:3]]
        nir = px["B08"][:, rows].astype("f4")
        nir[px["B02"][:, rows] == 0] = np.nan
        return np.stack(f + [np.nanmedian(nir, 0), (~bad[:, rows]).sum(0),
                             (px["B02"][:, rows] > 0).sum(0)]).astype("f4")

    with ThreadPoolExecutor(4) as ex:
        comp = np.concatenate(list(ex.map(strip, range(0, SIZE, 305))), 1)
    np.savez(out / f"{tile}.npz", comp=comp, tr=np.array(tr)[:6], crs=crs, scenes=[p.split("/")[-2] for p in scenes])
    print(tile, "from", len(scenes), "scenes in", len(orbits), "orbits")


# --- soundings --------------------------------------------------------------

def read_soundings(specs, transducer=0.0):
    """Read files given as PATH or PATH@METRES, the boat's own transducer depth.
    Depths come back measured from the waterline."""
    rows = []
    for spec in specs:
        path, _, below = spec.partition("@")
        a = np.loadtxt(gzip.open(path, "rt"), delimiter=",", skiprows=1, ndmin=2)
        a[:, 3] += float(below) if below else transducer
        rows.append(a)
    return np.vstack(rows)


def tide_basis(hour):
    a = np.radians(SPEEDS * np.asarray(hour)[:, None])
    return np.stack([np.cos(a), np.sin(a)], 2).reshape(len(a), -1)


def tide(paths, out):
    """Fit the tide to the hours the boat sat still."""
    p = read_soundings(paths)
    site = np.round(p[:, 0] * 500) * 1e6 + np.round(p[:, 1] * 500)  # about 200 m
    groups = {}
    for s, h, d, n in zip(site, p[:, 2], p[:, 3], p[:, 4]):
        groups.setdefault((s, h), []).append((d, n))
    rows = []
    for (s, h), v in groups.items():
        d, n = np.array(sorted(v)).T
        if n.sum() >= 120:
            rows.append((s, h, d[np.searchsorted(np.cumsum(n), n.sum() / 2)]))
    rows = np.array(rows)
    sites, inv, cnt = np.unique(rows[:, 0], return_inverse=True, return_counts=True)
    rows = rows[cnt[inv] >= 15]
    sites, inv = np.unique(rows[:, 0], return_inverse=True)
    a = np.hstack([np.eye(len(sites))[inv], tide_basis(rows[:, 1] + 0.5)])
    ok = np.ones(len(rows), bool)
    for _ in range(6):
        c = np.linalg.lstsq(a[ok], rows[ok, 2], rcond=None)[0]
        r = rows[:, 2] - a @ c
        ok = abs(r) < 4 * max(1.4826 * np.median(abs(r[ok])), 0.05)
    t = c[len(sites):]
    amp = np.hypot(t[::2], t[1::2])
    # Low water: M2, K1 and O1 all at their lowest.
    out.write_text(json.dumps({"coef": t.tolist(), "z0": float(amp[0] + amp[3] + amp[4])}))
    print(f"{ok.sum()} hours at {len(sites)} anchorages, left over {r[ok].std():.3f} m; "
          "M2 S2 N2 K1 O1 =", amp.round(3))


# --- depth ------------------------------------------------------------------

def nearby_error(rows, cols, at_rows, at_cols, residual):
    """The error the boat measured near each point, fading out over about a mile."""
    d, j = cKDTree(np.c_[at_rows, at_cols]).query(np.c_[rows, cols], k=min(24, len(residual)))
    w = np.exp(-d / 60.0)
    return (w * residual[j]).sum(1) / (w.sum(1) + 1.0)


def fit(x, y):
    k = np.bincount(y.astype(int), minlength=int(MAX_FIT_M) + 1)
    w = 1 / np.maximum(k, 30)[y.astype(int)]
    return HuberRegressor(max_iter=2000).fit(x[:, :3] - 6, y, sample_weight=w / w.mean())


def soundings_in(path, lat, lon):
    """How many soundings fall in a tile."""
    z = np.load(path)
    e, n = transform("EPSG:4326", str(z["crs"]), lon, lat)
    c, r = (np.array(e) - z["tr"][2]) / z["tr"][0], (np.array(n) - z["tr"][5]) / z["tr"][4]
    return int(((c >= 0) & (r >= 0) & (c < SIZE) & (r < SIZE)).sum())


def borrow(comp, tr, crs, done, want=6000):
    """Depths already worked out where this tile overlaps finished ones. They tie
    a tile the boats hardly visited to its neighbours, and hide the seam."""
    out = []
    for code, dtr, dcrs, _ in done:
        if dcrs != crs:
            continue
        dc, dr = int(round((tr[2] - dtr[2]) / dtr[0])), int(round((tr[5] - dtr[5]) / dtr[4]))
        r0, r1, c0, c1 = max(0, -dr), min(SIZE, SIZE - dr), max(0, -dc), min(SIZE, SIZE - dc)
        if r0 >= r1 or c0 >= c1:
            continue
        v = code[r0 + dr:r1 + dr, c0 + dc:c1 + dc]
        rr, cc = np.nonzero((v > 5) & (v < MAX_SHOWN_M * 10 - 10))
        out.append(np.c_[rr + r0, cc + c0, v[rr, cc] / 10 + 0.05 + MARGIN_M])
    if not out:
        return np.zeros((0, 3))
    out = np.vstack(out)
    return out[np.random.default_rng(0).permutation(len(out))[:want]]


def estimate(path, lat, lon, depth, done):
    z = np.load(path)
    comp, tr = z["comp"], z["tr"]
    e, n = transform("EPSG:4326", str(z["crs"]), lon, lat)
    c = ((np.array(e) - tr[2]) / tr[0]).astype(int)
    r = ((np.array(n) - tr[5]) / tr[4]).astype(int)
    ok = (c >= 0) & (r >= 0) & (c < SIZE) & (r < SIZE) & (depth > 0.3) & (depth < 30)
    cells, inv = np.unique((r * SIZE + c)[ok], return_inverse=True)
    parts = np.split(np.argsort(inv), np.cumsum(np.bincount(inv))[:-1])
    y = np.array([np.median(depth[ok][p]) for p in parts])
    rr, cc = cells // SIZE, cells % SIZE
    x = comp[:, rr, cc].T
    use = (x[:, 4] >= 3) & np.isfinite(x).all(1) & (x[:, 1] > VISIBLE_LN_GREEN)
    x, y, rr, cc = x[use], y[use], rr[use], cc[use]
    measured = len(y)
    if measured < 1500:
        b = borrow(comp, tr, str(z["crs"]), done)
        br, bc = b[:, 0].astype(int), b[:, 1].astype(int)
        bx = comp[:, br, bc].T
        good = np.isfinite(bx).all(1) & (bx[:, 1] > VISIBLE_LN_GREEN) & (bx[:, 4] >= 3)
        x, y = np.vstack([x, bx[good]]), np.r_[y, b[good, 2]]
        rr, cc = np.r_[rr, br[good]], np.r_[cc, bc[good]]
    if len(y) < 500:
        print(path.stem, "skipped: no soundings and no finished neighbour")
        return None
    near = y < MAX_FIT_M

    # Hold out 5 km squares to see how it does away from the tracks.
    blocks = (rr // 250) * 1000 + cc // 250
    ids = np.unique(blocks)
    fold = np.random.default_rng(0).integers(0, 6, len(ids))[np.searchsorted(ids, blocks)]
    guess = np.zeros(len(y))
    for f in np.unique(fold):
        t, q = near & (fold != f), fold == f
        m = fit(x[t], y[t])
        guess[q] = m.predict(x[q][:, :3] - 6) + nearby_error(
            rr[q], cc[q], rr[t], cc[t], y[t] - m.predict(x[t][:, :3] - 6))
    shown = (guess - MARGIN_M < MAX_SHOWN_M) & (np.arange(len(y)) < measured)  # score only real soundings
    print(f"{path.stem}: {measured} sounded cells, {len(y) - measured} from neighbours")
    check = np.c_[y, guess - MARGIN_M][shown]

    m = fit(x[near], y[near])
    res = y[near] - m.predict(x[near][:, :3] - 6)
    d = (np.tensordot(m.coef_, comp[:3] - 6, 1) + m.intercept_).astype("f4")
    g = np.arange(0, SIZE + 10, 10)
    gr, gc = np.meshgrid(g, g, indexing="ij")
    coarse = nearby_error(gr.ravel(), gc.ravel(), rr[near], cc[near], res).reshape(gr.shape)
    for i in range(0, SIZE, 610):
        q = np.mgrid[i:i + 610, 0:SIZE] / 10
        d[i:i + 610] += map_coordinates(coarse, q, order=1)
    d -= MARGIN_M

    green = np.nan_to_num(comp[1])
    seen = uniform_filter((green > VISIBLE_LN_GREEN).astype("f4"), 15) > 0.7
    # A patch is either mostly within reach or it is deep water with noise in it.
    deep = uniform_filter((np.nan_to_num(d, nan=99) > MAX_SHOWN_M).astype("f4"), 25) > 0.4
    hidden = (d > MAX_SHOWN_M) | ((~seen | deep) & (d > 3)) | ~np.isfinite(d) | (comp[4] < 3)
    code = np.where(hidden, NODATA, np.floor(np.clip(np.nan_to_num(d), 0, MAX_SHOWN_M) * 10)).astype("u1")
    code[hidden & (comp[4] >= 3) & np.isfinite(d)] = DEEP
    # The rim of an image has half-empty pixels that look like land, and so does
    # a stray boat or breaker in deep water.
    inside = binary_erosion(comp[5] >= 3, iterations=10, border_value=1)
    code[~inside] = NODATA
    land = (comp[3] > 900) & inside
    ids, _ = label(land, np.ones((3, 3)))
    big = np.bincount(ids.ravel()) >= 25
    big[0] = False
    code[land & (big[ids] | (uniform_filter(hidden.astype("f4"), 15) < 0.6))] = LAND
    return code, tr, str(z["crs"]), check


def lonlat(z, px, py):
    n = 256 * 2.0 ** z
    return px / n * 360 - 180, np.degrees(np.arctan(np.sinh(np.pi * (1 - 2 * py / n))))


def tile_pixel(lat, lon, zoom):
    n = 256 * 2.0 ** zoom
    y = (1 - np.arcsinh(np.tan(np.radians(lat))) / np.pi) / 2 * n
    return ((lon + 180) / 360 * n).astype(int), y.astype(int)


def write_pyramid(tiles, out, zoom, keep):
    """Write tiles and every zoom above them. keep picks which of four sorted
    pixels, shallowest first, stands for them one zoom out."""
    names = []
    for z in range(zoom, 6, -1):
        for (tx, ty), v in tiles.items():
            d = out / str(z) / str(tx)
            d.mkdir(parents=True, exist_ok=True)
            Image.fromarray(v).save(d / f"{ty}.png", optimize=True)
        names.append(f"z{z}:{len(tiles)}")
        up = {}
        for (tx, ty), v in tiles.items():
            q = np.sort(v.reshape(128, 2, 128, 2).swapaxes(1, 2).reshape(128, 128, 4), 2)
            up.setdefault((tx // 2, ty // 2), np.full((256, 256), NODATA, "u1"))[
                ty % 2 * 128:ty % 2 * 128 + 128, tx % 2 * 128:tx % 2 * 128 + 128] = q[:, :, keep]
        tiles = up
    print(out.name, "tiles", *names)


def measured_tiles(lat, lon, depth, estimate_tiles, zoom, est_zoom):
    """The boats' own depths, one per pixel, leaving out readings of a few metres
    where the satellite sees no bottom: sounders invent those in deep water."""
    px, py = tile_pixel(lat, lon, zoom)
    ex, ey = tile_pixel(lat, lon, est_zoom)
    deep = np.zeros(len(lat), bool)
    keys = (ex // 256) * 10 ** 6 + ey // 256
    for k in np.unique(keys):
        v = estimate_tiles.get((int(k // 10 ** 6), int(k % 10 ** 6)))
        if v is not None:
            m = keys == k
            deep[m] = v[ey[m] % 256, ex[m] % 256] == DEEP
    false = deep & (depth < 6)
    ok = ~false & (depth > 0) & (depth <= 20)
    cell, inv = np.unique(px[ok] * 10 ** 9 + py[ok], return_inverse=True)
    parts = np.split(np.argsort(inv), np.cumsum(np.bincount(inv))[:-1])
    d = depth[ok]
    val = np.array([np.median(d[p]) for p in parts])
    print(f"measured: {len(cell)} spots, {false.sum()} readings dropped as false bottoms")
    tiles = {}
    for c, v in zip(cell, np.floor(val * 10).astype("u1")):
        cx, cy = int(c // 10 ** 9), int(c % 10 ** 9)
        for x in range(cx - 1, cx + 2):  # soundings sit on an 11 m grid, a bit over a pixel
            for y in range(cy - 1, cy + 2):
                t = tiles.setdefault((x // 256, y // 256), np.full((256, 256), NODATA, "u1"))
                t[y % 256, x % 256] = min(t[y % 256, x % 256], v)
    return tiles


def build(work, paths, tide_file, transducer, out, zoom):
    p = read_soundings(paths, transducer)
    t = json.loads(tide_file.read_text())
    depth = p[:, 3] - tide_basis(p[:, 2] + 0.5) @ np.array(t["coef"]) - t["z0"]
    grids, checks = [], []
    for f in sorted(work.glob("*.npz"), key=lambda f: -soundings_in(f, p[:, 0], p[:, 1])):
        got = estimate(f, p[:, 0], p[:, 1], depth, grids)
        if got:
            grids.append(got)
            checks.append(got[3])
    y, g = np.vstack(checks).T
    print("true depth   points  typical error  90% within  >1 m too deep")
    for lo, hi in ((0, 3), (3, 5), (5, 8), (8, 12), (12, 30)):
        e = (g - y)[(y >= lo) & (y < hi)]
        if len(e):
            print(f"{lo:3}-{hi:<2} m {len(e):10} {np.median(abs(e)):11.2f} m {np.percentile(abs(e), 90):9.2f} m {(e > 1).mean():11.1%}")

    tiles = {}
    for code, tr, crs, _ in grids:
        corners = [(tr[2] + i * tr[0], tr[5] + j * tr[4]) for i in (0, SIZE) for j in (0, SIZE)]
        lon, lat = transform(crs, "EPSG:4326", *zip(*corners))
        n = 2.0 ** zoom
        xs = [int((v + 180) / 360 * n) for v in lon]
        ys = [int((1 - np.arcsinh(np.tan(np.radians(v))) / np.pi) / 2 * n) for v in lat]
        for ty in range(min(ys), max(ys) + 1):
            for tx in range(min(xs), max(xs) + 1):
                px, py = np.meshgrid(tx * 256 + np.arange(256) + 0.5, ty * 256 + np.arange(256) + 0.5)
                lo, la = lonlat(zoom, px, py)
                e, nn = transform("EPSG:4326", crs, lo.ravel(), la.ravel())
                c = np.floor((np.array(e) - tr[2]) / tr[0]).astype(int)
                r = np.floor((np.array(nn) - tr[5]) / tr[4]).astype(int)
                ok = (c >= 0) & (r >= 0) & (c < SIZE) & (r < SIZE)
                v = np.full(256 * 256, NODATA, "u1")
                v[ok] = code[r[ok], c[ok]]
                v = v.reshape(256, 256)
                if (v != NODATA).any():
                    old = tiles.get((tx, ty))
                    # Where two images overlap, keep the shallower. No data loses, land yields to water.
                    tiles[(tx, ty)] = v if old is None else np.minimum(old, v)
    write_pyramid(measured_tiles(p[:, 0], p[:, 1], depth, tiles, zoom + 1, zoom), out / "measured", zoom + 1, 0)
    # One zoom out, the second shallowest of four pixels.
    write_pyramid({k: v for k, v in tiles.items() if (v <= LAND).any()}, out, zoom, 1)
    (out / "VERSION").write_text(json.dumps({"soundings": len(p), "made": str(np.datetime64("now"))}) + "\n")


def main():
    ap = argparse.ArgumentParser(description=__doc__, formatter_class=argparse.RawDescriptionHelpFormatter)
    sub = ap.add_subparsers(dest="cmd", required=True)
    a = sub.add_parser("images", help="download and combine satellite images for one Sentinel-2 tile")
    a.add_argument("tile", help="for example 18RTN")
    a.add_argument("--work", type=Path, required=True)
    a.add_argument("--count", type=int, default=8, help="scenes from each orbit")
    a.add_argument("--years", type=int, nargs="+", required=True)
    a = sub.add_parser("tide", help="fit the tide to anchored soundings")
    a.add_argument("soundings", nargs="+")
    a.add_argument("--out", type=Path, required=True)
    a = sub.add_parser("build", help="fit depth and write the tiles")
    a.add_argument("soundings", nargs="+")
    a.add_argument("--work", type=Path, required=True)
    a.add_argument("--tide", type=Path, required=True)
    a.add_argument("--transducer", type=float, default=0.0, help="metres below the waterline, for files without their own")
    a.add_argument("--out", type=Path, required=True)
    a.add_argument("--zoom", type=int, default=13)
    o = ap.parse_args()
    if o.cmd == "images":
        o.work.mkdir(parents=True, exist_ok=True)
        images(o.tile, o.work, o.count, o.years)
    elif o.cmd == "tide":
        tide(o.soundings, o.out)
    else:
        build(o.work, o.soundings, o.tide, o.transducer, o.out, o.zoom)


if __name__ == "__main__":
    main()

#!/usr/bin/env python3
"""Estimate shallow-water depth from Sentinel-2 images and boats' soundings.

Usage: satdepth.py JOB.json

The depthsync component writes the job and runs this. See README.md.
"""
import gzip, json, multiprocessing, os, re, sys, time, urllib.parse, urllib.request, warnings
from concurrent.futures import ProcessPoolExecutor, ThreadPoolExecutor
from pathlib import Path

import numpy as np
import rasterio
from PIL import Image
from rasterio.enums import Resampling
from rasterio.features import rasterize
from rasterio.warp import transform
from scipy.ndimage import binary_dilation, binary_erosion, distance_transform_edt, gaussian_filter, label, map_coordinates, maximum_filter, median_filter, minimum_filter, uniform_filter
from scipy.spatial import cKDTree
from sklearn.linear_model import HuberRegressor

warnings.filterwarnings("ignore", category=RuntimeWarning)
os.environ.update(GDAL_DISABLE_READDIR_ON_OPEN="EMPTY_DIR", CPL_VSIL_CURL_ALLOWED_EXTENSIONS=".tif")

BUCKET = "https://sentinel-cogs.s3.us-west-2.amazonaws.com/"
SIZE = 10980  # a Sentinel-2 tile at 10 m
U = SIZE // 5490  # pixels in 20 m, which most window sizes below are counted in
BANDS = ("B02", "B03", "B04", "B08", "SCL")
# Tidal constituents, degrees per hour.
SPEEDS = np.array([28.9841042, 30.0, 28.4397295, 15.0410686, 13.9430356])  # M2 S2 N2 K1 O1
MAX_FIT_M = 12.0    # the colour stops changing with depth around here
MAX_SHOWN_M = 10.0  # and errors grow before that
VISIBLE_LN_GREEN = 5.6  # deep water is 4.7 to 5.4 in every tile, and a bottom at 8 m about 6.4
FAR_M = 2000        # this far from any sounding, the map also heeds NOAA's overview depths
MARGIN_M = 0.3      # least taken off every estimate, to err shallow; twice as much with no soundings near
MAX_MARGIN_M = 1.5
MAX_TOO_DEEP = 0.05 # the margin grows until this share of the boats' soundings, or fewer, is over 1 m too deep at any depth to 8 m
MIN_TIDE_HOURS = 200
MIN_CELLS = 500     # soundings, or depths from neighbours, a tile needs for its own fit
FAR = 101           # added to the code of an estimate that far out
ROCKS_MAX_M = 3.5   # deeper, dark bottom in a channel looks the same
LAND, DEEP, NODATA = 253, 254, 255  # DEEP: the image shows no bottom
SHORE, WET = 251, 252  # land on OpenStreetMap, and water there that looks like land
DOCK_M = 30         # docks, boats and surf can look like land this far from the shore
BOATS_M = 150       # and moored boats this far, but so can a rock that isn't mapped
FILL_M = 60         # how far to carry a depth into water that looks like land
BASIN_M = 80        # half the width of the biggest gap that closes a basin
UNSEEN_M = 100      # NOAA's overview shows false land this near the shore, so say it's water
OVERPASS = "https://overpass-api.de/api/interpreter"
SHORE_FOR_S = 25 * 86400  # how long to use OpenStreetMap's shoreline before fetching it again


# Regions known by name, as the Sentinel-2 tiles with shallow water in them.
# The Bahamas include Turks and Caicos, which share the chain and its banks.
REGIONS = {"bahamas": """
    17QNG 17QPG 17QQE 17QQF 17QQG 17QRE 17QRF 17QRG 17RPH 17RPJ 17RPK 17RPL 17RQH 17RQJ 17RQK 17RQL 17RRH 17RRJ
    18QTK 18QTL 18QTM 18QUK 18QUL 18QUM 18QVK 18QVL 18QVM 18QWK 18QWL 18QWM 18QXJ 18QXK 18QXL 18QYJ 18QYK
    18QZJ 18QZK 19QBD
    18RTN 18RTP 18RTQ 18RTR 18RUN 18RUP 18RUQ 18RVN""".split()}


def retry(f, *args):
    for wait in (2, 10, None):
        try:
            return f(*args)
        except OSError:  # rasterio's read errors are these too
            if wait is None:
                raise
            time.sleep(wait)


def get(url):
    return retry(lambda: urllib.request.urlopen(url, timeout=30).read().decode())


# --- regions ----------------------------------------------------------------

def tiles_in(west, south, east, north):
    """The Sentinel-2 tiles that touch a box, each as the names it may have."""
    out = []
    for zone in range(int((west + 180) // 6) + 1, int((east + 180) // 6) + 2):
        crs, z0 = f"EPSG:{32600 + zone}", zone * 6 - 186
        for north_km in range(0, 94):
            for east_km in range(1, 9):
                # Tiles hang 109.8 km down and right from their square's top left.
                e, n = np.meshgrid(np.linspace(0, 109800, 5) + east_km * 1e5, (north_km + 1) * 1e5 - np.linspace(0, 109800, 5))
                if n.min() < 0:
                    continue
                lon, lat = map(np.array, transform(crs, "EPSG:4326", e.ravel(), n.ravel()))
                if (max(west, z0) >= min(east, z0 + 6) or lon.max() < max(west, z0) or lon.min() > min(east, z0 + 6)
                        or lat.max() < south or lat.min() > north):
                    continue
                square = ("STUVWXYZ", "ABCDEFGH", "JKLMNPQR")[zone % 3][east_km - 1]
                square += "ABCDEFGHJKLMNPQRSTUV"[(north_km + (5 if zone % 2 == 0 else 0)) % 20]
                bands = ["CDEFGHJKLMNPQRSTUVWX"[min(int((v + 80) // 8), 19)] for v in (lat.mean(), lat.max(), lat.min())]
                out.append([f"{zone}{b}{square}" for b in dict.fromkeys(bands)])
    return out


def region_tiles(region):
    if region.get("bbox"):
        return tiles_in(*region["bbox"])
    return [[t] for t in REGIONS[region["name"].lower()]]


# --- OpenStreetMap's shoreline -----------------------------------------------

def fetch_shore(path, box):
    """OpenStreetMap's shoreline, docks and rocks in a box, much finer than the
    satellite sees them. Keeps an old copy if there's no answer, and returns None
    without one."""
    box = [round(v, 3) for v in box]
    old = json.loads(path.read_text()) if path.exists() else None
    if old and old.get("box") == box and time.time() - path.stat().st_mtime < SHORE_FOR_S:
        return read_shore(old["elements"])
    w, s, e, n = box
    query = (f"[out:json][timeout:240][maxsize:1000000000][bbox:{s},{w},{n},{e}];"
             '(way[natural=coastline];way[man_made~"^(pier|breakwater|groyne)$"];'
             'node["seamark:type"=rock];);out tags geom;')
    req = urllib.request.Request(OVERPASS, urllib.parse.urlencode({"data": query}).encode(),
                                 {"User-Agent": "viam-chartplotter-satdepth"})
    try:
        got = json.loads(retry(lambda: urllib.request.urlopen(req, timeout=300).read()))
        if got.get("remark") or not got["elements"]:
            raise ValueError(got.get("remark", "nothing there"))
        path.parent.mkdir(parents=True, exist_ok=True)
        part = path.with_suffix(".part")
        part.write_text(json.dumps({"box": box, "elements": got["elements"]}))
        part.rename(path)
        old = got
    except (OSError, ValueError) as err:
        print(f"no new shoreline from OpenStreetMap: {err}", flush=True)
    return read_shore(old["elements"]) if old else None


def read_shore(elements):
    """Islands as closed rings, docks as closed rings or lines, and rocks. A coast
    that leaves the box doesn't close, and is left to the satellite."""
    islands, pieces, docks, rocks = [], [], [], []
    for e in elements:
        if e["type"] == "node":
            rocks.append((e["lon"], e["lat"]))
            continue
        line = np.array([(p["lon"], p["lat"]) for p in e["geometry"]])
        if len(line) < 2:
            continue
        if e["tags"].get("natural") != "coastline":
            docks.append(line)
        elif (line[0] == line[-1]).all():
            islands.append(line)
        else:
            pieces.append(line)
    after = {tuple(p[0]): i for i, p in enumerate(pieces)}
    used = set()
    for i in range(len(pieces)):
        if i in used:
            continue
        chain, j = [], i
        while j is not None and j not in used:
            used.add(j)
            chain.append(pieces[j] if not chain else pieces[j][1:])
            j = after.get(tuple(pieces[j][-1]))
        ring = np.vstack(chain)
        if (ring[0] == ring[-1]).all():
            islands.append(ring)
    print(f"shoreline: {len(islands)} islands, {len(docks)} docks and breakwaters, {len(rocks)} rocks", flush=True)
    return {"land": [r for r in islands if len(r) > 3], "docks": docks, "rocks": rocks}


def is_ring(line):
    return len(line) > 3 and (line[0] == line[-1]).all()


def clip(ring, x0, y0, x1, y1):
    """The part of a ring in a box. Edges it gains run along the box."""
    for axis, at, sign in ((0, x0, 1), (0, x1, -1), (1, y0, 1), (1, y1, -1)):
        d = (ring[:, axis] - at) * sign
        if (d >= 0).all():
            continue
        nxt, dn = np.roll(ring, -1, 0), np.roll(d, -1)
        cross = (d >= 0) != (dn >= 0)
        f = np.where(cross, d / np.where(cross, d - dn, 1), 0)[:, None]
        both = np.stack([ring, ring + f * (nxt - ring)], 1).reshape(-1, 2)
        ring = both[np.stack([d >= 0, cross], 1).ravel()]
        if len(ring) < 3:
            return ring[:0]
    return ring


def shore_tiles(shore, out, zooms=(11, 12, 13)):
    """Write the shoreline as map tiles, a little bigger than their squares."""
    edge = 0.06
    for z in zooms:
        n, tiles = 2.0 ** z, {}

        def place(line):
            y = (1 - np.arcsinh(np.tan(np.radians(line[:, 1]))) / np.pi) / 2 * n
            return np.c_[(line[:, 0] + 180) / 360 * n, y]

        def thin(line):
            """Without points closer than a third of a pixel at the deepest zoom it's drawn at."""
            step = 1 / 256 / 3 / (32 if z == max(zooms) else 1)
            keep = np.r_[True, (np.diff(np.round(line / step), axis=0) != 0).any(1)]
            keep[-1] = True
            return line[keep]

        def add(kind, line, ring):
            q = thin(place(line))
            if len(q) < 2 + 2 * ring:
                return
            (x0, y0), (x1, y1) = np.floor(q.min(0) - edge).astype(int), np.floor(q.max(0) + edge).astype(int)
            for tx in range(x0, x1 + 1):
                strip = clip(q[:-1], tx - edge, y0 - 1, tx + 1 + edge, y1 + 2) if ring else q
                for ty in range(y0, y1 + 1) if len(strip) else ():
                    part = clip(strip, tx - edge, ty - edge, tx + 1 + edge, ty + 1 + edge) if ring else q
                    if len(part) > 1:
                        # Pixels of the tile, which can be outside 0 to 256.
                        part = np.round((part - (tx, ty)) * 256, 2)
                        tiles.setdefault((tx, ty), {}).setdefault(kind, []).append(part.tolist())

        for r in shore["land"]:
            add("land", r, True)
        for r in shore["docks"]:
            add("docks" if is_ring(r) else "walls", r, is_ring(r))
        for lon, lat in place(np.array(shore["rocks"]).reshape(-1, 2)):
            t = int(lon), int(lat)
            tiles.setdefault(t, {}).setdefault("rocks", []).append(
                [round((lon - t[0]) * 256, 2), round((lat - t[1]) * 256, 2)])
        for (tx, ty), t in tiles.items():
            d = out / str(z) / str(tx)
            d.mkdir(parents=True, exist_ok=True)
            (d / f"{ty}.json").write_text(json.dumps(t, separators=(",", ":")))
        print(f"shoreline z{z}: {len(tiles)} tiles")


def disk(r):
    y, x = np.mgrid[-r:r + 1, -r:r + 1]
    return x * x + y * y <= r * r


def fit_shore(code, tr, crs, shore):
    """Settle what is land by OpenStreetMap's shoreline. The image takes docks,
    boats and surf for land, so next to the shore and in basins its land is water,
    as deep as the shallowest water by it. A little farther out it is moored boats or
    a rock that isn't on the map, so it gets the shallowest colour and no depth. Land
    it sees beyond that stays. Water by the shore whose bottom can't be seen
    is marked as water too."""
    px = tr[0]
    lon0, lat0 = transform(crs, "EPSG:4326", [tr[2], tr[2] + SIZE * px] * 2,
                           [tr[5]] * 2 + [tr[5] + SIZE * tr[4]] * 2)

    def shapes(lines):
        got = [v for v in lines if v[:, 0].max() > min(lon0) and v[:, 0].min() < max(lon0)
               and v[:, 1].max() > min(lat0) and v[:, 1].min() < max(lat0)]
        ends = np.cumsum([len(v) for v in got])
        if not got:
            return []
        xy = np.array(transform("EPSG:4326", crs, *np.vstack(got).T)).T
        return [{"type": "Polygon" if is_ring(v) else "LineString", "coordinates": [q.tolist()] if is_ring(v) else q.tolist()}
                for v, q in zip(got, np.split(xy, ends[:-1]))]

    def burn(lines, touched=False):
        s = shapes(lines)
        if not s:
            return np.zeros(code.shape, bool)
        return rasterize(s, code.shape, transform=rasterio.Affine(*tr), all_touched=touched, dtype="u1").astype(bool)

    land = burn(shore["land"])
    solid = land | burn(shore["docks"], True)
    to_solid = distance_transform_edt(~solid) * px
    # Closing the gaps between shores fills in basins.
    basin = distance_transform_edt(to_solid <= BASIN_M) * px > BASIN_M
    out = code.copy()
    fake = (code == LAND) & ~land & (basin | (to_solid <= DOCK_M))
    depth = np.where(code < SHORE, code, NODATA).astype("u1")
    # Look a little past the nearest water, for the shallowest of what's there.
    low = minimum_filter(depth, 3)
    far, near = distance_transform_edt(depth == NODATA, return_indices=True)
    out[fake | ((code == LAND) & ~land & (to_solid <= BOATS_M))] = WET
    fill = fake & (far * px <= FILL_M)
    out[fill] = low[near[0][fill], near[1][fill]]
    # Dark bottom looks deep, and the image has small gaps.
    gap = (code == NODATA) & (distance_transform_edt(code == NODATA) * px <= FILL_M)
    out[((code == DEEP) | gap) & ~land & (basin | (to_solid <= UNSEEN_M))] = WET
    out[land & (code != NODATA)] = SHORE
    return out


# --- images ---------------------------------------------------------------

def images(tile, out, years, count=8):
    """Pick the clearest scenes and save their per-pixel median, after matching
    each scene's brightness to the rest so scene edges don't show. False if the tile
    has none."""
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
        if not scenes:
            return False
        jobs = [(p, b) for p in scenes for b in BANDS]
        got = dict(zip(jobs, ex.map(lambda j: retry(read, j), jobs)))
    px = {b: np.stack([got[(p, b)][0] for p in scenes]) for b in BANDS}
    tr, crs = got[jobs[0]][1:]
    del got

    bad = (px["B02"] == 0) | (px["B08"] > 600) | np.isin(px["SCL"], (8, 9, 10))  # empty, land or glint, cloud

    # Sun glint and haze brighten every band about equally, and water is black in
    # near infrared, so take the near infrared off. Use the darkest fifth of each
    # kilometre, as the bottom itself shows in it where it's very shallow.
    km = 45 * U

    def haze(i):
        v = np.where(bad[i], np.nan, px["B08"][i].astype("f4"))
        v = np.nanpercentile(v.reshape(SIZE // km, km, SIZE // km, km).swapaxes(1, 2).reshape(-1, km * km), 20, axis=1)
        v = v.reshape(SIZE // km, SIZE // km)
        gap = ~np.isfinite(v)
        if gap.all():
            return np.zeros_like(v)
        v = v[tuple(distance_transform_edt(gap, return_distances=False, return_indices=True))]
        return gaussian_filter(v, 1)

    with ThreadPoolExecutor(6) as ex:
        dim = np.stack(list(ex.map(haze, range(len(scenes)))))

    def ln(band, rows, cols):
        r, c = np.arange(SIZE)[rows], np.arange(SIZE)[cols]
        v = px[band][:, rows, cols].astype("f4") - dim[:, r // km][:, :, c // km]
        v = np.log(np.maximum(v, -60) + 100)
        v[bad[:, rows, cols]] = np.nan
        return v

    sub = slice(5 * U, None, 12 * U)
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
    part = out / f"{tile}.part.npz"  # half precision is finer than the images are
    np.savez_compressed(part, comp=comp.astype("f2"), tr=np.array(tr)[:6], crs=crs, scenes=[p.split("/")[-2] for p in scenes])
    part.rename(out / f"{tile}.npz")
    print(f"{tile}: {len(scenes)} scenes from {len(orbits)} orbits", flush=True)
    return True


def fetch_images(names, out, years, newer_than):
    """The image file of a tile, downloaded if there is none newer than a time, or
    None if there are no images. names are what the tile may be called."""
    for t in names:
        path = out / f"{t}.npz"
        if path.exists():
            if round(float(np.load(path)["tr"][0])) != 109800 // SIZE:  # from before the images were 10 m
                path.unlink()
            elif path.stat().st_mtime < newer_than:
                images(t, out, years)
            if path.exists():
                return path
    if (out / f"{names[0]}.none").exists():
        return None
    for t in names:
        if images(t, out, years):
            return out / f"{t}.npz"
    (out / f"{names[0]}.none").touch()
    return None


def fetch_all(regions, out, years, newer_than):
    """Each region's image files. A tile in two regions goes to the first."""
    out.mkdir(parents=True, exist_ok=True)
    wanted = [(i, names) for i, region in enumerate(regions) for names in region_tiles(region)]
    # One tile's scenes take nearly 30 GB.
    ram = os.sysconf("SC_PAGE_SIZE") * os.sysconf("SC_PHYS_PAGES")
    workers = int(min(4, max(1, ram // 36e9)))
    paths, seen = [[] for _ in regions], set()
    with ProcessPoolExecutor(workers, max_tasks_per_child=1) as ex:
        jobs = [(i, ex.submit(fetch_images, names, out, years, newer_than)) for i, names in wanted]
        for i, job in jobs:
            path = job.result()
            if path and path not in seen:
                seen.add(path)
                paths[i].append(path)
    return paths


def composite(path):
    z = np.load(path)
    return z["comp"].astype("f4"), z["tr"], str(z["crs"])


# --- soundings --------------------------------------------------------------

def read_soundings(boats):
    """Every boat's rows, with depths from the waterline and the boat's number."""
    rows = [np.zeros((0, 6))]
    for i, boat in enumerate(boats):
        for path in sorted(Path(boat["dir"]).glob("*.csv.gz")):
            a = np.loadtxt(gzip.open(path, "rt"), delimiter=",", skiprows=1, ndmin=2)
            if len(a):
                a[:, 3] += boat["transducer_m"]
                rows.append(np.c_[a, np.full(len(a), i)])
    return np.vstack(rows)


def read_charted(path):
    """Soundings from detailed charts, already from low water, as lat, lon, depth."""
    return np.loadtxt(path, delimiter=",", skiprows=1, ndmin=2) if path else np.zeros((0, 3))


def tide_basis(hour):
    a = np.radians(SPEEDS * np.asarray(hour)[:, None])
    return np.stack([np.cos(a), np.sin(a)], 2).reshape(len(a), -1)


def tide(p):
    """Fit the tide to the hours the boats sat still. Returns the fit and how far
    low water is below the middle, or None without enough of them."""
    site = (np.round(p[:, 0] * 500) * 1e6 + np.round(p[:, 1] * 500)) * 100 + p[:, 5]  # about 200 m, by boat
    groups = {}
    for s, h, d, n in zip(site, p[:, 2], p[:, 3], p[:, 4]):
        groups.setdefault((s, h), []).append((d, n))
    rows = []
    for (s, h), v in groups.items():
        d, n = np.array(sorted(v)).T
        if n.sum() >= 120:
            rows.append((s, h, d[np.searchsorted(np.cumsum(n), n.sum() / 2)]))
    rows = np.array(rows).reshape(-1, 3)
    sites, inv, cnt = np.unique(rows[:, 0], return_inverse=True, return_counts=True)
    rows = rows[cnt[inv] >= 15]
    if len(rows) < MIN_TIDE_HOURS:
        return None
    sites, inv = np.unique(rows[:, 0], return_inverse=True)
    a = np.hstack([np.eye(len(sites))[inv], tide_basis(rows[:, 1] + 0.5)])
    ok = np.ones(len(rows), bool)
    for _ in range(6):
        c = np.linalg.lstsq(a[ok], rows[ok, 2], rcond=None)[0]
        r = rows[:, 2] - a @ c
        ok = abs(r) < 4 * max(1.4826 * np.median(abs(r[ok])), 0.05)
    t = c[len(sites):]
    amp = np.hypot(t[::2], t[1::2])
    print(f"tide: {ok.sum()} hours at {len(sites)} anchorages, left over {r[ok].std():.3f} m; "
          "M2 S2 N2 K1 O1 =", amp.round(3), flush=True)
    # Low water: M2, K1 and O1 all at their lowest.
    return t, amp[0] + amp[3] + amp[4]


# --- rocks ---------------------------------------------------------------------

def rocks(comp, code):
    """Pixels that look like rock or reef: much darker in blue than the bottom
    within 200 m, but no darker in red. A deeper spot is darker in both."""
    step = 3 * U
    blue, green, red = (
        b - np.kron(median_filter(np.nan_to_num(b[U::step, U::step]), size=7), np.ones((step, step), "f4"))
        for b in comp[:3])
    m = (blue < -0.2) & (red - blue > 0.28) & (red > -0.03) & (comp[1] > 6.2)
    # The bottom around has to be shallow too, not just the spot.
    around = median_filter(code[U::step, U::step], size=7)
    m &= (code < ROCKS_MAX_M * 10) & (np.kron(around, np.ones((step, step), "u1")) < ROCKS_MAX_M * 10)
    m &= ~binary_dilation(comp[3] > 900, iterations=2 * U)
    ids, _ = label(m, np.ones((3, 3)))
    big = np.bincount(ids.ravel()) >= 2 * U * U
    big[0] = False
    return big[ids]


# --- depth ------------------------------------------------------------------

def nearby_error(rows, cols, at_rows, at_cols, residual):
    """The error the boat measured near each point, fading out over about a mile."""
    d, j = cKDTree(np.c_[at_rows, at_cols]).query(np.c_[rows, cols], k=np.arange(1, min(24, len(residual)) + 1))
    w = np.exp(-d / (60.0 * U))
    return (w * residual[j]).sum(1) / (w.sum(1) + 1.0)


def fit(x, y):
    k = np.bincount(y.astype(int), minlength=int(MAX_FIT_M) + 1)
    w = 1 / np.maximum(k, 30)[y.astype(int)]
    return HuberRegressor(max_iter=2000).fit(x[:, :3] - 6, y, sample_weight=w / w.mean())


def sounded_cells(path, lat, lon, depth):
    """The colour and the median depth of every pixel the boats sounded."""
    comp, tr, crs = composite(path)
    e, n = transform("EPSG:4326", crs, lon, lat)
    c = np.floor((np.array(e) - tr[2]) / tr[0]).astype(int)
    r = np.floor((np.array(n) - tr[5]) / tr[4]).astype(int)
    ok = (c >= 0) & (r >= 0) & (c < SIZE) & (r < SIZE) & (depth > 0.3) & (depth < 30)
    if not ok.any():
        return np.zeros((0, comp.shape[0])), np.zeros(0), np.zeros(0, int), np.zeros(0, int)
    cells, inv = np.unique((r * SIZE + c)[ok], return_inverse=True)
    parts = np.split(np.argsort(inv), np.cumsum(np.bincount(inv))[:-1])
    d = depth[ok]
    y = np.array([np.median(d[p]) for p in parts])
    return visible(comp, y, cells // SIZE, cells % SIZE)


def visible(comp, y, rr, cc):
    x = comp[:, rr, cc].T
    use = (x[:, 4] >= 3) & np.isfinite(x).all(1) & (x[:, 1] > VISIBLE_LN_GREEN)
    return x[use], y[use], rr[use], cc[use]


def borrow(comp, tr, crs, done, margin, want=6000):
    """Depths already worked out where this tile overlaps finished ones. They tie
    a tile the boats hardly visited to its neighbours, and hide the seam."""
    g = np.arange(4 * U, SIZE, 8 * U)
    rr, cc = (v.ravel() for v in np.meshgrid(g, g, indexing="ij"))
    e, n = tr[2] + (cc + 0.5) * tr[0], tr[5] + (rr + 0.5) * tr[4]
    corner = np.array([0, len(g) - 1, len(rr) - len(g), len(rr) - 1])
    out = []
    for code, dtr, dcrs, _ in done:
        def place(i):
            x, y = (e[i], n[i]) if dcrs == crs else map(np.array, transform(crs, dcrs, e[i], n[i]))
            return np.floor((y - dtr[5]) / dtr[4]).astype(int), np.floor((x - dtr[2]) / dtr[0]).astype(int)
        r, c = place(corner)
        if r.max() < 0 or c.max() < 0 or r.min() >= SIZE or c.min() >= SIZE:
            continue
        r, c = place(slice(None))
        i = np.nonzero((r >= 0) & (c >= 0) & (r < SIZE) & (c < SIZE))[0]
        v = code[r[i], c[i]]
        good = (v > 5) & (v < MAX_SHOWN_M * 10 - 10)
        out.append(np.c_[rr[i][good], cc[i][good], v[good] / 10 + 0.05 + margin])
    out = np.vstack(out) if out else np.zeros((0, 3))
    out = out[np.random.default_rng(0).permutation(len(out))[:want]]
    return visible(comp, out[:, 2], out[:, 0].astype(int), out[:, 1].astype(int))


def held_out(x, y, rr, cc):
    """What the map would say in 5 km squares if the boats hadn't been there."""
    blocks = (rr // (250 * U)) * 1000 + cc // (250 * U)
    ids = np.unique(blocks)
    fold = np.random.default_rng(0).integers(0, 6, len(ids))[np.searchsorted(ids, blocks)]
    near = y < MAX_FIT_M
    guess = np.full(len(y), np.nan)
    for f in np.unique(fold):
        t, q = near & (fold != f), fold == f
        if t.sum() < MIN_CELLS:
            continue
        m = fit(x[t], y[t])
        guess[q] = m.predict(x[q][:, :3] - 6) + nearby_error(
            rr[q], cc[q], rr[t], cc[t], y[t] - m.predict(x[t][:, :3] - 6))
    return guess


def estimate(path, cells, done, margin, general=None):
    """Depth codes for a tile, or None if it has too few soundings and shares no
    shallow water with a finished tile. general, the fit to every sounded tile,
    is for those that never will."""
    comp, tr, crs = composite(path)
    x, y, rr, cc = cells
    how = f"{len(y)} sounded cells"
    if len(y) < 1500:
        bx, by, br, bc = borrow(comp, tr, crs, done, margin)
        x, y, rr, cc = np.vstack([x, bx]), np.r_[y, by], np.r_[rr, br], np.r_[cc, bc]
        how += f", {len(by)} from neighbours"
    near = y < MAX_FIT_M
    x, y, rr, cc = x[near], y[near], rr[near], cc[near]
    if len(y) >= MIN_CELLS:
        m = fit(x, y)
    elif general is None:
        return None
    else:
        m, margin = general, 2 * margin
        how += ", so using the fit to all tiles"
    print(f"{path.stem}: {how}", flush=True)

    d = (np.tensordot(m.coef_, comp[:3] - 6, 1) + m.intercept_).astype("f4")
    if len(y):
        g = np.arange(0, SIZE + 10 * U, 10 * U)
        gr, gc = np.meshgrid(g, g, indexing="ij")
        coarse = nearby_error(gr.ravel(), gc.ravel(), rr, cc, y - m.predict(x[:, :3] - 6)).reshape(gr.shape)
        for i in range(0, SIZE, 610):
            d[i:i + 610] += map_coordinates(coarse, np.mgrid[i:i + 610, 0:SIZE] / (10 * U), order=1)
    d -= margin

    seen = uniform_filter((np.nan_to_num(comp[1]) > VISIBLE_LN_GREEN).astype("f4"), 15 * U) > 0.7
    # A patch is either mostly within reach or it is deep water with noise in it.
    deep = uniform_filter((np.nan_to_num(d, nan=99) > MAX_SHOWN_M).astype("f4"), 25 * U) > 0.4
    known = np.isfinite(d) & (comp[4] >= 3)
    hidden = (d > MAX_SHOWN_M) | ((~seen | deep) & (d > 3)) | ~known
    code = np.floor(np.clip(np.nan_to_num(d), 0, MAX_SHOWN_M) * 10).astype("u1")
    code[hidden] = DEEP
    code[~known] = NODATA
    # The rim of an image has half-empty pixels that look like land, and so does
    # a stray boat or breaker in deep water.
    inside = binary_erosion(comp[5] >= 3, iterations=10 * U, border_value=1)
    code[~inside] = NODATA
    land = (comp[3] > 900) & inside
    ids, _ = label(land, np.ones((3, 3)))
    big = np.bincount(ids.ravel()) >= 25 * U * U
    big[0] = False
    # Cloud left in a thin stack of images looks like land too, but a real cay
    # has shallows around it.
    alone = uniform_filter((hidden & ~land).astype("f4"), 41 * U) > 0.95 * uniform_filter((~land).astype("f4"), 41 * U)
    big &= (np.bincount(ids.ravel()) >= 400 * U * U) | (np.bincount(ids.ravel(), alone.ravel()) == 0)
    code[land & (big[ids] | (uniform_filter(hidden.astype("f4"), 15 * U) < 0.6))] = LAND
    return code, tr, crs, rocks(comp, code)


def safe_margin(y, guess):
    """How much to take off so that few places are much shallower than the map says."""
    for margin in np.arange(MARGIN_M, MAX_MARGIN_M, 0.1):
        shown = np.isfinite(guess) & (guess - margin < MAX_SHOWN_M)
        bands = [shown & (y >= lo) & (y < hi) for lo, hi in ((0, 3), (3, 5), (5, 8))]
        if all((guess - margin - y > 1)[b].mean() <= MAX_TOO_DEEP for b in bands if b.sum() >= 200):
            return float(margin)
    return MAX_MARGIN_M


def score(title, y, guess, margin):
    ok = np.isfinite(guess) & (guess - margin < MAX_SHOWN_M)
    y, g = y[ok], guess[ok] - margin
    out = []
    print(title)
    print("true depth   points  typical error  90% within  >1 m too deep")
    for lo, hi in ((0, 3), (3, 5), (5, 8), (8, 12), (12, 30)):
        e = (g - y)[(y >= lo) & (y < hi)]
        if len(e):
            print(f"{lo:3}-{hi:<2} m {len(e):10} {np.median(abs(e)):11.2f} m {np.percentile(abs(e), 90):9.2f} m {(e > 1).mean():11.1%}", flush=True)
            out.append({"from_m": lo, "to_m": hi, "points": len(e), "typical_error_m": round(float(np.median(abs(e))), 2),
                        "over_1m_too_deep": round(float((e > 1).mean()), 4)})
    return out


def lonlat(z, px, py):
    n = 256 * 2.0 ** z
    return px / n * 360 - 180, np.degrees(np.arctan(np.sinh(np.pi * (1 - 2 * py / n))))


def tile_pixel(lat, lon, zoom):
    n = 256 * 2.0 ** zoom
    y = (1 - np.arcsinh(np.tan(np.radians(lat))) / np.pi) / 2 * n
    return ((lon + 180) / 360 * n).astype(int), y.astype(int)


def write_pyramid(tiles, out, zoom, keep, far=None):
    """Write tiles and every zoom above them. keep picks which of four sorted
    pixels, shallowest first, stands for them one zoom out."""
    names = []
    for z in range(zoom, 6, -1):
        for (tx, ty), v in tiles.items():
            d = out / str(z) / str(tx)
            d.mkdir(parents=True, exist_ok=True)
            if far:
                v = np.where((v < SHORE) & far(z, tx, ty), v + FAR, v).astype("u1")
            Image.fromarray(v).save(d / f"{ty}.png", optimize=True)
        names.append(f"z{z}:{len(tiles)}")
        up = {}
        for (tx, ty), v in tiles.items():
            q = np.sort(v.reshape(128, 2, 128, 2).swapaxes(1, 2).reshape(128, 128, 4), 2)
            up.setdefault((tx // 2, ty // 2), np.full((256, 256), NODATA, "u1"))[
                ty % 2 * 128:ty % 2 * 128 + 128, tx % 2 * 128:tx % 2 * 128 + 128] = q[:, :, keep]
        tiles = up
    print(out.name, "tiles", *names)


def near_a_bank(ex, ey, estimate_tiles, reach=22):
    """Whether the satellite sees land or a bottom within about 1.5 km."""
    keys = np.array([k for k, v in estimate_tiles.items() if (v <= LAND).any()])
    lo, hi = keys.min(0) - 1, keys.max(0) + 2
    grid = np.zeros(((hi - lo)[1] * 32, (hi - lo)[0] * 32), bool)  # 8 pixels, about 70 m, to a square
    for tx, ty in keys:
        v = estimate_tiles[tx, ty] <= LAND
        y, x = (ty - lo[1]) * 32, (tx - lo[0]) * 32
        # Most of a square, so noise in deep water doesn't count.
        grid[y:y + 32, x:x + 32] = v.reshape(32, 8, 32, 8).mean((1, 3)) > 0.5
    grid = maximum_filter(grid, 2 * reach + 1)
    x, y = ex // 8 - lo[0] * 32, ey // 8 - lo[1] * 32
    ok = (x >= 0) & (y >= 0) & (x < grid.shape[1]) & (y < grid.shape[0])
    out = np.zeros(len(ex), bool)
    out[ok] = grid[y[ok], x[ok]]
    return out


def measured_tiles(lat, lon, depth, estimate_tiles, zoom):
    """The boats' own depths, one per pixel. Sounders invent steady, believable
    depths in very deep water, so leave out any far from water the satellite can
    see the bottom of, and any shallow one where it sees none."""
    px, py = tile_pixel(lat, lon, zoom)
    deep = np.zeros(len(lat), bool)
    keys = (px // 256) * 10 ** 6 + py // 256
    for k in np.unique(keys):
        v = estimate_tiles.get((int(k // 10 ** 6), int(k % 10 ** 6)))
        if v is not None:
            m = keys == k
            deep[m] = v[py[m] % 256, px[m] % 256] == DEEP
    false = (deep & (depth < 10)) | ~near_a_bank(px, py, estimate_tiles)
    ok = ~false & (depth > 0)
    cell, inv = np.unique(px[ok] * 10 ** 9 + py[ok], return_inverse=True)
    parts = np.split(np.argsort(inv), np.cumsum(np.bincount(inv))[:-1])
    d = np.minimum(depth[ok], 20)  # 20 stands for "20 or more"
    val = np.array([np.percentile(d[p], 25) for p in parts])  # where passes differ, lean shallow
    print(f"measured: {len(cell)} spots, {false.sum()} readings dropped as false bottoms")
    # Soundings sit on an 11 m grid, a bit over a pixel, so fill the pixels around.
    around = np.mgrid[-1:2, -1:2].reshape(2, -1)
    x = (cell // 10 ** 9)[:, None] + around[0]
    y = (cell % 10 ** 9)[:, None] + around[1]
    v = np.broadcast_to(np.floor(val * 10).astype("u1")[:, None], x.shape)
    x, y, v = x.ravel(), y.ravel(), v.ravel()
    key = (x // 256) * 10 ** 6 + y // 256
    order = np.argsort(key)
    x, y, v, key = x[order], y[order], v[order], key[order]
    tiles = {}
    ends = np.r_[0, np.nonzero(np.diff(key))[0] + 1, len(key)]
    for i, j in zip(ends[:-1], ends[1:]):
        t = np.full((256, 256), NODATA, "u1")
        np.minimum.at(t, (y[i:j] % 256, x[i:j] % 256), v[i:j])
        tiles[int(key[i] // 10 ** 6), int(key[i] % 10 ** 6)] = t
    return tiles


def to_tiles(grid, zoom):
    """Cut one Sentinel-2 tile into map tiles, with each pixel's distance from the
    edge of the image so overlapping ones can be blended."""
    code, tr, crs = grid[:3]
    full = np.pad(code[::10, ::10] != NODATA, 1)
    inner = distance_transform_edt(full)[1:-1, 1:-1].astype("f4")
    corners = [(tr[2] + i * tr[0], tr[5] + j * tr[4]) for i in (0, SIZE) for j in (0, SIZE)]
    lon, lat = transform(crs, "EPSG:4326", *zip(*corners))
    xs, ys = tile_pixel(np.array(lat), np.array(lon), zoom)
    tiles = {}
    for ty in range(ys.min() // 256, ys.max() // 256 + 1):
        for tx in range(xs.min() // 256, xs.max() // 256 + 1):
            px, py = np.meshgrid(tx * 256 + np.arange(256) + 0.5, ty * 256 + np.arange(256) + 0.5)
            lo, la = lonlat(zoom, px, py)
            e, n = transform("EPSG:4326", crs, lo.ravel(), la.ravel())
            c = np.floor((np.array(e) - tr[2]) / tr[0]).astype(int)
            r = np.floor((np.array(n) - tr[5]) / tr[4]).astype(int)
            ok = (c >= 0) & (r >= 0) & (c < SIZE) & (r < SIZE)
            v = np.full(256 * 256, NODATA, "u1")
            v[ok] = code[r[ok], c[ok]]
            if (v != NODATA).any():
                w = np.zeros(256 * 256, "f4")
                w[ok] = inner[r[ok] // 10, c[ok] // 10]
                w[v == NODATA] = 0
                tiles[tx, ty] = v.reshape(256, 256), w.reshape(256, 256)
    return tiles


def blend(a, b):
    """Average two depths by weight. Where only one sees a bottom or land, take
    the one further from its image's edge."""
    (va, wa), (vb, wb) = a, b
    depths = (va < SHORE) & (vb < SHORE)
    v = np.where(wa >= wb, va, vb)
    mean = (va * wa + vb * wb) / np.maximum(wa + wb, 1e-6)
    v = np.where(depths & (wa + wb > 0), np.floor(mean), v).astype("u1")
    return v, np.where(depths, wa + wb, np.maximum(wa, wb))


def rock_tiles(grids, zoom):
    """Map tiles that are 0 on rocks and 1 on the rest of what was looked at."""
    tiles = {}
    marked = [(np.where(code == NODATA, NODATA, ~rock).astype("u1"), tr, crs) for code, tr, crs, rock in grids]
    with ProcessPoolExecutor(6) as ex:
        for got in ex.map(to_tiles, marked, [zoom] * len(marked)):
            for k, (v, w) in got.items():
                if k in tiles:
                    v0, w0 = tiles[k]
                    v, w = np.where(w0 >= w, v0, v), np.maximum(w0, w)
                tiles[k] = v, w
    return {k: v for k, (v, _) in tiles.items() if (v == 0).any()}


def far_from_soundings(lat, lon):
    """A test for map pixels more than FAR_M from any sounding."""
    ref, k = np.radians(24.0), 111320.0
    pts = np.unique(np.round(np.c_[lat * k, lon * k * np.cos(ref)] / 500), axis=0) * 500
    tree = cKDTree(pts)

    def far(z, tx, ty):
        g = np.arange(8, 256, 16)
        px, py = np.meshgrid(tx * 256 + g, ty * 256 + g)
        lo, la = lonlat(z, px.ravel(), py.ravel())
        d = tree.query(np.c_[la * k, lo * k * np.cos(ref)])[0].reshape(16, 16)
        return np.kron(d > FAR_M, np.ones((16, 16), bool))
    return far


def estimate_region(name, paths, p, charted):
    """Depth codes for a region's tiles, its soundings' depths at low water, and
    how the fit scored on places it wasn't shown."""
    print(f"--- {name}: {len(p)} soundings, {len(paths)} tiles", flush=True)
    report = {"name": name, "tiles": len(paths), "soundings": len(p)}
    fitted = tide(p)
    report["tide_corrected"] = fitted is not None
    depth = p[:, 3].copy()
    if fitted:
        depth -= tide_basis(p[:, 2] + 0.5) @ fitted[0] + fitted[1]
    else:
        print("too few hours at anchor to work out the tide, so depths aren't corrected for it", flush=True)

    with ThreadPoolExecutor(4) as ex:
        boats = dict(zip(paths, ex.map(lambda f: sounded_cells(f, p[:, 0], p[:, 1], depth), paths)))
        charts = dict(zip(paths, ex.map(lambda f: sounded_cells(f, *charted.T), paths)))
    cells = {f: [np.concatenate(v) for v in zip(boats[f], charts[f])] for f in paths}
    if len(charted):
        report["chart_soundings"] = sum(len(charts[f][1]) for f in paths)
        print(f"{report['chart_soundings']} spots from detailed charts", flush=True)
    paths = sorted(paths, key=lambda f: -len(cells[f][1]))
    known = [f for f in paths if len(cells[f][1]) >= MIN_CELLS]
    if not known:
        raise SystemExit(f"{name}: too few soundings in water the satellite can see the bottom of; "
                         f"one tile needs at least {MIN_CELLS} spots, and the most has {len(cells[paths[0]][1]) if paths else 0}")

    # Scored on the boats' soundings alone. A chart gives the shallowest depth
    # around, and not to the pixel.
    def at_boats(guess):
        return np.concatenate([guess(f)[:len(boats[f][1])] for f in known])
    y = at_boats(lambda f: cells[f][1])
    guess = at_boats(lambda f: held_out(*cells[f]))
    margin = report["margin_m"] = round(safe_margin(y, guess), 1)
    print(f"taking off {margin} m", flush=True)
    report["near_soundings"] = score("In 5 km squares it wasn't shown:", y, guess, margin)

    def pooled(leave_out=None):
        rng, xs, ys = np.random.default_rng(0), [], []
        for f in known:
            if f != leave_out:
                x, d = cells[f][:2]
                i = rng.permutation(np.nonzero(d < MAX_FIT_M)[0])[:3000]
                xs.append(x[i])
                ys.append(d[i])
        return fit(np.vstack(xs), np.concatenate(ys))

    if len(known) > 1:
        report["unvisited"] = score("In whole tiles it wasn't shown:", y, at_boats(
            lambda f: pooled(f).predict(cells[f][0][:, :3] - 6)), margin)
    general, grids, waiting = pooled(), [], paths
    while waiting:
        later = []
        for f in waiting:
            got = estimate(f, cells[f], grids, margin)
            if got:
                grids.append(got)
            else:
                later.append(f)
        if len(later) == len(waiting):  # no neighbour can help any of them
            f = later.pop(0)
            grids.append(estimate(f, cells[f], grids, margin, general))
        waiting = later
    return grids, depth, report


def extent(paths):
    """west, south, east, north of some image files."""
    lon, lat = [], []
    for f in paths:
        z = np.load(f)
        tr = z["tr"]
        x, y = transform(str(z["crs"]), "EPSG:4326", *zip(*[
            (tr[2] + i * tr[0], tr[5] + j * tr[4]) for i in (0, SIZE) for j in (0, SIZE)]))
        lon += x
        lat += y
    return min(lon), min(lat), max(lon), max(lat)


def build(job):
    out, regions, zoom = Path(job["out"]), job["regions"], job.get("zoom", 14)
    images_of = fetch_all(regions, Path(job["images"]), job["years"], job.get("images_newer_than", 0))
    p = read_soundings(job["boats"])
    print(f"{len(p)} soundings from {len(job['boats'])} boats", flush=True)
    charted = read_charted(job.get("charted"))  # only near regions that ask for them
    grids, kept, reports, boxes, used = [], [], [], [], np.zeros(len(p), bool)
    for region, paths in zip(regions, images_of):
        if not paths:
            raise SystemExit(f"{region['name']}: no satellite images")
        w, s, e, n = extent(paths)
        boxes.append([w, s, e, n])
        here = ~used & (p[:, 0] >= s) & (p[:, 0] <= n) & (p[:, 1] >= w) & (p[:, 1] <= e)
        used |= here
        got, depth, report = estimate_region(region["name"], paths, p[here], charted[region.get("chart_soundings", False) &
            (charted[:, 0] >= s) & (charted[:, 0] <= n) & (charted[:, 1] >= w) & (charted[:, 1] <= e)])
        grids += got
        kept.append(np.c_[p[here, :2], depth])
        reports.append(report)
    lat, lon, depth = np.vstack(kept).T

    # A box around regions far apart would take in whole countries between them.
    shores = [fetch_shore(Path(job["images"]) / f"shore{i or ''}.json", extent(paths)) for i, paths in enumerate(images_of)]
    shore = {k: [v for s in shores if s for v in s[k]] for k in ("land", "docks", "rocks")}
    if any(shores):
        shore_tiles(shore, out / "shore")
        with ProcessPoolExecutor(6) as ex:
            fitted = ex.map(fit_shore, *zip(*[g[:3] for g in grids]), [shore] * len(grids))
            grids = [(code, *g[1:]) for code, g in zip(fitted, grids)]

    tiles = {}
    with ProcessPoolExecutor(6) as ex:
        for got in ex.map(to_tiles, grids, [zoom] * len(grids)):
            for k, v in got.items():
                tiles[k] = v if k not in tiles else blend(tiles[k], v)
    tiles = {k: v for k, (v, _) in tiles.items()}
    write_pyramid(rock_tiles(grids, zoom), out / "rocks", zoom, 0)
    write_pyramid(measured_tiles(lat, lon, depth, tiles, zoom), out / "measured", zoom, 0)
    # One zoom out, the second shallowest of four pixels.
    write_pyramid({k: v for k, v in tiles.items() if (v <= LAND).any()}, out, zoom, 1, far_from_soundings(lat, lon))
    (out / "report.json").write_text(json.dumps({"regions": reports}, indent=1) + "\n")
    (out / "regions.json").write_text(json.dumps(boxes) + "\n")
    (out / "VERSION").write_text(json.dumps({"soundings": len(lat), "made": str(np.datetime64("now"))}) + "\n")


if __name__ == "__main__":
    multiprocessing.set_start_method("spawn")
    build(json.loads(Path(sys.argv[1]).read_text()))

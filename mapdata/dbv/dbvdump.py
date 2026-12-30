#!/usr/bin/env python3
"""Print what a MapMedia .dbv chart shows on the tile covering a position.

    python3 dbvdump.py chart.dbv LAT LON

A teaching version of dbv.go. README.md explains the format.
"""
import math
import sqlite3
import struct
import sys
import zlib

E = 0.0818191908426215  # WGS84 eccentricity


class Cursor:
    def __init__(self, data):
        self.data, self.at = data, 0

    def take(self, fmt):
        values = struct.unpack_from("<" + fmt, self.data, self.at)
        self.at += struct.calcsize("<" + fmt)
        return values[0] if len(values) == 1 else values

    def text(self):
        n = self.take("B")
        self.at += n
        return self.data[self.at - n:self.at].decode("latin-1")


def tile_of(lat, lon, level):
    """Row, column of the tile covering a position."""
    phi, n = math.radians(lat), 2 ** level
    northing = math.asinh(math.tan(phi)) - E * math.atanh(E * math.sin(phi))
    return int((northing / math.pi + 1) / 2 * n), int((lon + 180) / 360 * n)


def position(row, col, level, x, y):
    """Latitude, longitude of a point in a tile."""
    n = 2 ** level
    northing = math.pi * (2 * (row + y / 65535) / n - 1)
    phi = math.atan(math.sinh(northing))
    for _ in range(6):
        phi = math.atan(math.sinh(northing + E * math.atanh(E * math.sin(phi))))
    return math.degrees(phi), (col + x / 65535) / n * 360 - 180


def read_tile(blob):
    c = Cursor(zlib.decompress(blob[4:]))
    c.at += 5
    count = c.take("I")
    pool = list(struct.iter_unpack("<HH", c.data[c.at:c.at + 2 * count]))
    c.at += 2 * count

    areas, lines, marks, labels, depths = [], [], [], [], []
    for style in (6, 6, 7):
        for _ in range(c.take("H")):
            for _ in range(c.take("H")):
                obj, n = c.take("qH")
                cuts = [c.take("H") // 2 for _ in range(n)]
                areas.append((obj, [pool[a:b] for a, b in zip(cuts, cuts[1:])]))
            c.at += style
    for style in (6, 7, 8):
        for _ in range(c.take("H")):
            for _ in range(c.take("H")):
                obj, n = c.take("qH")
                for _ in range(n):
                    lines.append((obj, [c.take("HH") for _ in range(c.take("H"))]))
            c.at += style

    for _ in range(c.take("H")):
        obj, x, y = c.take("q9xHHx")
        marks.append((obj, x, y))
    for style in (8, 9):
        for _ in range(c.take("I")):
            x, y, obj = c.take("HHxq%dx" % style)
            marks.append((obj, x, y))
    c.at += 3
    for _ in range(c.take("B")):
        x, y, obj, n = c.take("HHxq6xB")
        labels.append((c.data[c.at:c.at + n].decode("utf-16-le"), x, y))
        c.at += n + 7
    for _ in range(c.take("I")):
        x, y, obj, metres = c.take("HHxq5xH")
        depths.append((obj, metres, x, y))
    assert not c.data[c.at:].strip(b"\0"), "unread data at the end of the tile"
    return areas, lines, marks, labels, depths


def read_object(db, obj):
    """Class and attributes of an object, or None if the file has no such object."""
    row = db.execute("SELECT FEATURE FROM S57_OBJECTS WHERE OBJ_ID = ?", (obj,)).fetchone()
    if not row:
        return None
    c = Cursor(row[0])
    name = c.text()
    present, _ = c.take("Qq")
    attrs = {}
    fields = db.execute("SELECT COLUMN_NAME, TYPE FROM BRUT_S52_FIELDS WHERE OBJ_CLASS = ?"
                        " ORDER BY COLUMN_NAME", (name,))
    for bit, (field, kind) in enumerate(fields):
        if present >> bit & 1:
            attrs[field] = c.text() if kind == "System.String" else c.take(
                "d" if kind == "System.Double" else "i")
    return name, attrs


def main():
    path, lat, lon = sys.argv[1], float(sys.argv[2]), float(sys.argv[3])
    db = sqlite3.connect(path)
    level = db.execute("SELECT max(l) FROM MX_RCL").fetchone()[0]
    row, col = tile_of(lat, lon, level)
    found = db.execute("SELECT Datablob FROM MX_RCL WHERE r = ? AND c = ? AND l = ?",
                       (row, col, level)).fetchone()
    if not found:
        sys.exit("no tile there")
    areas, lines, marks, labels, depths = read_tile(found[0])

    print(f"tile: level {level}, row {row}, column {col}")
    for obj, strips in areas:
        print("area ", *read_object(db, obj), f"{sum(len(s) - 2 for s in strips)} triangles")
    for obj, points in lines:
        print("line ", *read_object(db, obj), f"{len(points)} points")

    def where(x, y):
        return "%.4f, %.4f" % position(row, col, level, x, y)
    for obj, x, y in marks:
        print("mark ", *read_object(db, obj), "at", where(x, y))
    for text, x, y in labels:
        print("label", repr(text), "at", where(x, y))
    for obj, metres, x, y in depths:
        if read_object(db, obj) is None:
            print("depth", metres, "m at", where(x, y))


if __name__ == "__main__":
    main()

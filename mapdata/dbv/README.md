# Reading a `.dbv` chart

How to parse a MapMedia `.dbv` vector chart. There is no public description of
the format. This one was worked out from a single file, a 2010 world overview, by
decoding tiles until every byte of every tile was accounted for. All 87,357 tiles
in that file follow it. Other `.dbv` files may use sections this one leaves empty,
which is why the reader reports an error on anything it doesn't recognise.

The Go reader is [`dbv.go`](dbv.go). This page explains what it does, with a small
Python version at the end to experiment with.

## 1. It is a SQLite database

Any SQLite tool opens it. It isn't encrypted. Three tables matter:

| table | holds |
|---|---|
| `MX_RCL` | the map, cut into tiles: `r` row, `c` column, `l` zoom level, `Datablob` |
| `S57_OBJECTS` | what each object is: `OBJ_ID`, and `FEATURE` with its class and attributes |
| `BRUT_S52_FIELDS` | the attribute names and types of each class |

Tiles hold shapes and object ids. To learn that a line is a 200 m contour, look its
id up in `S57_OBJECTS`.

## 2. Where a tile is

Level `l` splits the world into 2^l by 2^l tiles. Columns count east from 180° W.
**Rows count north from the bottom**, the opposite of web maps.

The grid is Mercator on the WGS84 ellipsoid (EPSG:3395), not the sphere that web
maps use (EPSG:3857). Mixing them up looks right until you check a latitude:
Nassau lands 16 km too far south.

Inside a tile, a position is two unsigned 16-bit numbers from 0 to 65535, east from
the west edge and north from the south edge.

## 3. Unpacking a tile

`Datablob` is a 4-byte size followed by zlib data. Everything inside is
little-endian. Unused space at the end is zeros.

| part | layout |
|---|---|
| header | 1 byte, always 3 here, then 4 bytes, probably a checksum |
| corner points | `u32` count of numbers, then that many `u16`, as x, y pairs |
| pattern-filled areas | area section, 6-byte style |
| plain-filled areas | area section, 6-byte style |
| depth areas | area section, 7-byte style |
| symbolised, plain and dashed lines | three line sections, with 6, 7 and 8-byte styles |
| light sectors | `u16` count, then 22 bytes each: id, 9 style bytes, position |
| symbols | `u32` count, then 21 bytes each: position, id, 8 style bytes |
| rotated symbols | `u32` count, then 22 bytes each: position, id, 9 style bytes |
| unknown | 3 zero bytes |
| labels | `u8` count, then: position, id, 6 style bytes, `u8` length in bytes, UTF-16 text, 7 style bytes |
| depth numbers | `u32` count, then 20 bytes each: position, id, 5 style bytes, `u16` metres |

An id is 8 bytes. In the last five parts a position is 5 bytes: x, y and one more
byte that is probably extra precision and can be ignored.

An **area section** is a `u16` count of groups. A group is a `u16` count of objects,
the objects, then one style for all of them. An object is its id, a `u16` count, and
that many `u16` offsets into the corner points. Each neighbouring pair of offsets
marks out one triangle strip. Offsets count numbers, not points, so halve them.

A **line section** has the same groups. Its objects are the id, a `u16` count of
lines, and for each line a `u16` count of points followed by the points.

## 4. What an object is

`FEATURE` is a length byte and the class name (`DEPCNT`, `WRECKS`, …), then 8 bytes
of flags, the id again, and the attribute values.

Sort that class's rows in `BRUT_S52_FIELDS` by name. Bit 0 of the flags says whether
the first attribute is present, bit 1 the second, and so on. The values follow in the
same order, with nothing stored for absent ones: `System.Double` is 8 bytes,
`System.Int32` is 4, and `System.String` is a length byte and the text. The classes
and attributes are the standard S-57 ones, so any S-57 reference explains them.

## 5. Things that will catch you out

- **Soundings have no object.** A depth number whose id isn't in `S57_OBJECTS` is a
  sounding. Otherwise it is the printed label of that contour or obstruction.
- **Take depths from the object, not the style.** The last two style bytes of a depth
  area look like a depth range but aren't one: banks of 5 m sit inside areas marked
  50. The real range is in the object's `DRVAL1` and `DRVAL2`.
- **The shelf is one depth area, 0 to 200 m.** Nothing in this file separates a 2 m
  bank from 150 m of water except the soundings.
- **Areas are triangles, cut at tile edges.** To get an outline back, drop every edge
  that two triangles share. [`geom.go`](geom.go) does that. Don't draw the result's
  edge, or you draw the tile grid.
- A few all-ice tiles have offsets that are one too high. Halving them hides it.

## 6. Try it

This needs only Python. It prints what is on the tile that covers a position:

```
python3 dbvdump.py chart.dbv 25.06 -77.34
```

See [`dbvdump.py`](dbvdump.py).

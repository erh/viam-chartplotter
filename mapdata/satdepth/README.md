# Satellite depth estimate

Shades shallow water from Sentinel-2 images, for places like the Bahamas where
NOAA only has overview charts. The images show relative depth in clear water, and
a boat's own soundings turn that into feet.

**This is an estimate, not a survey, and not for navigation.** It can't see
rocks, coral heads or anything narrower than about 20 m. Dark grass can read
too deep. It can't see the bottom past about 10 m, and leaves those areas to the
chart underneath.

On the chart it:

- paints over overview charts (coarser than 1:500,000) and under every more
  detailed one, so NOAA wins wherever it has detail;
- shows nothing deeper than the overview chart does, when it's more than 10 km
  from any sounding;
- keeps the overview's small islands and drying patches where it sees none;
- is marked with a dot pattern, and with `~` in front of depths in feet;
- is never used for auto-routing.

Where the boats have been, their own measured depths replace the estimate. Those
have no dots, and black numbers with no `~`. They are what the sounder read,
corrected for the transducer and tide, and only true along the track itself.

## Making one

```
pip install numpy scipy scikit-learn rasterio pillow
./satdepth.py images 18RTN --work work --years 2025 2026   # once per Sentinel-2 tile
./satdepth.py tide boat1.csv.gz --out tide.json
./satdepth.py build boat1.csv.gz@1.52 boat2.csv.gz@0.9 --work work --tide tide.json --out satdepth
```

Tiles the boats hardly visited borrow depths from finished tiles they overlap, or
use the fit to every sounded tile when they share no shallow water with one.
Those are less certain.

`build` prints how far off it is in 5 km squares it wasn't shown, and in whole
tiles it wasn't shown, which is the worst case for places no boat has been.

Soundings are gzipped CSV with a header and these columns, already cleaned of
false readings:

| column | meaning |
|---|---|
| lat, lon | degrees |
| hour | whole hours since any fixed UTC time, the same for every file |
| depth | metres below the transducer |
| n | readings behind the row |

The number after `@` is how far that boat's transducer is below the waterline, in
metres. To add a boat, add its file and build again.

Soundings show where a boat has been, so don't commit them.

Then set `estimated_depth_dir` on a chartplotter that has `mongo_uri`, or pass
`-estimated-depth-dir` to `cmd/tileserver`. The images are Copernicus Sentinel
data, free to use with that credit.

# Satellite depth estimate

Shades shallow water from Sentinel-2 images, for places like the Bahamas where
NOAA only has overview charts. The images show relative depth in clear water, and
a boat's own soundings turn that into feet.

**This is an estimate, not a survey, and not for navigation.** It can't see
single rocks, coral heads or anything narrower than about 20 m. Dark grass can read
too deep. It can't see the bottom past about 10 m, and leaves those areas to the
chart underneath.

On the chart it:

- paints over overview charts (1:350,000 or coarser) and under every more
  detailed one, so NOAA wins wherever it has detail;
- shows nothing deeper than the overview chart does, when it's more than 2 km
  from any sounding;
- keeps the overview's small islands and drying patches where it sees none;
- uses OpenStreetMap's finer shoreline in sheltered water, such as a marina, where
  the images take docks and boats for land. That water has no known depth, so it's
  painted as the shallowest;
- is marked with a dot pattern, and with `~` in front of depths in feet;
- tints patches in up to 6 m that look like rock or reef brown, with the
  chart's `+` for a rock, and writes no estimated depth on them;
- is never used for auto-routing.

Rock and reef show as patches much darker in blue light than the bottom around
them, but no darker in red. Dense grass can look the same, so some of the marks
are grass. Smaller or deeper rocks aren't marked, so **no mark doesn't mean no
rocks**.

Where the boats have been, their own measured depths replace the estimate. Those
have no dots, and black numbers with no `~`. They are what the sounder read,
corrected for the transducer and tide, and only true along the track itself.

## Making one

Configure a [`depthsync`](../../README.md#depthsync) component. It fetches each
boat's soundings (`soundings.go`), then runs `satdepth.py` with a job file and
puts the result in place if it's accurate enough (`builder.go`).

To run the script by hand, `pip install -r requirements.txt` and give it a job:

```json
{
  "images": "images", "out": "satdepth", "years": [2025, 2026],
  "regions": [{"name": "bahamas"}],
  "boats": [{"dir": "soundings/my-boat", "transducer_m": 1.52}]
}
```

Tiles the boats hardly visited borrow depths from finished tiles they overlap, or
use the fit to every sounded tile when they share no shallow water with one.
Those are less certain.

It prints how far off it is in 5 km squares it wasn't shown, and in whole tiles
it wasn't shown, which is the worst case for places no boat has been. The same
numbers go in `report.json`.

A boat's `dir` has any number of gzipped CSV files with a header and these
columns, already cleaned of false readings:

| column | meaning |
|---|---|
| lat, lon | degrees |
| hour | whole hours since any fixed UTC time, the same for every file |
| depth | metres below the transducer |
| n | readings behind the row |

Soundings show where a boat has been, so don't commit them.

Point `estimated_depth_dir` on a chartplotter that has `mongo_uri`, or
`-estimated-depth-dir` on `cmd/tileserver`, at the result. The images are
Copernicus Sentinel data, free to use with that credit.

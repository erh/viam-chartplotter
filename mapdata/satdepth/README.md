# Satellite depth estimate

Shades shallow water from Sentinel-2 images, for places like the Bahamas where
NOAA only has overview charts. The images show relative depth in clear water, and
a boat's own soundings turn that into feet.

**This is an estimate, not a survey, and not for navigation.** It can't see
single rocks, coral heads or anything narrower than about 10 m. Dark grass can read
too deep. It can't see the bottom past about 10 m, and leaves those areas to the
chart underneath.

On the chart it:

- paints over overview charts (1:350,000 or coarser) and under every more
  detailed one, so NOAA wins wherever it has detail;
- shows nothing deeper than the overview chart does, when it's more than 2 km
  from any sounding;
- keeps the overview's small islands and drying patches where it sees none;
- takes the shoreline, docks, breakwaters and charted rocks from OpenStreetMap,
  since the images take docks and boats for land. False land in a marina gets the
  shallowest depth beside it, or no depth and the shallowest color where there is
  none near;
- smooths the depths and draws contour lines, every 2 ft up to 20 ft from zoom 15.
  Where the bottom is so steep that they'd run together, only 18, 30 and 60 ft are
  drawn, as on NOAA's charts. The errors are about a foot, so don't read more into
  a line than that;
- leaves water white where neither it nor a chart has a depth, over the area its
  images cover (`regions.json`). White there means no data, or too deep to see;
- puts `~` in front of depths in feet, and `<1` where it reads under a foot;
- tints patches in up to 3.5 m that look like rock or reef brown, with the
  chart's `+` for a rock, and writes no estimated depth on them;
- is never used for auto-routing.

Rock and reef show as patches much darker in blue light than the bottom around
them, but no darker in red. Dense grass can look the same, so some of the marks
are grass. In deeper channels nearly all of them would be, so none are marked
there. Smaller rocks aren't marked either, so **no mark doesn't mean no rocks**.

Where the boats have been, their own measured depths replace the estimate. Those
have black numbers with no `~`. They are what the sounder read,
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

`"charted": "charted.csv"` in the job adds soundings from detailed charts, as
`lat,lon,depth` with depths from the chart's datum, to regions with
`"chart_soundings": true`. `depthsync` makes that file from its `mongo_uri`. They only calibrate the images: they aren't drawn as
measured depths, and the errors in the report are at the boats' soundings alone.

Every estimate has a margin taken off, to err shallow. It is 0.3 m, or more where
that would leave over 5% of the boats' soundings in 0-3, 3-5 or 5-8 m more than
1 m shallower than the map says. `report.json` has it as `margin_m`.

Soundings show where a boat has been, so don't commit them.

Point `estimated_depth_dir` on a chartplotter that has `mongo_uri`, or
`-estimated-depth-dir` on `cmd/tileserver`, at the result. The images are
Copernicus Sentinel data, free to use with that credit. The shoreline is ©
OpenStreetMap contributors, under the ODbL. It comes from the public Overpass
server, at most once every 25 days for each region, and is kept in `images/`. If
it can't be fetched the last copy is used, or none, and then land is what the
images show.

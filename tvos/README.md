# ChartplotterTV

Native SwiftUI Apple TV thin client for the chartplotter (see
../TVOS_PLAN.md). Talks to the Go module's LAN display API for boat
data and cameras; chart tiles come from the hosted checkmate tile
server (https://nycmaps.checkmatemaps.com/).

## Run

Open `ChartplotterTV.xcodeproj` in Xcode, pick an Apple TV simulator
(or a real Apple TV — set your signing team first), Run. Or from the
command line:

```sh
xcodebuild -project ChartplotterTV.xcodeproj -scheme ChartplotterTV \
  -destination 'generic/platform=tvOS Simulator' build
```

On launch the app browses Bonjour for `_viam-chartplotter._tcp` and
lists every chartplotter it finds (a machine can advertise several —
the module suffixes the resource name onto the hostname to keep
instance names unique). The remembered boat reconnects automatically
as soon as it's seen online; with nothing remembered and exactly one
boat on the network, it connects by itself after a ~2 s grace period
(long enough for a second boat to show up and turn it into a choice).
A remembered boat that's offline shows a hint and waits — it never
silently falls through to a different boat. Manual `host:port` entry
is the fallback: the app connects only once a chartplotter answers there,
and also tries the same host on ports 8888 and 8880, so a missing or wrong
port still finds it. The last three typed addresses that connected are offered as buttons.
Manual choices are re-probed on launch rather than
blindly trusted. Menu (Esc in the simulator) opens the options
dialog — Zoom, Switch boat, display mode, Quit app — which is also the only
focus-reachable path to those actions, since the chart map consumes
every directional press for panning. Going back to the chooser is
deliberate: it then waits for a pick instead of auto-connecting.

## Cameras or chart

Stationary, the cameras fill the screen with the chart beside them; under
way, the chart fills it with camera thumbnails. It goes by the median SOG,
since GPS speed jumps around at anchor: under way at 1 kn or more over
10 s, stationary under 0.5 kn over 30 s. Play/Pause overrides that until
the next change; a chart opened on a stopped boat goes back to the cameras
after 5 minutes untouched.

Cameras are fetched as stills, up to 10 a second (4 for thumbnails). Each
camera waits for one frame to finish before asking for the next, so a slow
link or boat computer lowers the rate on its own. Cameras behind a full-screen one pause.

## Zoom

The chart picks its zoom from the boat's speed. Zoom in the options dialog
moves it closer or wider with up and down; the change is kept on top of the
automatic zoom until Automatic zoom, or a relaunch.

## Layout

- `ChartplotterClient.swift` — polls /api/state (1s), /api/anchor (2s),
  /api/route (5s)
- `ServerDiscovery.swift` — Bonjour browse + service → URL resolution
- `ChartView.swift` — MKMapView + checkmate tiles over OpenStreetMap, boat marker,
  route line, speed-adjusted auto-zoom (web app's formula)
- `ContentView.swift` — connect flow + chart screen with data panels

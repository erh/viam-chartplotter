package render

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"slices"
	"sort"
	"strconv"
	"strings"
	"sync"
	"sync/atomic"
	"time"

	"github.com/fogleman/gg"
	"golang.org/x/image/font/basicfont"

	"github.com/beetlebugorg/s57/pkg/s57"
	"go.viam.com/rdk/logging"
)

// Estimated depth comes from satellite images calibrated with a boat's own
// soundings. It is a pyramid of 256x256 8-bit gray PNGs, {z}/{x}/{y}.png in
// ordinary XYZ tiles. Each pixel is the depth at low water in decimetres, or one
// of the codes below. A VERSION file names the build, so a new one gets its own
// tile cache. See mapdata/satdepth/README.md for how to build it.
//
// A measured/ directory inside it holds the boats' own soundings as a second
// pyramid. Those replace the estimate along the tracks.
//
// A rocks/ directory is a third, with 0 where the bottom looks like rock or reef.
//
// A regions.json holds the [west, south, east, north] boxes it covers. Their water
// is deep unless the estimate or a chart says otherwise.
//
// A shore/ directory holds OpenStreetMap's shoreline, as {z}/{x}/{y}.json.
//
// It is an estimate, not a survey. It only paints over overview charts, any more
// detailed chart covers it, its depths are marked with "~", and nothing but the
// renderer reads it: auto-routing does not.
const (
	estDepthMaxDM  = 200 // 20 m or more, for a measured depth
	estDepthFar    = 101 // from here up, an estimate more than 2 km from any sounding
	estDepthLand   = 253
	estDepthNoData = 255 // 254 is where the bottom can't be seen; for 251 and 252 see estimated_shore.go

	// estDepthRulesVersion goes up when tiles drawn from the same build change.
	estDepthRulesVersion = 3

	// estDepthOverviewScale is the compilation scale from which the estimate
	// paints over a chart. NOAA's 1:350,000 cells show the whole bank west of
	// Andros as one flat area; its next more detailed ones are about 1:80,000.
	estDepthOverviewScale = 350000

	estDepthMaxNativeZoom = 20
	estDepthLabelMinZoom  = 13
	estDepthRocksMinZoom  = 11

	// Overview charts here can be off by several hundred metres, so a charted
	// shoal counts as seen if the estimate has one this close.
	estDepthShoalSearchDeg = 0.007
	estDepthShoalMaxDeg    = 0.3 // bigger ones are islands and banks, always seen
	estDepthShoalShare     = 0.2 // of the charted area, that the estimate must show
	estDepthShoalZoom      = 12
	estDepthShoalDM        = 3 // drying, or nearly
)

type estimatedDepth struct {
	depthPyramid
	measured *depthPyramid // the boats' own soundings, in the same format; may be nil
	rocks    *depthPyramid // 0 where the bottom looks like rock; may be nil
	shore    *depthPyramid // OpenStreetMap's shoreline; may be nil
	regions  [][4]float64
	version  string
	missed   sync.Map // feature id -> bool, see estimateMisses
}

type depthPyramid struct {
	dir     string
	maxZoom int
}

func openDepthPyramid(dir string) (*depthPyramid, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("estimated depth: %w", err)
	}
	d := &depthPyramid{dir: dir, maxZoom: -1}
	for _, e := range entries {
		if z, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() && z >= 0 && z <= estDepthMaxNativeZoom {
			d.maxZoom = max(d.maxZoom, z)
		}
	}
	if d.maxZoom < 0 {
		return nil, fmt.Errorf("estimated depth: no zoom directories in %q", dir)
	}
	return d, nil
}

func openEstimatedDepth(dir string) (*estimatedDepth, error) {
	version, err := estimatedDepthVersion(dir)
	if err != nil {
		return nil, err
	}
	p, err := openDepthPyramid(dir)
	if err != nil {
		return nil, err
	}
	d := &estimatedDepth{depthPyramid: *p, version: version}
	// Builds from before there was one don't have it.
	if raw, err := os.ReadFile(filepath.Join(dir, "regions.json")); err == nil {
		if err := json.Unmarshal(raw, &d.regions); err != nil {
			return nil, fmt.Errorf("estimated depth regions: %w", err)
		}
	}
	if m := filepath.Join(dir, "measured"); dirExists(m) {
		if d.measured, err = openDepthPyramid(m); err != nil {
			return nil, err
		}
	}
	if m := filepath.Join(dir, "rocks"); dirExists(m) {
		if d.rocks, err = openDepthPyramid(m); err != nil {
			return nil, err
		}
	}
	if m := filepath.Join(dir, "shore"); dirExists(m) {
		if d.shore, err = openDepthPyramid(m); err != nil {
			return nil, err
		}
	}
	return d, nil
}

func estimatedDepthVersion(dir string) (string, error) {
	v, err := os.ReadFile(filepath.Join(dir, "VERSION"))
	if err != nil {
		return "", fmt.Errorf("estimated depth: %w", err)
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(string(v))))
	return hex.EncodeToString(sum[:4]), nil
}

func dirExists(dir string) bool {
	st, err := os.Stat(dir)
	return err == nil && st.IsDir()
}

// estimatedDepthSource is a pyramid that can be replaced while tiles are served:
// depthsync points its "current" link at each new build.
type estimatedDepthSource struct {
	dir     string
	logger  logging.Logger
	loaded  atomic.Pointer[estimatedDepth]
	checked atomic.Int64 // unix nanoseconds
}

const estDepthCheckEvery = time.Minute

// current returns the pyramid to draw, or nil if there is none.
func (s *estimatedDepthSource) current() *estimatedDepth {
	if s.dir == "" {
		return nil
	}
	now, last := time.Now().UnixNano(), s.checked.Load()
	if now-last > int64(estDepthCheckEvery) && s.checked.CompareAndSwap(last, now) {
		if err := s.reload(); err != nil && s.logger != nil {
			s.logger.Debugf("keeping the loaded estimated depth: %v", err)
		}
	}
	return s.loaded.Load()
}

func (s *estimatedDepthSource) reload() error {
	// Follow the link once, so one pyramid's tiles all come from one build.
	dir, err := filepath.EvalSymlinks(s.dir)
	if err != nil {
		return fmt.Errorf("estimated depth: %w", err)
	}
	old := s.loaded.Load()
	if old != nil {
		if v, err := estimatedDepthVersion(dir); err != nil || (v == old.version && dir == old.dir) {
			return err
		}
	}
	d, err := openEstimatedDepth(dir)
	if err != nil {
		return err
	}
	s.loaded.Store(d)
	if s.logger != nil && old != nil {
		s.logger.Infof("estimated depth: now drawing %s", dir)
	}
	return nil
}

// SetEstimatedDepthDir attaches a pyramid of estimated depths. Call it before
// serving tiles. The directory is checked for a new build every minute, so one
// that doesn't exist yet returns an error but starts being drawn once it does.
func (r *ENCRenderer) SetEstimatedDepthDir(dir string) error {
	r.estDepth.dir, r.estDepth.logger = dir, r.logger
	r.estDepth.checked.Store(time.Now().UnixNano())
	return r.estDepth.reload()
}

// tile returns the depth codes for a tile, or nil where there are none. Past the
// native zoom it enlarges the ancestor tile.
func (d *depthPyramid) tile(z, x, y int) (*image.Gray, error) {
	shift := max(z-d.maxZoom, 0)
	f, err := os.Open(filepath.Join(d.dir, strconv.Itoa(z-shift), strconv.Itoa(x>>shift), strconv.Itoa(y>>shift)+".png"))
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	img, err := png.Decode(f)
	if err != nil {
		return nil, fmt.Errorf("estimated depth %s: %w", f.Name(), err)
	}
	src, ok := img.(*image.Gray)
	if !ok || src.Rect != image.Rect(0, 0, 256, 256) {
		return nil, fmt.Errorf("estimated depth %s: want a 256x256 8-bit gray PNG", f.Name())
	}
	if shift == 0 {
		return src, nil
	}
	if shift > 8 {
		return nil, nil
	}
	n := 1 << shift
	x0, y0 := (x&(n-1))*256/n, (y&(n-1))*256/n
	out := image.NewGray(image.Rect(0, 0, 256, 256))
	for py := range 256 {
		for px := range 256 {
			out.Pix[py*out.Stride+px] = src.Pix[(y0+py/n)*src.Stride+x0+px/n]
		}
	}
	return out, nil
}

// drawEstimatedSea paints the water of the estimate's regions as deep, for under
// the charts and the estimate. Without it the base map's blue water would show
// where there is neither, and look shallow beside a chart.
func (r *ENCRenderer) drawEstimatedSea(dc *gg.Context, project func(lon, lat float64) (float64, float64)) {
	d := r.estDepth.current()
	if d == nil {
		return
	}
	for _, b := range d.regions {
		x0, y0 := project(b[0], b[3])
		x1, y1 := project(b[2], b[1])
		if x0, y0, x1, y1 = max(x0, 0), max(y0, 0), min(x1, 256), min(y1, 256); x0 < x1 && y0 < y1 {
			dc.SetColor(s52DEPDW)
			dc.DrawRectangle(x0, y0, x1-x0, y1-y0)
			dc.Fill()
		}
	}
}

// drawEstimatedDepth paints the estimate and the shoreline for a tile's area pass.
func (r *ENCRenderer) drawEstimatedDepth(dc *gg.Context, z, x, y int, shore *shoreTile, limit []uint8, safeDepthM float64, transparentLand bool) {
	if f := r.depthField(z, x, y); f != nil {
		f.draw(dc, z, limit, safeDepthM, transparentLand)
	}
	if !transparentLand {
		shore.drawLand(dc)
	}
}

// drawRocks tints where the bottom looks like rock or reef brown, with the
// chart's "+" for a rock on it.
func drawRocks(dc *gg.Context, rocks *image.Gray) {
	if rocks == nil {
		return
	}
	const cell, arm, apart = 16, 3, 10
	tint := s52CHBRN
	var marks []image.Point
	for y0 := 0; y0 < 256; y0 += cell {
		for x0 := 0; x0 < 256; x0 += cell {
			// The rock nearest the middle of this square, so small ones get a mark.
			best, at := math.MaxInt, image.Point{}
			for py := y0; py < y0+cell; py++ {
				for px := x0; px < x0+cell; px++ {
					if depthCode(rocks, px, py) != 0 {
						continue
					}
					under := color.RGBAModel.Convert(dc.Image().At(px, py)).(color.RGBA)
					mix := func(a, b uint8) uint8 { return uint8((int(a)*3 + int(b)*2) / 5) }
					dc.SetColor(color.RGBA{mix(under.R, tint.R), mix(under.G, tint.G), mix(under.B, tint.B), 255})
					dc.SetPixel(px, py)
					dx, dy := px-x0-cell/2, py-y0-cell/2
					if d := dx*dx + dy*dy; d < best {
						best, at = d, image.Pt(min(max(px, arm), 255-arm), min(max(py, arm), 255-arm))
					}
				}
			}
			if best < math.MaxInt && !slices.ContainsFunc(marks, func(m image.Point) bool {
				return max(m.X-at.X, at.X-m.X) < apart && max(m.Y-at.Y, at.Y-m.Y) < apart
			}) {
				marks = append(marks, at)
			}
		}
	}
	dc.SetColor(s52CHBLK)
	for _, m := range marks {
		for i := -arm; i <= arm; i++ {
			dc.SetPixel(m.X+i, m.Y)
			dc.SetPixel(m.X, m.Y+i)
		}
	}
}

func estimatedDepthFill(depthM, safeDepthM float64) color.RGBA {
	safe := math.Max(safeDepthM, s52ShallowContourM)
	switch {
	case depthM < safe: // 0 too: the images show land where it dries, and this isn't that
		return s52DEPVS
	case depthM < 2*safe:
		return s52DEPMS
	case depthM < 4*safe:
		return s52DEPMD
	default:
		return s52DEPDW
	}
}

func depthCode(g *image.Gray, px, py int) uint8 {
	if g == nil {
		return estDepthNoData
	}
	return g.Pix[py*g.Stride+px]
}

func depthFeet(code uint8) int { return int(math.Floor(float64(code) / 10 * feetPerMetre)) }

// drawEstimatedSoundings writes depths in feet: black for one a boat measured,
// gray with "~" for the estimate. covered reports whether a more detailed chart
// owns the point. No estimate is written on rocks, as their tops can be shallower.
func drawEstimatedSoundings(dc *gg.Context, g, m, rocks *image.Gray, covered func(px, py float64) bool) {
	if g == nil && m == nil {
		return
	}
	dc.SetFontFace(basicfont.Face7x13)
	const step, half, edge = 64, 6, 10
	type number struct {
		x, y  int
		code  uint8
		text  string
		color color.Color
	}
	var measured, estimated []number
	for y0 := 0; y0 < 256; y0 += step {
		for x0 := 0; x0 < 256; x0 += step {
			// The shoalest measured depth in this square, where it was measured,
			// but clear of the tile's edge so the number isn't cut off.
			best, bx, by := uint8(estDepthNoData), 0, 0
			for py := max(y0, edge); py < min(y0+step, 256-edge); py++ {
				for px := max(x0, edge); px < min(x0+step, 256-edge); px++ {
					if v := depthCode(m, px, py); v < best {
						best, bx, by = v, px, py
					}
				}
			}
			if best < estDepthMaxDM && !covered(float64(bx), float64(by)) {
				measured = append(measured, number{bx, by, best, strconv.Itoa(depthFeet(best)), s52SNDG2})
				continue
			}
			// The shoalest estimate around the label, so it never hides a bar.
			cx, cy := x0+step/2, y0+step/2
			shoalest, land := uint8(estDepthNoData), false
			for py := cy - half; py <= cy+half; py++ {
				for px := cx - half; px <= cx+half; px++ {
					v := depthCode(g, px, py)
					if d, ok := estimateDM(v); ok {
						shoalest = min(shoalest, d)
					}
					land = land || v == estDepthLand || v == estDepthShoreLand || depthCode(rocks, px, py) == 0
				}
			}
			if !land && shoalest <= estDepthMaxDM && !covered(float64(cx), float64(cy)) {
				text := fmt.Sprintf("~%d", depthFeet(shoalest))
				if text == "~0" {
					text = "<1"
				}
				estimated = append(estimated, number{cx, cy, shoalest, text, s52SNDG1})
			}
		}
	}
	// Measured first, shoalest first, skipping any that would overlap.
	sort.SliceStable(measured, func(i, j int) bool { return measured[i].code < measured[j].code })
	var placed []number
	for _, n := range append(measured, estimated...) {
		if slices.ContainsFunc(placed, func(p number) bool { return max(p.x-n.x, n.x-p.x) < 28 && max(p.y-n.y, n.y-p.y) < 16 }) {
			continue
		}
		placed = append(placed, n)
		dc.SetColor(n.color)
		dc.DrawStringAnchored(n.text, float64(n.x), float64(n.y), 0.5, 0.5)
	}
}

// estimateReplacesCoast reports whether to leave out a feature's outline because
// it is an overview chart's coast, which can be hundreds of metres from the one
// the estimate paints. The overview's land fill still shows where there is no
// estimate.
func estimateReplacesCoast(f *mongoFeature) bool {
	return !ownsDepth(f) && (isLandClass(f.class) || isCoastlineClass(f.class))
}

func (r *ENCRenderer) estimatedTile(z, x, y int) *image.Gray {
	d := r.estDepth.current()
	if d == nil {
		return nil
	}
	return r.depthTile(&d.depthPyramid, z, x, y)
}

func (r *ENCRenderer) measuredTile(z, x, y int) *image.Gray {
	d := r.estDepth.current()
	if d == nil || d.measured == nil {
		return nil
	}
	return r.depthTile(d.measured, z, x, y)
}

func (r *ENCRenderer) rocksTile(z, x, y int) *image.Gray {
	d := r.estDepth.current()
	if d == nil || d.rocks == nil || z < estDepthRocksMinZoom {
		return nil
	}
	g, err := d.smoothRocks(z, x, y)
	if err != nil && r.logger != nil {
		r.logger.Warnf("%v", err)
	}
	return g
}

func (r *ENCRenderer) depthTile(d *depthPyramid, z, x, y int) *image.Gray {
	g, err := d.tile(z, x, y)
	if err != nil && r.logger != nil {
		r.logger.Warnf("%v", err)
	}
	return g
}

// ownsDepth reports whether a feature belongs to a chart detailed enough to
// replace the estimate.
func ownsDepth(f *mongoFeature) bool { return f.scale < estDepthOverviewScale }

// chartCovers returns a test for whether a chart is painted over the estimate at
// a tile pixel.
func (r *ENCRenderer) chartCovers(features []*mongoFeature, project func(lon, lat float64) (float64, float64)) func(px, py float64) bool {
	var polys [][][]float64
	for _, f := range features {
		if f.geom.Type != s57.GeometryTypePolygon {
			continue
		}
		if !(ownsDepth(f) && (isLandClass(f.class) || isWaterBaseClass(f.class))) && !r.estimateMisses(f) {
			continue
		}
		polys = append(polys, f.geom.Coordinates)
	}
	return func(px, py float64) bool {
		for _, coords := range polys {
			inside := false
			for _, ring := range splitRings(coords) {
				for i, j := 0, len(ring)-1; i < len(ring); j, i = i, i+1 {
					xi, yi := project(ring[i][0], ring[i][1])
					xj, yj := project(ring[j][0], ring[j][1])
					if (yi > py) != (yj > py) && px < (xj-xi)*(py-yi)/(yj-yi)+xi {
						inside = !inside
					}
				}
			}
			if inside {
				return true
			}
		}
		return false
	}
}

// estimateMisses reports whether an overview chart has a small island or drying
// patch where the estimate has only deeper water. The chart is kept there: it is
// the safer of the two.
func (r *ENCRenderer) estimateMisses(f *mongoFeature) bool {
	d := r.estDepth.current()
	if d == nil || ownsDepth(f) || f.geom.Type != s57.GeometryTypePolygon || len(f.geom.Coordinates) == 0 {
		return false
	}
	if f.class != "LNDARE" {
		if shoalest, _ := depthRange(f); f.class != "DEPARE" || !(shoalest < 0) {
			return false
		}
	}
	if v, ok := d.missed.Load(f.id); ok {
		return v.(bool)
	}
	missed := r.findMissed(d, f)
	d.missed.Store(f.id, missed)
	return missed
}

func (r *ENCRenderer) findMissed(d *estimatedDepth, f *mongoFeature) bool {
	minLon, minLat, maxLon, maxLat := 180.0, 90.0, -180.0, -90.0
	for _, c := range f.geom.Coordinates {
		minLon, maxLon = min(minLon, c[0]), max(maxLon, c[0])
		minLat, maxLat = min(minLat, c[1]), max(maxLat, c[1])
	}
	if maxLon-minLon > estDepthShoalMaxDeg || maxLat-minLat > estDepthShoalMaxDeg {
		return false
	}
	// Every pixel of the search box, at a zoom that covers it with a few tiles.
	z := min(estDepthShoalZoom, d.maxZoom)
	n := math.Exp2(float64(z)) * 256
	pixel := func(lon, lat float64) (int, int) {
		s := math.Sin(lat * math.Pi / 180)
		return int((lon + 180) / 360 * n), int((0.5 - math.Log((1+s)/(1-s))/(4*math.Pi)) * n)
	}
	ax, ay := pixel(minLon, maxLat)
	bx, by := pixel(maxLon, minLat)
	area := 0.0 // of the rings, in pixels
	if maxLon > minLon && maxLat > minLat {
		for _, ring := range splitRings(f.geom.Coordinates) {
			area = max(area, math.Abs(ringSignedArea(ring)))
		}
		area *= float64((bx-ax+1)*(by-ay+1)) / ((maxLon - minLon) * (maxLat - minLat))
	}
	seen, need := 0, max(1, int(area*estDepthShoalShare))
	x0, y0 := pixel(minLon-estDepthShoalSearchDeg, maxLat+estDepthShoalSearchDeg)
	x1, y1 := pixel(maxLon+estDepthShoalSearchDeg, minLat-estDepthShoalSearchDeg)
	for ty := y0 / 256; ty <= y1/256; ty++ {
		for tx := x0 / 256; tx <= x1/256; tx++ {
			g := r.depthTile(&d.depthPyramid, z, tx, ty)
			if g == nil {
				continue
			}
			for py := max(y0, ty*256); py <= min(y1, ty*256+255); py++ {
				for px := max(x0, tx*256); px <= min(x1, tx*256+255); px++ {
					v := g.Pix[(py-ty*256)*g.Stride+px-tx*256]
					if dm, ok := estimateDM(v); (ok && dm <= estDepthShoalDM) || v == estDepthLand || v == estDepthShoreLand {
						seen++
					}
				}
			}
		}
	}
	return seen < need
}

// estimateDM decodes an estimate's depth in decimetres. ok is false for land and
// for no data.
func estimateDM(code uint8) (dm uint8, ok bool) {
	switch {
	case code < estDepthFar:
		return code, true
	case code < 2*estDepthFar:
		return code - estDepthFar, true
	}
	return 0, false
}

// limitFarEstimate caps estimates far from any sounding at the deepest the
// overview chart says the area gets, as neither can be checked there. The most
// detailed overview wins, and a drying area stays at zero.
// It returns the limit at each pixel too, or nil where there is none.
func limitFarEstimate(g *image.Gray, features []*mongoFeature, project func(lon, lat float64) (float64, float64)) (*image.Gray, []uint8) {
	isFar := func(v uint8) bool { return v >= estDepthFar && v < 2*estDepthFar }
	if g == nil || !slices.ContainsFunc(g.Pix, isFar) {
		return g, nil
	}
	limit := bytes.Repeat([]byte{estDepthNoData}, 256*256)
	for _, f := range features {
		if ownsDepth(f) || f.class != "DEPARE" || f.geom.Type != s57.GeometryTypePolygon {
			continue
		}
		_, deepest := depthRange(f)
		if math.IsNaN(deepest) {
			continue
		}
		mask := gg.NewContext(256, 256)
		tracePolygonPath(mask, f.geom.Coordinates, project)
		mask.SetFillRuleEvenOdd()
		mask.SetRGB(0, 0, 0)
		mask.Fill()
		img, ok := mask.Image().(*image.RGBA)
		if !ok {
			return g, nil
		}
		dm := uint8(max(0, min(estDepthNoData, deepest*10)))
		for i := range limit {
			if img.Pix[4*i+3] > 127 {
				limit[i] = dm
			}
		}
	}
	out := image.NewGray(g.Rect)
	copy(out.Pix, g.Pix)
	for i, v := range g.Pix {
		if d, ok := estimateDM(v); ok && v >= estDepthFar && d > limit[i] {
			out.Pix[i] = limit[i] + estDepthFar
		}
		if !isFar(v) {
			limit[i] = estDepthNoData
		}
	}
	return out, limit
}

package render

import (
	"bytes"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strconv"
	"testing"

	"github.com/beetlebugorg/s57/pkg/s57"
	"github.com/fogleman/gg"
	"go.viam.com/rdk/logging"
	"go.viam.com/test"
)

// writeEstimate writes one depth tile, filled by code.
func writeEstimate(t *testing.T, dir, version string, z, x, y int, code func(px, py int) uint8) {
	t.Helper()
	img := image.NewGray(image.Rect(0, 0, 256, 256))
	for py := range 256 {
		for px := range 256 {
			img.SetGray(px, py, color.Gray{Y: code(px, py)})
		}
	}
	var buf bytes.Buffer
	test.That(t, png.Encode(&buf, img), test.ShouldBeNil)
	sub := filepath.Join(dir, strconv.Itoa(z), strconv.Itoa(x))
	test.That(t, os.MkdirAll(sub, 0o755), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(sub, strconv.Itoa(y)+".png"), buf.Bytes(), 0o644), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(dir, "VERSION"), []byte(version), 0o644), test.ShouldBeNil)
}

// The left half of the tile is 1.5 m, then 10 m, a land strip, and no data.
func testCode(px, _ int) uint8 {
	switch {
	case px < 128:
		return 15
	case px < 192:
		return 100
	case px < 224:
		return estDepthLand
	}
	return estDepthNoData
}

func renderFills(t *testing.T, r *ENCRenderer, z, x, y int, opts RenderOptions, fs ...*mongoFeature) image.Image {
	t.Helper()
	sortFeaturesForPaint(fs)
	b, _, err := r.drawENCTile(fs, z, x, y, opts)
	test.That(t, err, test.ShouldBeNil)
	img, err := decodePNG(b)
	test.That(t, err, test.ShouldBeNil)
	return img
}

func isColor(img image.Image, px, py int, want color.RGBA) bool {
	return color.RGBAModel.Convert(img.At(px, py)) == want
}

func TestEstimatedDepthPaintOrder(t *testing.T) {
	const z, x, y = 12, 1172, 1759
	dir := t.TempDir()
	writeEstimate(t, dir, "a", z, x, y, testCode)
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)

	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: x, y: y, z: z})
	minLon, minLat := mercToLonLat(x0, y0)
	maxLon, maxLat := mercToLonLat(x1, y1)
	midLat := (minLat + maxLat) / 2
	overview := square("US1", "LNDARE", 1200000, minLon-1, minLat-1, maxLon+1, maxLat+1)
	detailed := square("US4", "LNDARE", 80000, minLon-.01, midLat, maxLon+.01, maxLat+.01) // top half
	opts := RenderOptions{SafeDepthM: 2, areasOnly: true}

	img := renderFills(t, r, z, x, y, opts, overview, detailed)
	test.That(t, isColor(img, 50, 200, s52DEPVS), test.ShouldBeTrue) // over the overview chart
	test.That(t, isColor(img, 150, 200, s52DEPDW), test.ShouldBeTrue)
	test.That(t, isColor(img, 52, 204, s52DEPVS), test.ShouldBeTrue)
	test.That(t, isColor(img, 50, 50, s52LANDA), test.ShouldBeTrue)   // under the detailed one
	test.That(t, isColor(img, 240, 200, s52LANDA), test.ShouldBeTrue) // no estimate, so the overview shows

	img = renderFills(t, r, z, x, y, opts) // no chart at all
	test.That(t, isColor(img, 50, 200, s52DEPVS), test.ShouldBeTrue)

	opts.TransparentLand = true
	_, _, _, a := renderFills(t, r, z, x, y, opts).At(200, 200).RGBA()
	test.That(t, a, test.ShouldEqual, uint32(0))
}

func TestEstimatedDepthSoundings(t *testing.T) {
	const z, x, y = 13, 2344, 3518
	dir := t.TempDir()
	writeEstimate(t, dir, "a", z, x, y, func(px, py int) uint8 { return 30 })
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: x, y: y, z: z})
	minLon, minLat := mercToLonLat(x0, y0)
	maxLon, maxLat := mercToLonLat(x1, y1)
	detailed := square("US4", "DEPARE", 80000, minLon-.01, (minLat+maxLat)/2, maxLon+.01, maxLat+.01)

	ink := func(img image.Image, fromY, toY int) (n int) {
		for py := fromY; py < toY; py++ {
			for px := range 256 {
				if _, _, _, a := img.At(px, py).RGBA(); a > 0 {
					n++
				}
			}
		}
		return n
	}
	img := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, overlayOnly: true})
	test.That(t, ink(img, 0, 120), test.ShouldBeGreaterThan, 0)
	covered := r.chartCovers([]*mongoFeature{detailed}, func(lon, lat float64) (float64, float64) {
		mx, my := lonLatToMerc(lon, lat)
		return (mx - x0) / (x1 - x0) * 256, (y1 - my) / (y1 - y0) * 256
	})
	test.That(t, covered(100, 60), test.ShouldBeTrue)
	test.That(t, covered(100, 200), test.ShouldBeFalse)
}

func TestMeasuredDepthReplacesEstimate(t *testing.T) {
	const z, x, y = 13, 2344, 3518
	dir := t.TempDir()
	writeEstimate(t, dir, "a", z, x, y, func(px, py int) uint8 { return 100 })
	// A track 1.5 m deep down the middle of the left column of labels.
	writeEstimate(t, filepath.Join(dir, "measured"), "", z, x, y, func(px, py int) uint8 {
		if px >= 30 && px < 34 {
			return 15
		}
		return estDepthNoData
	})
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)

	img := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, areasOnly: true})
	test.That(t, isColor(img, 32, 100, s52DEPVS), test.ShouldBeTrue)
	test.That(t, isColor(img, 31, 100, s52DEPVS), test.ShouldBeTrue)
	test.That(t, isColor(img, 50, 101, s52DEPDW), test.ShouldBeTrue)

	img = renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, overlayOnly: true})
	count := func(x0, x1 int, c color.RGBA) (n int) {
		for py := range 256 {
			for px := x0; px < x1; px++ {
				if isColor(img, px, py, c) {
					n++
				}
			}
		}
		return n
	}
	test.That(t, count(0, 64, s52SNDG2), test.ShouldBeGreaterThan, 0) // measured, in black
	test.That(t, count(0, 64, s52SNDG1), test.ShouldEqual, 0)         // instead of the estimate
	test.That(t, count(64, 256, s52SNDG1), test.ShouldBeGreaterThan, 0)
	test.That(t, count(64, 256, s52SNDG2), test.ShouldEqual, 0)

	detailed := func(px, py float64) bool { return true }
	dc := gg.NewContext(256, 256)
	drawEstimatedSoundings(dc, r.estimatedTile(z, x, y), r.measuredTile(z, x, y), nil, detailed)
	_, _, _, a := dc.Image().At(32, 32).RGBA()
	test.That(t, a, test.ShouldEqual, uint32(0))
}

func TestEstimatedDepthFarFromSoundings(t *testing.T) {
	const z, x, y = 12, 1172, 1759
	dir := t.TempDir()
	// 9 m, near a sounding on the left and far from any on the right.
	writeEstimate(t, dir, "a", z, x, y, func(px, py int) uint8 {
		if px < 128 {
			return 90
		}
		return 90 + estDepthFar
	})
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: x, y: y, z: z})
	minLon, minLat := mercToLonLat(x0, y0)
	maxLon, maxLat := mercToLonLat(x1, y1)
	area := func(cell string, scale int, top, deepest float64) *mongoFeature {
		f := square(cell, "DEPARE", scale, minLon-.01, minLat-.01, maxLon+.01, top)
		f.attrs["DRVAL1"], f.attrs["DRVAL2"] = 0.0, deepest
		return f
	}
	opts := RenderOptions{SafeDepthM: 2, areasOnly: true}
	bank := area("US2", 1200000, (minLat+maxLat)/2, 5.4)
	world := area("US1", 3000000, maxLat+.01, 3)
	img := renderFills(t, r, z, x, y, opts, bank)
	test.That(t, isColor(img, 50, 201, s52DEPDW), test.ShouldBeTrue)
	test.That(t, isColor(img, 200, 201, s52DEPMD), test.ShouldBeTrue) // no deeper than the bank
	test.That(t, isColor(img, 200, 51, s52DEPDW), test.ShouldBeTrue)  // off the bank

	dries := area("US2", 1200000, (minLat+maxLat)/2, 0)
	dries.attrs["DRVAL1"] = 0.0
	img = renderFills(t, r, z, x, y, opts, dries)
	test.That(t, isColor(img, 200, 201, s52DEPDW), test.ShouldBeFalse) // charted as dry at low water
	test.That(t, isColor(img, 200, 51, s52DEPDW), test.ShouldBeTrue)

	img = renderFills(t, r, z, x, y, opts, bank, world)
	test.That(t, isColor(img, 200, 201, s52DEPMD), test.ShouldBeTrue) // the more detailed overview wins
	test.That(t, isColor(img, 200, 51, s52DEPMS), test.ShouldBeTrue)
}

func TestEstimatedDepthKeepsMissedShoals(t *testing.T) {
	const z, x, y = 12, 1172, 1759
	dir := t.TempDir()
	// 5 m everywhere but for a drying patch in the top left corner.
	writeEstimate(t, dir, "a", z, x, y, func(px, py int) uint8 {
		if px < 40 && py < 40 {
			return 2
		}
		return 50
	})
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: x, y: y, z: z})
	at := func(px, py float64) (float64, float64) {
		return mercToLonLat(x0+px/256*(x1-x0), y1-py/256*(y1-y0))
	}
	patch := func(id, class string, scale int, px, py float64) *mongoFeature {
		lon0, lat0 := at(px-6, py+6)
		lon1, lat1 := at(px+6, py-6)
		f := square(id, class, scale, lon0, lat0, lon1, lat1)
		f.attrs["DRVAL1"], f.attrs["DRVAL2"] = -1.0, 0.0
		return f
	}
	cay := patch("cay", "LNDARE", 1200000, 180, 180)
	drying := patch("drying", "DEPARE", 1200000, 120, 180)
	shifted := patch("shifted", "LNDARE", 1200000, 46, 46) // the estimate has this one, a little way off
	img := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, areasOnly: true}, cay, drying, shifted)
	test.That(t, isColor(img, 181, 181, s52LANDA), test.ShouldBeTrue)
	test.That(t, isColor(img, 121, 181, s52DEPIT), test.ShouldBeTrue)
	test.That(t, isColor(img, 46, 46, s52LANDA), test.ShouldBeFalse)

	deep := patch("deep", "DEPARE", 1200000, 180, 180)
	deep.attrs["DRVAL1"], deep.attrs["DRVAL2"] = 0.0, 200.0
	test.That(t, r.estimateMisses(deep), test.ShouldBeFalse)
}

func TestEstimatedDepthHidesOverviewCoast(t *testing.T) {
	const z, x, y = 13, 2344, 3518
	dir := t.TempDir()
	writeEstimate(t, dir, "a", z, x, y, func(px, py int) uint8 { return estDepthLand }) // no depths on land
	with, without := NewENCRenderer(logging.NewTestLogger(t)), NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, with.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: x, y: y, z: z})
	minLon, minLat := mercToLonLat(x0, y0)
	maxLon, maxLat := mercToLonLat(x1, y1)
	coast := func(cell string, scale int) *mongoFeature {
		f := square(cell, "COALNE", scale, minLon, minLat, maxLon, maxLat)
		f.geom.Type = s57.GeometryTypeLineString
		f.geom.Coordinates = [][]float64{{minLon, minLat}, {maxLon, maxLat}}
		return f
	}
	drawn := func(r *ENCRenderer, f *mongoFeature) bool {
		_, _, _, a := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, overlayOnly: true}, f).At(128, 128).RGBA()
		return a > 0
	}
	test.That(t, drawn(without, coast("US1", 1200000)), test.ShouldBeTrue)
	test.That(t, drawn(with, coast("US1", 1200000)), test.ShouldBeFalse)
	test.That(t, drawn(with, coast("US4", 80000)), test.ShouldBeTrue)
}

func TestEstimatedDepthOverzoom(t *testing.T) {
	dir := t.TempDir()
	writeEstimate(t, dir, "a", 12, 1172, 1759, testCode)
	d, err := openEstimatedDepth(dir)
	test.That(t, err, test.ShouldBeNil)

	right, err := d.tile(14, 1172*4+3, 1759*4) // the last quarter: land, then no data
	test.That(t, err, test.ShouldBeNil)
	test.That(t, right.GrayAt(0, 0).Y, test.ShouldEqual, uint8(estDepthLand))
	test.That(t, right.GrayAt(255, 255).Y, test.ShouldEqual, uint8(estDepthNoData))

	missing, err := d.tile(12, 0, 0)
	test.That(t, err, test.ShouldBeNil)
	test.That(t, missing, test.ShouldBeNil)
}

func TestEstimatedDepthCacheKey(t *testing.T) {
	key := func(r *ENCRenderer) string { return r.tileCacheKey(StyleWMS, false, false, nil) }
	r := NewENCRenderer(logging.NewTestLogger(t))
	plain := key(r)
	test.That(t, plain, test.ShouldEqual, tileCacheKey(StyleWMS, false, false, nil))

	dir := t.TempDir()
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldNotBeNil)
	writeEstimate(t, dir, "a", 12, 1, 1, testCode)
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	a := key(r)
	writeEstimate(t, dir, "b", 12, 1, 1, testCode)
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	test.That(t, a, test.ShouldNotEqual, plain)
	test.That(t, key(r), test.ShouldNotEqual, a)

	mux := http.NewServeMux()
	NewENCHandlers(r, nil, nil, 6).Register(mux)
	w := httptest.NewRecorder()
	mux.ServeHTTP(w, httptest.NewRequest(http.MethodGet, "/noaa-enc/version", nil))
	test.That(t, w.Code, test.ShouldEqual, http.StatusOK)
	test.That(t, w.Body.String(), test.ShouldContainSubstring, key(r))
}

func TestEstimatedDepthPicksUpNewBuild(t *testing.T) {
	builds, dir := t.TempDir(), filepath.Join(t.TempDir(), "current")
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldNotBeNil) // nothing built yet
	test.That(t, r.estimatedTile(12, 1, 1), test.ShouldBeNil)

	for _, name := range []string{"one", "two"} {
		writeEstimate(t, filepath.Join(builds, name), name, 12, 1, 1, testCode)
		_ = os.Remove(dir)
		test.That(t, os.Symlink(filepath.Join(builds, name), dir), test.ShouldBeNil)
		before := r.estDepth.current()
		test.That(t, before == nil || filepath.Base(before.dir) != name, test.ShouldBeTrue) // not checked again yet
		r.estDepth.checked.Store(0)
		test.That(t, filepath.Base(r.estDepth.current().dir), test.ShouldEqual, name)
		test.That(t, r.estimatedTile(12, 1, 1), test.ShouldNotBeNil)
	}

	// A build that has gone missing doesn't take the loaded one away.
	test.That(t, os.Remove(dir), test.ShouldBeNil)
	r.estDepth.checked.Store(0)
	test.That(t, r.estDepth.current(), test.ShouldNotBeNil)
}

func TestEstimatedDepthRocks(t *testing.T) {
	const z, x, y = 13, 2344, 3518
	dir := t.TempDir()
	writeEstimate(t, dir, "a", z, x, y, func(px, py int) uint8 { return 30 })
	writeEstimate(t, filepath.Join(dir, "rocks"), "", z, x, y, func(px, py int) uint8 {
		if px >= 10 && px < 60 && py >= 10 && py < 60 {
			return 0
		}
		return 1
	})
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)

	img := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, areasOnly: true})
	test.That(t, isColor(img, 50, 50, s52DEPMS), test.ShouldBeFalse) // tinted
	test.That(t, isColor(img, 100, 50, s52DEPMS), test.ShouldBeTrue)
	test.That(t, isColor(img, 40, 40, s52CHBLK), test.ShouldBeTrue) // a "+"
	test.That(t, isColor(img, 100, 40, s52CHBLK), test.ShouldBeFalse)

	// No estimated depth is written on the rocks, but there is one beside them.
	soundings := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, overlayOnly: true})
	ink := func(x0 int) (n int) {
		for py := 20; py < 45; py++ {
			for px := x0; px < x0+40; px++ {
				if _, _, _, a := soundings.At(px, py).RGBA(); a > 0 {
					n++
				}
			}
		}
		return n
	}
	test.That(t, ink(12), test.ShouldEqual, 0)
	test.That(t, ink(76), test.ShouldBeGreaterThan, 0)

	// A more detailed chart covers them.
	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: x, y: y, z: z})
	minLon, minLat := mercToLonLat(x0, y0)
	maxLon, maxLat := mercToLonLat(x1, y1)
	img = renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, areasOnly: true},
		square("US4", "LNDARE", 80000, minLon-.01, minLat-.01, maxLon+.01, maxLat+.01))
	test.That(t, isColor(img, 40, 40, s52LANDA), test.ShouldBeTrue)
}

// Water the estimate's region has no depth or chart for is as white as a chart's
// deep water, and land from either still shows.
func TestEstimatedDepthRegionWaterIsDeep(t *testing.T) {
	const z, x, y = 12, 1172, 1759
	dir := t.TempDir()
	writeEstimate(t, dir, "a", z, x, y, testCode)
	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: x, y: y, z: z})
	minLon, minLat := mercToLonLat(x0, y0)
	maxLon, maxLat := mercToLonLat(x1, y1)
	box := fmt.Sprintf("[[%f,%f,%f,%f]]", minLon-1, (minLat+maxLat)/2, maxLon+.5*(maxLon-minLon), maxLat+1)
	test.That(t, os.WriteFile(filepath.Join(dir, "regions.json"), []byte(box), 0o644), test.ShouldBeNil)
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	opts := RenderOptions{SafeDepthM: 2, areasOnly: true}

	img := renderFills(t, r, z, x, y, opts)
	test.That(t, isColor(img, 240, 50, s52DEPDW), test.ShouldBeTrue)
	test.That(t, isColor(img, 240, 200, color.RGBA{}), test.ShouldBeTrue) // outside the region
	test.That(t, isColor(img, 50, 50, s52DEPVS), test.ShouldBeTrue)
	test.That(t, isColor(img, 208, 50, s52LANDA), test.ShouldBeTrue)
	test.That(t, isColor(renderFills(t, r, z, x+1, y, opts), 50, 50, s52DEPDW), test.ShouldBeTrue) // a tile with no estimate

	overview := square("US1", "LNDARE", 1200000, minLon-1, minLat-1, maxLon+1, maxLat+1)
	test.That(t, isColor(renderFills(t, r, z, x, y, opts, overview), 240, 50, s52LANDA), test.ShouldBeTrue)
	opts.TransparentLand = true
	test.That(t, isColor(renderFills(t, r, z, x, y, opts), 240, 50, color.RGBA{}), test.ShouldBeTrue)
}

func TestContourGap(t *testing.T) {
	levels := []float64{6, 12, 18, 24, 30}
	test.That(t, contourGap(levels, 11, 0.1), test.ShouldAlmostEqual, 10)
	test.That(t, contourGap(levels, 11, 2), test.ShouldAlmostEqual, 3.5) // too steep for 12, so 18
	test.That(t, contourGap(levels, 17, 2), test.ShouldAlmostEqual, 0.5)
	test.That(t, contourGap(levels, 3, 2), test.ShouldAlmostEqual, 7.5)
}

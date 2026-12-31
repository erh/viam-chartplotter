package render

import (
	"image/color"
	"os"
	"path/filepath"
	"testing"

	"go.viam.com/rdk/logging"
	"go.viam.com/test"
)

func TestEstimatedDepthShore(t *testing.T) {
	const z, x, y = 13, 2344, 3518
	dir := t.TempDir()
	// The images see land left of 128; OpenStreetMap puts the shore at 100.
	writeEstimate(t, dir, "a", z, x, y, func(px, py int) uint8 {
		switch {
		case px < 100:
			return estDepthShoreLand
		case px < 128:
			return estDepthWet
		case px > 220 && px < 240 && py > 100 && py < 120:
			return estDepthLand // a rock the map lacks
		}
		return 30
	})
	at := filepath.Join(dir, "shore", "13", "2344")
	test.That(t, os.MkdirAll(at, 0o755), test.ShouldBeNil)
	test.That(t, os.WriteFile(filepath.Join(at, "3518.json"), []byte(`{
		"land": [[[-10, -10], [100, -10], [100, 266], [-10, 266]]],
		"walls": [[[100, 50], [160, 50]]],
		"rocks": [[200, 200]]
	}`), 0o600), test.ShouldBeNil)
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)

	fills := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 2, areasOnly: true})
	test.That(t, isColor(fills, 50, 128, s52LANDA), test.ShouldBeTrue)
	test.That(t, isColor(fills, 110, 128, s52DEPVS), test.ShouldBeTrue) // unknown, so as if shallow
	test.That(t, isColor(fills, 180, 128, s52DEPMS), test.ShouldBeTrue)
	test.That(t, isColor(fills, 230, 110, s52LANDA), test.ShouldBeTrue)

	// The same tile two zooms in: its top middle has the end of the dock.
	const zz, xx, yy = 15, 2344*4 + 1, 3518 * 4
	lines := renderFills(t, r, zz, xx, yy, RenderOptions{SafeDepthM: 2, overlayOnly: true})
	dark := func(c color.Color) bool {
		v, ok := color.RGBAModel.Convert(c).(color.RGBA)
		return ok && v.A > 100 && v.R < 100
	}
	test.That(t, dark(lines.At(144, 100)) || dark(lines.At(143, 100)), test.ShouldBeTrue) // the shoreline
	_, _, _, dock := lines.At(200, 200).RGBA()
	_, _, _, water := lines.At(200, 180).RGBA()
	test.That(t, dock, test.ShouldBeGreaterThan, uint32(0x8000))
	test.That(t, water, test.ShouldEqual, uint32(0))

	// A detailed chart keeps its own shoreline.
	x0, y0, x1, y1 := tileBBoxMercator(tileXYZ{x: xx, y: yy, z: zz})
	minLon, minLat := mercToLonLat(x0, y0)
	maxLon, maxLat := mercToLonLat(x1, y1)
	detailed := square("US4", "DEPARE", 80000, minLon-.01, minLat-.01, maxLon+.01, maxLat+.01)
	lines = renderFills(t, r, zz, xx, yy, RenderOptions{SafeDepthM: 2, overlayOnly: true}, detailed)
	test.That(t, dark(lines.At(144, 100)) || dark(lines.At(143, 100)), test.ShouldBeFalse)
}

func TestEstimatedDepthContours(t *testing.T) {
	const z, x, y = 13, 2344, 3518
	dir := t.TempDir()
	// Deepens from 0 to 5 m, left to right, so 6 feet is at pixel 94.
	writeEstimate(t, dir, "a", z, x, y, func(px, _ int) uint8 { return uint8(px * 50 / 256) })
	r := NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	img := renderFills(t, r, z, x, y, RenderOptions{SafeDepthM: 3, areasOnly: true})
	found := -1
	for px := 80; px < 110; px++ {
		if c := color.RGBAModel.Convert(img.At(px, 100)).(color.RGBA); c != s52DEPVS && c.R < s52DEPVS.R { //nolint:forcetypeassert
			found = px
			break
		}
	}
	test.That(t, found, test.ShouldBeBetween, 88, 102)

	// Nothing jumps where one tile meets the next.
	writeEstimate(t, dir, "a", z, x+1, y, func(px, _ int) uint8 { return uint8(50 + px*50/256) })
	r = NewENCRenderer(logging.NewTestLogger(t))
	test.That(t, r.SetEstimatedDepthDir(dir), test.ShouldBeNil)
	left, right := r.depthField(z, x, y), r.depthField(z, x+1, y)
	a, _, _, _ := left.at(256, 100)
	b, _, _, _ := right.at(0, 100)
	test.That(t, a, test.ShouldAlmostEqual, b, 0.01)
}

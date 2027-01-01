package render

import (
	"encoding/json"
	"fmt"
	"math"
	"os"
	"path/filepath"
	"strconv"

	"github.com/fogleman/gg"
)

const (
	estDepthShoreLand = 251 // land on OpenStreetMap, which the shoreline draws
	estDepthWet       = 252 // water of unknown depth, that looks like land in the images

	estDockWidthM = 3
	estRockArm    = 3
)

// shoreTile is OpenStreetMap's shoreline in one map tile, much finer than the
// satellite's 10 m pixels. Points are pixels of a 256-pixel tile, and shapes run a
// little past its edges.
type shoreTile struct {
	Land  [][][2]float64 `json:"land"`
	Docks [][][2]float64 `json:"docks"` // closed
	Walls [][][2]float64 `json:"walls"` // lines
	Rocks [][2]float64   `json:"rocks"`
}

// shoreTile returns the shoreline in a tile's own pixels, or nil if there is none.
func (r *ENCRenderer) shoreTile(z, x, y int) *shoreTile {
	d := r.estDepth.current()
	if d == nil || d.shore == nil || z < estShoreMinZoom {
		return nil
	}
	t, err := d.shore.shoreTile(z, x, y)
	if err != nil && r.logger != nil {
		r.logger.Warnf("%v", err)
	}
	return t
}

func (d *depthPyramid) shoreTile(z, x, y int) (*shoreTile, error) {
	shift := max(z-d.maxZoom, 0)
	name := filepath.Join(d.dir, strconv.Itoa(z-shift), strconv.Itoa(x>>shift), strconv.Itoa(y>>shift)+".json")
	raw, err := os.ReadFile(name)
	if os.IsNotExist(err) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	var t shoreTile
	if err := json.Unmarshal(raw, &t); err != nil {
		return nil, fmt.Errorf("estimated depth %s: %w", name, err)
	}
	n := float64(int(1) << shift)
	dx, dy := float64(x-x>>shift<<shift)*256, float64(y-y>>shift<<shift)*256
	move := func(line [][2]float64) {
		for i, p := range line {
			line[i] = [2]float64{p[0]*n - dx, p[1]*n - dy}
		}
	}
	for _, lines := range [][][][2]float64{t.Land, t.Docks, t.Walls} {
		for _, line := range lines {
			move(line)
		}
	}
	move(t.Rocks)
	return &t, nil
}

func tracePixels(dc *gg.Context, line [][2]float64) {
	dc.ClearPath()
	for i, p := range line {
		if i == 0 {
			dc.MoveTo(p[0], p[1])
		} else {
			dc.LineTo(p[0], p[1])
		}
	}
}

// drawLand fills the islands.
func (t *shoreTile) drawLand(dc *gg.Context) {
	if t == nil {
		return
	}
	dc.SetColor(s52LANDA)
	for _, ring := range t.Land {
		tracePixels(dc, ring)
		dc.Fill()
	}
}

// drawLines outlines the islands and draws docks, breakwaters and rocks, except
// where covered says a more detailed chart owns the spot.
func (t *shoreTile) drawLines(dc *gg.Context, z int, metresPerPixel float64, covered func(px, py float64) bool) {
	if t == nil || z < estCoastMinZoom {
		return
	}
	inTile := func(p [2]float64) bool { return p[0] >= 0 && p[1] >= 0 && p[0] < 256 && p[1] < 256 }
	hidden := func(p [2]float64) bool { return inTile(p) && covered(p[0], p[1]) }
	// Test short pieces of each line, as one can run in and out of a chart.
	const edge, piece = 8, 16
	dc.SetLineWidth(1.4) // as a chart's coast
	dc.SetColor(s52CSTLN)
	for _, ring := range t.Land {
		dc.ClearPath()
		pen := false
		for i := range ring {
			a, b := ring[i], ring[(i+1)%len(ring)]
			if max(a[0], b[0]) < -edge || max(a[1], b[1]) < -edge || min(a[0], b[0]) > 256+edge || min(a[1], b[1]) > 256+edge {
				pen = false
				continue
			}
			n := int(math.Hypot(b[0]-a[0], b[1]-a[1])/piece) + 1
			step := func(k float64) [2]float64 {
				return [2]float64{a[0] + (b[0]-a[0])*k/float64(n), a[1] + (b[1]-a[1])*k/float64(n)}
			}
			for k := range n {
				if hidden(step(float64(k) + 0.5)) {
					pen = false
					continue
				}
				if !pen {
					p := step(float64(k))
					dc.MoveTo(p[0], p[1])
					pen = true
				}
				p := step(float64(k + 1))
				dc.LineTo(p[0], p[1])
			}
		}
		dc.Stroke()
	}
	if z < estDockMinZoom {
		return
	}
	width := math.Max(1, estDockWidthM/metresPerPixel)
	for _, line := range t.Walls {
		if hidden(line[0]) {
			continue
		}
		tracePixels(dc, line)
		dc.SetLineWidth(width + 1.6)
		dc.SetColor(s52CSTLN)
		dc.StrokePreserve()
		dc.SetLineWidth(width)
		dc.SetColor(s52LANDA)
		dc.Stroke()
	}
	for _, ring := range t.Docks {
		if hidden(ring[0]) {
			continue
		}
		tracePixels(dc, ring)
		dc.ClosePath()
		dc.SetColor(s52CSTLN)
		dc.SetLineWidth(1.4)
		dc.StrokePreserve()
		dc.SetColor(s52LANDA)
		dc.Fill()
	}
	dc.SetColor(s52CHBLK)
	dc.SetLineWidth(1)
	for _, p := range t.Rocks {
		if hidden(p) {
			continue
		}
		dc.DrawLine(p[0]-estRockArm, p[1], p[0]+estRockArm, p[1])
		dc.DrawLine(p[0], p[1]-estRockArm, p[0], p[1]+estRockArm)
		dc.Stroke()
	}
}

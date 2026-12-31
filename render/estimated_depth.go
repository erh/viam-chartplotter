package render

import (
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"image"
	"image/color"
	"image/png"
	"math"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"

	"github.com/fogleman/gg"
	"golang.org/x/image/font/basicfont"

	"github.com/beetlebugorg/s57/pkg/s57"
)

// Estimated depth comes from satellite images calibrated with a boat's own
// soundings. It is a pyramid of 256x256 8-bit gray PNGs, {z}/{x}/{y}.png in
// ordinary XYZ tiles. Each pixel is the depth at low water in decimetres, or one
// of the codes below. A VERSION file names the build, so a new one gets its own
// tile cache. See mapdata/satdepth/README.md for how to build it.
//
// It is an estimate, not a survey. It only paints over overview charts, any more
// detailed chart covers it, it is marked with dots and "~" depths, and nothing
// but the renderer reads it: auto-routing does not.
const (
	estDepthMaxDM  = 200 // deepest depth stored, 20 m
	estDepthLand   = 253
	estDepthNoData = 255 // also used where the bottom can't be seen

	// estDepthOverviewScale is the compilation scale a chart has to be coarser
	// than for the estimate to paint over it. NOAA's coastal cells go up to
	// about 1:350,000 and its overview cells start at about 1:600,000.
	estDepthOverviewScale = 500000

	estDepthMaxNativeZoom = 20
	estDepthLabelMinZoom  = 13

	// Overview charts here can be off by several hundred metres, so a charted
	// shoal counts as seen if the estimate has one this close.
	estDepthShoalSearchDeg = 0.007
	estDepthShoalMaxDeg    = 0.1 // bigger ones are islands and banks, always seen
	estDepthShoalZoom      = 12
	estDepthShoalDM        = 3 // drying, or nearly
)

type estimatedDepth struct {
	dir     string
	maxZoom int
	version string
	missed  sync.Map // feature id -> bool, see estimateMisses
}

func openEstimatedDepth(dir string) (*estimatedDepth, error) {
	v, err := os.ReadFile(filepath.Join(dir, "VERSION"))
	if err != nil {
		return nil, fmt.Errorf("estimated depth: %w", err)
	}
	entries, err := os.ReadDir(dir)
	if err != nil {
		return nil, fmt.Errorf("estimated depth: %w", err)
	}
	d := &estimatedDepth{dir: dir, maxZoom: -1}
	for _, e := range entries {
		if z, err := strconv.Atoi(e.Name()); err == nil && e.IsDir() && z >= 0 && z <= estDepthMaxNativeZoom {
			d.maxZoom = max(d.maxZoom, z)
		}
	}
	if d.maxZoom < 0 {
		return nil, fmt.Errorf("estimated depth: no zoom directories in %q", dir)
	}
	sum := sha256.Sum256([]byte(strings.TrimSpace(string(v))))
	d.version = hex.EncodeToString(sum[:4])
	return d, nil
}

// SetEstimatedDepthDir attaches a pyramid of estimated depths. Call it before
// serving tiles.
func (r *ENCRenderer) SetEstimatedDepthDir(dir string) error {
	d, err := openEstimatedDepth(dir)
	if err != nil {
		return err
	}
	r.estDepth = d
	return nil
}

// tile returns the depth codes for a tile, or nil where there are none. Past the
// native zoom it enlarges the ancestor tile.
func (d *estimatedDepth) tile(z, x, y int) (*image.Gray, error) {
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

// drawEstimatedDepth paints the estimate for a tile's area pass.
func (r *ENCRenderer) drawEstimatedDepth(dc *gg.Context, z, x, y int, safeDepthM float64, transparentLand bool) {
	g := r.estimatedTile(z, x, y)
	if g == nil {
		return
	}
	for py := range 256 {
		for px := range 256 {
			v := g.Pix[py*g.Stride+px]
			switch {
			case v == estDepthLand:
				if transparentLand {
					continue
				}
				dc.SetColor(s52LANDA)
			case v > estDepthMaxDM:
				continue
			case px%8 == 4 && py%8 == 4:
				dc.SetColor(s52DEPCN) // the dots that mark an estimate
			default:
				dc.SetColor(estimatedDepthFill(float64(v)/10, safeDepthM))
			}
			dc.SetPixel(px, py)
		}
	}
}

func estimatedDepthFill(depthM, safeDepthM float64) color.RGBA {
	safe := math.Max(safeDepthM, s52ShallowContourM)
	switch {
	case depthM < 0.5:
		return s52DEPIT
	case depthM < safe:
		return s52DEPVS
	case depthM < 2*safe:
		return s52DEPMS
	case depthM < 4*safe:
		return s52DEPMD
	default:
		return s52DEPDW
	}
}

// drawEstimatedSoundings writes "~" depths in feet over the estimate. covered
// reports whether a more detailed chart owns the point.
func (r *ENCRenderer) drawEstimatedSoundings(dc *gg.Context, z, x, y int, covered func(px, py float64) bool) {
	if z < estDepthLabelMinZoom {
		return
	}
	g := r.estimatedTile(z, x, y)
	if g == nil {
		return
	}
	dc.SetFontFace(basicfont.Face7x13)
	dc.SetColor(s52SNDG1)
	const step, half = 64, 6
	for cy := step / 2; cy < 256; cy += step {
		for cx := step / 2; cx < 256; cx += step {
			// The shoalest depth around the label, so it never hides a bar.
			shoalest, land := estDepthNoData, false
			for py := cy - half; py <= cy+half; py++ {
				for px := cx - half; px <= cx+half; px++ {
					v := int(g.Pix[py*g.Stride+px])
					shoalest = min(shoalest, v)
					land = land || v == estDepthLand
				}
			}
			if land || shoalest > estDepthMaxDM || covered(float64(cx), float64(cy)) {
				continue
			}
			ft := int(math.Floor(float64(shoalest) / 10 * feetPerMetre))
			dc.DrawStringAnchored(fmt.Sprintf("~%d", ft), float64(cx), float64(cy), 0.5, 0.5)
		}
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
	if r.estDepth == nil {
		return nil
	}
	g, err := r.estDepth.tile(z, x, y)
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
	if r.estDepth == nil || ownsDepth(f) || f.geom.Type != s57.GeometryTypePolygon || len(f.geom.Coordinates) == 0 {
		return false
	}
	if f.class != "LNDARE" {
		if shoalest, _ := depthRange(f); f.class != "DEPARE" || !(shoalest < 0) {
			return false
		}
	}
	if v, ok := r.estDepth.missed.Load(f.id); ok {
		return v.(bool)
	}
	missed := r.findMissed(f)
	r.estDepth.missed.Store(f.id, missed)
	return missed
}

func (r *ENCRenderer) findMissed(f *mongoFeature) bool {
	minLon, minLat, maxLon, maxLat := 180.0, 90.0, -180.0, -90.0
	for _, c := range f.geom.Coordinates {
		minLon, maxLon = min(minLon, c[0]), max(maxLon, c[0])
		minLat, maxLat = min(minLat, c[1]), max(maxLat, c[1])
	}
	if maxLon-minLon > estDepthShoalMaxDeg || maxLat-minLat > estDepthShoalMaxDeg {
		return false
	}
	// Every pixel of the search box, at a zoom that covers it with a few tiles.
	z := min(estDepthShoalZoom, r.estDepth.maxZoom)
	n := math.Exp2(float64(z)) * 256
	pixel := func(lon, lat float64) (int, int) {
		s := math.Sin(lat * math.Pi / 180)
		return int((lon + 180) / 360 * n), int((0.5 - math.Log((1+s)/(1-s))/(4*math.Pi)) * n)
	}
	x0, y0 := pixel(minLon-estDepthShoalSearchDeg, maxLat+estDepthShoalSearchDeg)
	x1, y1 := pixel(maxLon+estDepthShoalSearchDeg, minLat-estDepthShoalSearchDeg)
	for ty := y0 / 256; ty <= y1/256; ty++ {
		for tx := x0 / 256; tx <= x1/256; tx++ {
			g := r.estimatedTile(z, tx, ty)
			if g == nil {
				continue
			}
			for py := max(y0, ty*256); py <= min(y1, ty*256+255); py++ {
				for px := max(x0, tx*256); px <= min(x1, tx*256+255); px++ {
					if v := g.Pix[(py-ty*256)*g.Stride+px-tx*256]; v <= estDepthShoalDM || v == estDepthLand {
						return false
					}
				}
			}
		}
	}
	return true
}

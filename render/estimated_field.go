package render

import (
	"image"
	"image/color"
	"math"
	"slices"

	"github.com/fogleman/gg"
)

const (
	estFieldMargin  = 5   // pixels of the neighbouring tiles that smoothing looks at
	estFieldSigma   = 1.3 // pixels of the pyramid
	estFieldReach   = 4
	estMeasuredPull = 20 // how much more a measured depth counts than an estimate

	estShoreMinZoom = 11
	estCoastMinZoom = 13 // from here the shoreline and docks have an outline
	estDockMinZoom  = 14
)

// depthContoursFt are the depths contour lines are drawn at. The estimate isn't
// good enough for closer ones.
func depthContoursFt(z int) []float64 {
	if z >= 15 {
		return []float64{2, 4, 6, 8, 10, 12, 14, 16, 18, 20, 24, 28, 32, 40, 50, 60}
	}
	if z >= 13 {
		return []float64{3, 6, 9, 12, 15, 18, 24, 30, 45, 60}
	}
	return []float64{6, 12, 18, 30, 60}
}

// Where the bottom is so steep that lines would run together, only these are
// drawn, as on NOAA's charts.
var steepContoursFt = []float64{18, 30, 60}

const estContourApart = 6 // pixels

// contourGap returns how far a depth is from the nearest contour line, in pixels,
// where the bottom slopes that many feet a pixel.
func contourGap(levels []float64, d, slope float64) float64 {
	gap := func(levels []float64) (near, apart float64) {
		near, apart = math.Inf(1), math.Inf(1)
		k, _ := slices.BinarySearch(levels, d)
		if k < len(levels) {
			near = levels[k] - d
		}
		if k > 0 {
			near = min(near, d-levels[k-1])
			if k < len(levels) {
				apart = levels[k] - levels[k-1]
			}
		} else if len(levels) > 0 {
			apart = levels[0]
		}
		return near / slope, apart / slope
	}
	near, apart := gap(levels)
	if apart < estContourApart {
		near, _ = gap(steepContoursFt)
	}
	return near
}

// depthField is the estimate around a tile, smoothed, in the pyramid's pixels.
type depthField struct {
	size  int
	per   float64 // of the pyramid's pixels in one of the tile's
	code  []uint8
	depth []float64 // decimetres; NaN where nothing near has a depth
}

// window reads a tile's part of a pyramid and a margin around it.
func (d *depthPyramid) window(z, x, y int, zoom int) (code []uint8, size int, err error) {
	shift := max(z-zoom, 0)
	inner := max(256>>shift, 1)
	size = inner + 2*estFieldMargin
	code = make([]uint8, size*size)
	x0, y0 := x*256>>shift-estFieldMargin, y*256>>shift-estFieldMargin
	tiles := map[image.Point]*image.Gray{}
	for py := range size {
		for px := range size {
			gx, gy := x0+px, y0+py
			at := image.Pt(gx>>8, gy>>8)
			g, ok := tiles[at]
			if !ok {
				if g, err = d.tile(z-shift, at.X, at.Y); err != nil {
					return nil, 0, err
				}
				tiles[at] = g
			}
			code[py*size+px] = depthCode(g, gx&255, gy&255)
		}
	}
	return code, size, nil
}

func (r *ENCRenderer) depthField(z, x, y int) *depthField {
	d := r.estDepth.current()
	if d == nil {
		return nil
	}
	code, size, err := d.window(z, x, y, d.maxZoom)
	var measured []uint8
	if err == nil && d.measured != nil {
		measured, _, err = d.measured.window(z, x, y, d.maxZoom)
	}
	if err != nil {
		if r.logger != nil {
			r.logger.Warnf("%v", err)
		}
		return nil
	}
	f := &depthField{size: size, per: float64(size-2*estFieldMargin) / 256, code: code}
	sum, weight := make([]float64, size*size), make([]float64, size*size)
	any := false
	for i, c := range code {
		any = any || c != estDepthNoData
		if dm, ok := estimateDM(c); ok {
			sum[i], weight[i] = float64(dm), 1
		}
		if measured != nil && measured[i] <= estDepthMaxDM {
			any = true
			sum[i], weight[i] = estMeasuredPull*float64(measured[i]), estMeasuredPull
			if _, ok := estimateDM(c); !ok {
				f.code[i] = 0 // it's water
			}
		}
	}
	if !any {
		return nil
	}
	blur(sum, size)
	blur(weight, size)
	f.depth = sum
	for i := range sum {
		if weight[i] < 1e-6 {
			f.depth[i] = math.NaN()
		} else {
			f.depth[i] /= weight[i]
		}
	}
	return f
}

// blur smooths a square grid.
func blur(v []float64, size int) {
	var kernel [2*estFieldReach + 1]float64
	total := 0.0
	for i := range kernel {
		d := float64(i - estFieldReach)
		kernel[i] = math.Exp(-d * d / (2 * estFieldSigma * estFieldSigma))
		total += kernel[i]
	}
	tmp := make([]float64, len(v))
	pass := func(src, dst []float64, step, across int) {
		for a := range size {
			for i := range size {
				s := 0.0
				for k, w := range kernel {
					if j := i + k - estFieldReach; j >= 0 && j < size {
						s += w * src[a*across+j*step]
					}
				}
				dst[a*across+i*step] = s / total
			}
		}
	}
	pass(v, tmp, 1, size)
	pass(tmp, v, size, 1)
}

// at returns the depth at a tile pixel's middle, and how much of what's around it
// is water, land and unseen. The shoreline decides about land it knows, so that
// counts as none of them.
func (f *depthField) at(px, py float64) (dm, water, land, unseen float64) {
	sx, sy := (px+0.5)*f.per-0.5+estFieldMargin, (py+0.5)*f.per-0.5+estFieldMargin
	ix, iy := int(math.Floor(sx)), int(math.Floor(sy))
	fx, fy := sx-float64(ix), sy-float64(iy)
	sum, seen := 0.0, 0.0
	for k := range 4 {
		dx, dy := k&1, k>>1
		w := (float64(dx)*fx + float64(1-dx)*(1-fx)) * (float64(dy)*fy + float64(1-dy)*(1-fy))
		i := (iy+dy)*f.size + ix + dx
		switch f.code[i] {
		case estDepthLand:
			land += w
		case estDepthShoreLand:
		case estDepthNoData, estDepthNoData - 1:
			unseen += w
		default:
			water += w
		}
		if d := f.depth[i]; !math.IsNaN(d) && w > 0 {
			sum += w * d
			seen += w
		}
	}
	if seen == 0 {
		return math.NaN(), water, land, unseen
	}
	return sum / seen, water, land, unseen
}

// draw paints the depths, with contour lines. limit is the deepest each pixel can
// be, in decimetres, or nil.
func (f *depthField) draw(dc *gg.Context, z int, limit []uint8, safeDepthM float64, transparentLand bool) {
	const n = 257
	depth := make([]float64, n*n) // feet
	kind := make([]uint8, n*n)
	const nothing, water, land, shore = 0, 1, 2, 3
	for py := range n {
		for px := range n {
			dm, w, l, u := f.at(float64(px), float64(py))
			i := py*n + px
			switch {
			case w == 0 && l == 0 && u == 0:
				kind[i] = shore
			case l > w && l >= u:
				kind[i] = land
			case w >= u:
				kind[i] = water
			}
			if limit != nil {
				dm = min(dm, float64(limit[min(py, 255)*256+min(px, 255)]))
			}
			depth[i] = dm / 10 * feetPerMetre
		}
	}
	levels := depthContoursFt(z)
	for py := range 256 {
		for px := range 256 {
			i := py*n + px
			switch kind[i] {
			case nothing:
				continue
			case land, shore:
				if transparentLand {
					continue
				}
				dc.SetColor(s52LANDA)
				dc.SetPixel(px, py)
				continue
			}
			d := depth[i]
			if math.IsNaN(d) {
				dc.SetColor(s52DEPVS) // water of unknown depth
				dc.SetPixel(px, py)
				continue
			}
			c := estimatedDepthFill(d/feetPerMetre, safeDepthM)
			if gx, gy := depth[i+1]-d, depth[i+n]-d; kind[i+1] == water && kind[i+n] == water {
				if slope := math.Hypot(gx, gy); slope > 1e-4 {
					c = mixColor(c, s52DEPCN, min(1, max(0, 1.1-contourGap(levels, d, slope))))
				}
			}
			dc.SetColor(c)
			dc.SetPixel(px, py)
		}
	}
}

func mixColor(a, b color.RGBA, t float64) color.RGBA {
	mix := func(p, q uint8) uint8 { return uint8(float64(p)*(1-t) + float64(q)*t + 0.5) }
	return color.RGBA{mix(a.R, b.R), mix(a.G, b.G), mix(a.B, b.B), 255}
}

// smoothRocks enlarges a tile of the rocks pyramid without its square pixels.
func (d *estimatedDepth) smoothRocks(z, x, y int) (*image.Gray, error) {
	code, size, err := d.rocks.window(z, x, y, d.rocks.maxZoom)
	if err != nil {
		return nil, err
	}
	f := &depthField{size: size, per: float64(size-2*estFieldMargin) / 256, code: code, depth: make([]float64, len(code))}
	any := false
	for i, c := range code {
		if c == 0 {
			f.depth[i], any = 1, true
		}
	}
	if !any {
		return nil, nil
	}
	out := image.NewGray(image.Rect(0, 0, 256, 256))
	for py := range 256 {
		for px := range 256 {
			if v, _, _, _ := f.at(float64(px), float64(py)); v < 0.5 {
				out.Pix[py*out.Stride+px] = 1
			}
		}
	}
	return out, nil
}

package dbv

import (
	"math"
	"sort"
)

// wgs84E is the eccentricity of the WGS84 ellipsoid. Tiles are cut on the
// ellipsoidal World Mercator grid (EPSG:3395). Reading them as the web's
// spherical Mercator puts everything up to about 0.2 degrees off in latitude.
const wgs84E = 0.0818191908426215

// LonLat converts a tile position to WGS84 degrees.
func (t *Tile) LonLat(p Point) (lon, lat float64) {
	n := math.Exp2(float64(t.Level))
	x := (float64(t.Col) + float64(p.X)/65535) / n
	y := (float64(t.Row) + float64(p.Y)/65535) / n
	m := math.Pi * (2*y - 1) // northing / equatorial radius
	phi := math.Atan(math.Sinh(m))
	for i := 0; i < 6; i++ {
		phi = math.Atan(math.Sinh(m + wgs84E*math.Atanh(wgs84E*math.Sin(phi))))
	}
	return x*360 - 180, phi * 180 / math.Pi
}

// Scale is the chart scale denominator at which one 256 px tile of a level is
// drawn at its natural size on a 96 dpi screen. The file states no scale of its
// own, and this is what its geometry is thinned to.
func Scale(level int) int {
	return int(40075016.686 / 256 / math.Exp2(float64(level)) / 0.000264)
}

// Polygon is an outer ring followed by any holes. Rings aren't closed: the last
// point differs from the first.
type Polygon [][]Point

// Triangles lists an area's triangles, all counter-clockwise.
func (a Area) Triangles() [][3]Point {
	var out [][3]Point
	for _, s := range a.Strips {
		for i := 0; i+2 < len(s); i++ {
			switch p, q, r := s[i], s[i+1], s[i+2]; {
			case cross(p, q, r) > 0:
				out = append(out, [3]Point{p, q, r})
			case cross(p, q, r) < 0:
				out = append(out, [3]Point{p, r, q})
			} // strips are joined with zero-area triangles; skip those
		}
	}
	return out
}

// Polygons joins an area's triangle strips back into outlines. Edges shared by
// two triangles cancel, which leaves the boundary.
func (a Area) Polygons() []Polygon {
	type edge struct{ from, to Point }
	count := map[edge]int{}
	var order []edge
	add := func(p, q Point) {
		if back := (edge{q, p}); count[back] > 0 {
			count[back]--
			return
		}
		e := edge{p, q}
		if _, seen := count[e]; !seen {
			order = append(order, e)
		}
		count[e]++
	}
	for _, t := range a.Triangles() {
		add(t[0], t[1])
		add(t[1], t[2])
		add(t[2], t[0])
	}

	next := map[Point][]Point{}
	for _, e := range order {
		for i := 0; i < count[e]; i++ {
			next[e.from] = append(next[e.from], e.to)
		}
	}
	var outers, holes [][]Point
	emit := func(ring []Point) {
		if ring = dropCollinear(ring); len(ring) < 3 {
			return
		}
		if area2(ring) > 0 {
			outers = append(outers, ring)
		} else {
			holes = append(holes, ring)
		}
	}
	for _, e := range order {
		for len(next[e.from]) > 0 {
			// Walk until stuck, cutting off a ring each time a point repeats so
			// that no ring touches itself.
			path := []Point{e.from}
			at := map[Point]int{e.from: 0}
			for {
				cur := path[len(path)-1]
				out := next[cur]
				if len(out) == 0 {
					break
				}
				to := out[len(out)-1]
				next[cur] = out[:len(out)-1]
				if i, seen := at[to]; seen {
					emit(append([]Point(nil), path[i:]...))
					for _, p := range path[i+1:] {
						delete(at, p)
					}
					path = path[:i+1]
					continue
				}
				at[to] = len(path)
				path = append(path, to)
			}
		}
	}

	polys := make([]Polygon, len(outers))
	for i, o := range outers {
		polys[i] = Polygon{o}
	}
	for _, h := range holes {
		best := -1
		for i, o := range outers {
			if ringInside(h, o) && (best < 0 || area2(o) < area2(outers[best])) {
				best = i
			}
		}
		if best >= 0 {
			polys[best] = append(polys[best], h)
		}
	}
	return polys
}

// SelfCrosses reports whether any two sides of the polygon meet other than at a
// shared corner. Rounding corners to the tile grid makes some slivers overlap, and
// the outline of overlapping triangles crosses itself.
func (p Polygon) SelfCrosses() bool {
	type side struct{ a, b Point }
	var sides []side
	for _, ring := range p {
		for i, a := range ring {
			b := ring[(i+1)%len(ring)]
			if a.X > b.X {
				a, b = b, a
			}
			sides = append(sides, side{a, b})
		}
	}
	sort.Slice(sides, func(i, j int) bool { return sides[i].a.X < sides[j].a.X })
	for i, s := range sides {
		for _, t := range sides[i+1:] {
			if t.a.X > s.b.X {
				break
			}
			if min(s.a.Y, s.b.Y) > max(t.a.Y, t.b.Y) || min(t.a.Y, t.b.Y) > max(s.a.Y, s.b.Y) {
				continue
			}
			c1, c2 := sign(cross(s.a, s.b, t.a)), sign(cross(s.a, s.b, t.b))
			c3, c4 := sign(cross(t.a, t.b, s.a)), sign(cross(t.a, t.b, s.b))
			if c1*c2 > 0 || c3*c4 > 0 {
				continue // one lies wholly to one side of the other
			}
			if c1 == 0 && c2 == 0 {
				// In line: only a problem if they overlap by more than a corner.
				if s.a.X == s.b.X {
					if min(max(s.a.Y, s.b.Y), max(t.a.Y, t.b.Y)) > max(min(s.a.Y, s.b.Y), min(t.a.Y, t.b.Y)) {
						return true
					}
				} else if min(s.b.X, t.b.X) > max(s.a.X, t.a.X) {
					return true
				}
				continue
			}
			if s.a != t.a && s.a != t.b && s.b != t.a && s.b != t.b {
				return true
			}
		}
	}
	return false
}

func sign(v int64) int {
	switch {
	case v > 0:
		return 1
	case v < 0:
		return -1
	}
	return 0
}

func cross(a, b, c Point) int64 {
	return (int64(b.X)-int64(a.X))*(int64(c.Y)-int64(a.Y)) - (int64(b.Y)-int64(a.Y))*(int64(c.X)-int64(a.X))
}

// area2 is twice the signed area; positive is counter-clockwise.
func area2(ring []Point) int64 {
	var s int64
	for i, p := range ring {
		q := ring[(i+1)%len(ring)]
		s += int64(p.X)*int64(q.Y) - int64(q.X)*int64(p.Y)
	}
	return s
}

func dropCollinear(ring []Point) []Point {
	for changed := true; changed && len(ring) >= 3; {
		changed = false
		out := ring[:0:0]
		for i, p := range ring {
			prev := ring[(i+len(ring)-1)%len(ring)]
			if len(out) > 0 {
				prev = out[len(out)-1]
			}
			if cross(prev, p, ring[(i+1)%len(ring)]) == 0 {
				changed = true
				continue
			}
			out = append(out, p)
		}
		ring = out
	}
	return ring
}

// ringInside reports whether ring h lies in ring o, judged by the first point of
// h that isn't also a corner of o.
func ringInside(h, o []Point) bool {
	corner := map[Point]bool{}
	for _, p := range o {
		corner[p] = true
	}
	for _, p := range h {
		if corner[p] {
			continue
		}
		in := false
		for i, j := 0, len(o)-1; i < len(o); j, i = i, i+1 {
			a, b := o[i], o[j]
			if (a.Y > p.Y) != (b.Y > p.Y) {
				x := (float64(b.X)-float64(a.X))*(float64(p.Y)-float64(a.Y))/(float64(b.Y)-float64(a.Y)) + float64(a.X)
				if float64(p.X) < x {
					in = !in
				}
			}
		}
		return in
	}
	return false
}

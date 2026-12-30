// Package dbv reads MapMedia ".dbv" vector charts.
//
// A .dbv is a SQLite database holding a pyramid of pre-cut vector tiles. The
// format has no public description; doc.md records what was worked out from a
// real file, and this package is the executable version of it.
package dbv

import (
	"bytes"
	"compress/zlib"
	"context"
	"database/sql"
	"encoding/binary"
	"errors"
	"fmt"
	"io"
	"math"
	"net/url"
	"strings"
	"unicode/utf16"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// maxTileBytes bounds one decompressed tile, so a corrupt file can't exhaust
// memory. Real ones are well under 1 MB.
const maxTileBytes = 64 << 20

// File is an open .dbv chart.
type File struct {
	db *sql.DB
}

// Open opens a .dbv read-only and checks that it has the expected tables.
func Open(path string) (*File, error) {
	u := url.URL{Scheme: "file", Opaque: (&url.URL{Path: path}).EscapedPath(), RawQuery: "mode=ro&immutable=1"}
	db, err := sql.Open("sqlite", u.String())
	if err != nil {
		return nil, err
	}
	var n int
	err = db.QueryRow(`SELECT count(*) FROM sqlite_master WHERE type='table'
		AND name IN ('MX_RCL','S57_OBJECTS','BRUT_S52_FIELDS')`).Scan(&n)
	if err == nil && n != 3 {
		err = errors.New("not a MapMedia vector chart")
	}
	if err != nil {
		_ = db.Close()
		return nil, fmt.Errorf("dbv: %w", err)
	}
	return &File{db: db}, nil
}

// Close releases the file.
func (f *File) Close() error { return f.db.Close() }

// MaxLevel returns the most detailed tile level in the file.
func (f *File) MaxLevel(ctx context.Context) (int, error) {
	var l sql.NullInt64
	if err := f.db.QueryRowContext(ctx, `SELECT max(l) FROM MX_RCL`).Scan(&l); err != nil {
		return 0, err
	}
	if !l.Valid || l.Int64 < 0 || l.Int64 > 24 {
		return 0, errors.New("dbv: no usable tiles")
	}
	return int(l.Int64), nil
}

// Object is an S-57 object: its class acronym and decoded attributes.
type Object struct {
	Class string
	Attrs map[string]any // float64, int or string
}

// Objects returns every S-57 object in the file, by the id tiles refer to.
func (f *File) Objects(ctx context.Context) (map[int64]Object, error) {
	fields, err := f.fields(ctx)
	if err != nil {
		return nil, err
	}
	rows, err := f.db.QueryContext(ctx, `SELECT OBJ_ID, FEATURE FROM S57_OBJECTS`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[int64]Object{}
	for rows.Next() {
		var id int64
		var blob []byte
		if err := rows.Scan(&id, &blob); err != nil {
			return nil, err
		}
		o, err := decodeObject(blob, fields)
		if err != nil {
			return nil, fmt.Errorf("dbv: object %d: %w", id, err)
		}
		out[id] = o
	}
	return out, rows.Err()
}

type field struct{ name, typ string }

// fields lists each class's attributes in alphabetical order, which is the order
// the presence bits of an object refer to.
func (f *File) fields(ctx context.Context) (map[string][]field, error) {
	rows, err := f.db.QueryContext(ctx, `SELECT OBJ_CLASS, COLUMN_NAME, TYPE FROM BRUT_S52_FIELDS
		ORDER BY OBJ_CLASS, COLUMN_NAME`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	out := map[string][]field{}
	for rows.Next() {
		var class, name, typ string
		if err := rows.Scan(&class, &name, &typ); err != nil {
			return nil, err
		}
		class = strings.ToUpper(class)
		out[class] = append(out[class], field{name, typ})
	}
	return out, rows.Err()
}

func decodeObject(blob []byte, fields map[string][]field) (Object, error) {
	r := &reader{b: blob}
	o := Object{Class: r.str(), Attrs: map[string]any{}}
	present := r.u64()
	r.u64() // the object id again
	for i, fd := range fields[strings.ToUpper(o.Class)] {
		if i > 63 || present&(1<<uint(i)) == 0 {
			continue
		}
		switch fd.typ {
		case "System.Double":
			o.Attrs[fd.name] = math.Float64frombits(r.u64())
		case "System.Int32":
			o.Attrs[fd.name] = int(int32(r.u32()))
		case "System.String":
			o.Attrs[fd.name] = r.str()
		default:
			return o, fmt.Errorf("unknown attribute type %q", fd.typ)
		}
	}
	return o, r.err
}

// Point is a position within a tile: 0..65535 east from its west edge and north
// from its south edge.
type Point struct{ X, Y uint16 }

// Area is a filled object, as triangle strips.
type Area struct {
	ID     int64
	Strips [][]Point
	// Depth is the shading code of a depth area, nil for other areas. See
	// DepthShelf and DepthDeep.
	Depth *[2]byte
}

// Line is one polyline of an object.
type Line struct {
	ID     int64
	Points []Point
}

// Mark is a point object.
type Mark struct {
	ID int64
	At Point
}

// Text is a placed label.
type Text struct {
	ID   int64
	At   Point
	Text string
}

// Depth is a number printed on the chart, in whole metres: a sounding when its ID
// isn't among the file's objects, otherwise the label of that contour or
// obstruction.
type Depth struct {
	ID     int64
	At     Point
	Metres int
}

// Tile is one decoded tile.
type Tile struct {
	Level, Row, Col int
	Areas           []Area
	Lines           []Line
	Marks           []Mark
	Texts           []Text
	Depths          []Depth
}

// EachTile decodes every tile of a level in turn. It stops at the first error,
// including one returned by fn.
func (f *File) EachTile(ctx context.Context, level int, fn func(*Tile) error) error {
	rows, err := f.db.QueryContext(ctx, `SELECT r, c, Datablob FROM MX_RCL WHERE l = ?`, level)
	if err != nil {
		return err
	}
	defer rows.Close()
	for rows.Next() {
		var row, col int
		var blob []byte
		if err := rows.Scan(&row, &col, &blob); err != nil {
			return err
		}
		raw, err := inflate(blob)
		if err != nil {
			return fmt.Errorf("dbv: tile %d/%d/%d: %w", level, row, col, err)
		}
		t, err := decodeTile(raw)
		if err != nil {
			return fmt.Errorf("dbv: tile %d/%d/%d: %w", level, row, col, err)
		}
		t.Level, t.Row, t.Col = level, row, col
		if err := fn(t); err != nil {
			return err
		}
	}
	return rows.Err()
}

// inflate undoes the storage wrapper: a uint32 uncompressed size, then zlib data.
func inflate(blob []byte) ([]byte, error) {
	if len(blob) < 4 {
		return nil, io.ErrUnexpectedEOF
	}
	zr, err := zlib.NewReader(bytes.NewReader(blob[4:]))
	if err != nil {
		return nil, err
	}
	defer zr.Close()
	raw, err := io.ReadAll(io.LimitReader(zr, maxTileBytes+1))
	if err != nil {
		return nil, err
	}
	if len(raw) > maxTileBytes {
		return nil, errors.New("tile too large")
	}
	return raw, nil
}

// decodeTile reads one tile. See doc.md for the layout.
func decodeTile(b []byte) (*Tile, error) {
	r := &reader{b: b}
	t := &Tile{}
	r.skip(5) // version, checksum

	// Vertex pool shared by all the areas.
	n := int(r.u32())
	if n%2 != 0 || !r.has(2*n) {
		return nil, errors.New("bad vertex count")
	}
	pool := make([]Point, n/2)
	for i := range pool {
		pool[i] = r.point()
	}

	// Three groups of areas, differing in the style that follows each group:
	// pattern fills, plain fills, and depth areas.
	for sec := 0; sec < 3; sec++ {
		for g := int(r.u16()); g > 0 && r.err == nil; g-- {
			first := len(t.Areas)
			for o := int(r.u16()); o > 0 && r.err == nil; o-- {
				a := Area{ID: int64(r.u64())}
				prev := -1
				for k := int(r.u16()); k > 0 && r.err == nil; k-- {
					// Offsets count single values, so they are twice the point
					// index. A few tiles that are all ice have them one too high,
					// which the halving absorbs.
					off := int(r.u16())
					if off/2 > len(pool) || off/2 < prev {
						return nil, errors.New("bad strip offset")
					}
					if prev >= 0 {
						a.Strips = append(a.Strips, pool[prev:off/2])
					}
					prev = off / 2
				}
				t.Areas = append(t.Areas, a)
			}
			if sec < 2 {
				r.skip(6)
				continue
			}
			r.skip(5)
			code := [2]byte{r.u8(), r.u8()}
			for i := first; i < len(t.Areas); i++ {
				t.Areas[i].Depth = &code
			}
		}
	}

	// Three groups of lines: symbolised, plain and dashed.
	for _, style := range []int{6, 7, 8} {
		for g := int(r.u16()); g > 0 && r.err == nil; g-- {
			for o := int(r.u16()); o > 0 && r.err == nil; o-- {
				id := int64(r.u64())
				for k := int(r.u16()); k > 0 && r.err == nil; k-- {
					m := int(r.u16())
					if !r.has(4 * m) {
						return nil, io.ErrUnexpectedEOF
					}
					pts := make([]Point, m)
					for i := range pts {
						pts[i] = r.point()
					}
					t.Lines = append(t.Lines, Line{ID: id, Points: pts})
				}
			}
			r.skip(style)
		}
	}

	// Light sectors and arcs, then symbols, then rotated symbols.
	for k := int(r.u16()); k > 0 && r.err == nil; k-- {
		id := int64(r.u64())
		r.skip(9)
		t.Marks = append(t.Marks, Mark{ID: id, At: r.point()})
		r.skip(1)
	}
	for _, style := range []int{8, 9} {
		for k := r.u32(); k > 0 && r.err == nil; k-- {
			at := r.point()
			r.skip(1)
			t.Marks = append(t.Marks, Mark{ID: int64(r.u64()), At: at})
			r.skip(style)
		}
	}

	// Always zero in the file this was worked out from: probably empty sections.
	if a, b, c := r.u8(), r.u8(), r.u8(); a|b|c != 0 {
		return nil, errors.New("unknown section before the labels")
	}
	for k := r.varint(); k > 0 && r.err == nil; k-- {
		tx := Text{At: r.point()}
		r.skip(1)
		tx.ID = int64(r.u64())
		r.skip(6)
		s := make([]uint16, r.varint()/2)
		for i := range s {
			s[i] = r.u16()
		}
		tx.Text = string(utf16.Decode(s))
		r.skip(7)
		t.Texts = append(t.Texts, tx)
	}
	for k := r.u32(); k > 0 && r.err == nil; k-- {
		d := Depth{At: r.point()}
		r.skip(1)
		d.ID = int64(r.u64())
		r.skip(5)
		d.Metres = int(r.u16())
		t.Depths = append(t.Depths, d)
	}
	if r.err != nil {
		return nil, r.err
	}
	// The rest is padding. Anything else means the layout was misread.
	if len(bytes.Trim(r.b[r.p:], "\x00")) != 0 {
		return nil, errors.New("unread data at the end of the tile")
	}
	return t, nil
}

// reader is a little-endian cursor that remembers its first error and then
// returns zeros, so counts read after a failure end their loops.
type reader struct {
	b   []byte
	p   int
	err error
}

func (r *reader) has(n int) bool { return r.err == nil && n >= 0 && n <= len(r.b)-r.p }

func (r *reader) take(n int) []byte {
	if !r.has(n) {
		if r.err == nil {
			r.err = io.ErrUnexpectedEOF
		}
		return nil
	}
	s := r.b[r.p : r.p+n]
	r.p += n
	return s
}

func (r *reader) skip(n int) { r.take(n) }

func (r *reader) u8() byte {
	if s := r.take(1); s != nil {
		return s[0]
	}
	return 0
}

func (r *reader) u16() uint16 {
	if s := r.take(2); s != nil {
		return binary.LittleEndian.Uint16(s)
	}
	return 0
}

func (r *reader) u32() uint32 {
	if s := r.take(4); s != nil {
		return binary.LittleEndian.Uint32(s)
	}
	return 0
}

func (r *reader) u64() uint64 {
	if s := r.take(8); s != nil {
		return binary.LittleEndian.Uint64(s)
	}
	return 0
}

func (r *reader) point() Point { return Point{X: r.u16(), Y: r.u16()} }

// varint reads .NET's 7-bit encoded length, bounded by the data that is left.
func (r *reader) varint() int {
	v := 0
	for shift := 0; shift < 28; shift += 7 {
		c := r.u8()
		v |= int(c&0x7f) << shift
		if c&0x80 == 0 {
			if v > len(r.b)-r.p && r.err == nil {
				r.err = io.ErrUnexpectedEOF
			}
			if r.err != nil {
				return 0
			}
			return v
		}
	}
	r.err = errors.New("bad length")
	return 0
}

func (r *reader) str() string { return string(r.take(r.varint())) }

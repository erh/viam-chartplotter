// Package dbvtest writes small synthetic .dbv charts for tests, so that no
// licensed chart data has to live in the repository.
package dbvtest

import (
	"bytes"
	"compress/zlib"
	"database/sql"
	"encoding/binary"
	"math"
	"unicode/utf16"

	_ "modernc.org/sqlite" // database/sql driver "sqlite"
)

// Object ids used by Tile and Write.
const (
	DeepID, LandID, ShelfID, ContourID, WreckID, LightID, TownID, SoundingID = 11, 12, 13, 14, 15, 16, 17, 99
)

type buf struct{ bytes.Buffer }

func (b *buf) le(vs ...any) *buf {
	for _, v := range vs {
		_ = binary.Write(b, binary.LittleEndian, v)
	}
	return b
}

func (b *buf) str(s string) *buf {
	b.WriteByte(byte(len(s)))
	b.WriteString(s)
	return b
}

// Tile encodes a tile whose west half is deep water with a square island in it,
// and whose east half is shelf, with a contour between them.
func Tile() []byte {
	b := &buf{}
	b.Write([]byte{3, 1, 2, 3, 4}) // version, checksum
	pool := []uint16{
		// Deep water around the island, as one strip going round it.
		0, 0, 10000, 10000, 32768, 0, 20000, 10000, 32768, 65535, 20000, 20000, 0, 65535, 10000, 20000, 0, 0, 10000, 10000,
		// The island.
		10000, 10000, 20000, 10000, 10000, 20000, 20000, 20000,
		// Shelf.
		32768, 0, 65535, 0, 32768, 65535, 65535, 65535,
	}
	b.le(uint32(len(pool)), pool)
	color := []byte{0x2a, 0, 0xe6, 0x32, 0xff}
	area := func(id int64, from, to uint16) { b.le(uint16(1), id, uint16(2), from, to) }

	b.le(uint16(0)) // pattern fills
	b.le(uint16(1)) // plain fills
	area(LandID, 20, 28)
	b.le(byte(0x15), color)
	b.le(uint16(2)) // depth areas
	area(DeepID, 0, 20)
	b.le(color, byte(0xfa), byte(0xff))
	area(ShelfID, 28, 36)
	b.le(color, byte(0x32), byte(0xfa))

	b.le(uint16(0)) // symbolised lines
	b.le(uint16(1), uint16(1), int64(ContourID), uint16(1), uint16(2), []uint16{32768, 0, 32768, 65535})
	b.le(byte(3), color, byte(0))
	b.le(uint16(0)) // dashed lines

	b.le(uint16(1), int64(LightID), make([]byte, 9), []uint16{30000, 30000}, byte(0)) // light sectors
	b.le(uint32(1), []uint16{40000, 40000}, byte(0), int64(WreckID), make([]byte, 8)) // symbols
	b.le(uint32(1), []uint16{30000, 30000}, byte(0), int64(LightID), make([]byte, 9)) // rotated symbols
	b.Write([]byte{0, 0, 0})
	name := utf16.Encode([]rune("Nassau"))
	b.WriteByte(1)
	b.le([]uint16{500, 600}, byte(0), int64(TownID), make([]byte, 6), byte(2*len(name)), name, make([]byte, 7))
	b.le(uint32(2))
	b.le([]uint16{50000, 50000}, byte(0), int64(SoundingID), make([]byte, 5), uint16(18))
	b.le([]uint16{32768, 9000}, byte(0), int64(ContourID), make([]byte, 5), uint16(200))
	b.Write(make([]byte, 40)) // padding
	return b.Bytes()
}

// Write creates a chart at path with Tile at one place of level 8, and a decoy
// at a coarser level.
func Write(path string, row, col int) error {
	db, err := sql.Open("sqlite", path)
	if err != nil {
		return err
	}
	defer db.Close()
	for _, q := range []string{
		`CREATE TABLE MX_RCL (r bigint, c bigint, l tinyint, Datablob blob, PRIMARY KEY (r,c,l))`,
		`CREATE TABLE S57_OBJECTS (OBJ_ID bigint, CHART_FID int, FEATURE Image, PRIMARY KEY (OBJ_ID,CHART_FID))`,
		`CREATE TABLE BRUT_S52_FIELDS (OBJ_CLASS varchar COLLATE NOCASE, COLUMN_NAME varchar COLLATE NOCASE, TYPE varchar)`,
		`INSERT INTO BRUT_S52_FIELDS VALUES ('DEPARE','DRVAL1','System.Double'), ('DEPARE','DRVAL2','System.Double'),
			('DEPCNT','VALDCO','System.Double'), ('DEPCNT','OBJL','System.Int32'),
			('WRECKS','OBJNAM','System.String'), ('WRECKS','CATWRK','System.Int32'), ('WRECKS','VALSOU','System.Double')`,
	} {
		if _, err := db.Exec(q); err != nil {
			return err
		}
	}

	raw := Tile()
	var z buf
	z.le(uint32(len(raw)))
	zw := zlib.NewWriter(&z)
	if _, err := zw.Write(raw); err != nil {
		return err
	}
	if err := zw.Close(); err != nil {
		return err
	}
	for level, at := range map[int][2]int{8: {row, col}, 3: {0, 0}} {
		if _, err := db.Exec(`INSERT INTO MX_RCL VALUES (?,?,?,?)`, at[0], at[1], level, z.Bytes()); err != nil {
			return err
		}
	}

	// Attributes are present when their bit is set, in alphabetical order.
	for id, o := range map[int64]struct {
		class   string
		present uint64
		attrs   func(*buf)
	}{
		DeepID:  {"DEPARE", 0b11, func(b *buf) { b.le(math.Float64bits(200), math.Float64bits(500)) }},
		ShelfID: {"DEPARE", 0b11, func(b *buf) { b.le(math.Float64bits(0), math.Float64bits(200)) }},
		LandID:  {class: "LNDARE"},
		LightID: {class: "LIGHTS"}, TownID: {class: "BUAARE"},
		ContourID: {"DEPCNT", 0b11, func(b *buf) { b.le(int32(43), math.Float64bits(200)) }},
		WreckID:   {"WRECKS", 0b11, func(b *buf) { b.le(int32(2)).str("Sapona") }},
	} {
		var b buf
		b.str(o.class).le(o.present, id)
		if o.attrs != nil {
			o.attrs(&b)
		}
		b.Write(make([]byte, 20))
		if _, err := db.Exec(`INSERT INTO S57_OBJECTS VALUES (?,1,?)`, id, b.Bytes()); err != nil {
			return err
		}
	}
	return nil
}

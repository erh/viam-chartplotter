package dbv

import (
	"testing"

	"go.viam.com/test"

	"github.com/erh/viam-chartplotter/mapdata/dbv/dbvtest"
)

// A damaged tile must be an error: never a panic, and never a partial tile that
// looks fine.
func TestDecodeDamagedTile(t *testing.T) {
	raw := dbvtest.Tile()
	end := len(raw) - 40 // padding
	for n := 0; n < end; n++ {
		_, err := decodeTile(raw[:n])
		test.That(t, err, test.ShouldNotBeNil)
	}
	for i := range raw {
		bad := append([]byte(nil), raw...)
		bad[i] ^= 0xff
		_, _ = decodeTile(bad)
	}
	_, err := decodeTile(append(raw[:end:end], 1))
	test.That(t, err, test.ShouldNotBeNil)
}

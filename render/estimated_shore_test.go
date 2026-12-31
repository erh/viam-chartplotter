package render

import (
	"bytes"
	"image"
	"image/color"
	"testing"
)

func TestBasinsAreWater(t *testing.T) {
	// An island with a basin cut into its south side, in tile pixels with north up.
	project := func(lon, lat float64) (float64, float64) { return lon, 256 - lat }
	island := [][]float64{
		{40, 60}, {110, 60}, {110, 140}, {150, 140}, {150, 60}, {220, 60}, {220, 200}, {40, 200}, {40, 60},
	}
	backwards := make([][]float64, len(island))
	for i, c := range island {
		backwards[len(island)-1-i] = c
	}
	land := image.NewGray(image.Rect(0, 0, 256, 256))
	copy(land.Pix, bytes.Repeat([]byte{estDepthLand}, len(land.Pix)))
	const depth = 23
	land.SetGray(130, 140, color.Gray{Y: depth})

	for name, line := range map[string][][]float64{
		"island": landOnLeft(island),
		// Part of a bigger island's shore, which isn't closed.
		"open line":        island[:len(island)-1],
		"island backwards": landOnLeft(backwards),
	} {
		t.Run(name, func(t *testing.T) {
			got := markBasins(land, shoreSegments([][][]float64{line}, project, 120), 120)
			for _, c := range []struct {
				what   string
				px, py int
				want   uint8
			}{
				{"in the basin", 130, 150, estDepthShore},
				{"an estimate in the basin", 130, 140, depth},
				{"on the island", 80, 100, estDepthLand},
				{"on the island beside the basin", 105, 150, estDepthLand},
				{"a rock off the shore", 130, 235, estDepthLand},
				{"a rock off the far side", 20, 100, estDepthLand},
			} {
				if v := depthCode(got, c.px, c.py); v != c.want {
					t.Errorf("%s: got %d, want %d", c.what, v, c.want)
				}
			}
		})
	}
	if v := depthCode(land, 130, 150); v != estDepthLand {
		t.Errorf("the loaded tile changed: got %d", v)
	}
}

func TestBasinFill(t *testing.T) {
	dir := t.TempDir()
	writeEstimate(t, dir, "one", 14, 4695, 7030, func(px, _ int) uint8 {
		if px < 128 {
			return estDepthShore
		}
		return estDepthLand
	})
	r := &ENCRenderer{}
	if err := r.SetEstimatedDepthDir(dir); err != nil {
		t.Fatal(err)
	}
	img := renderFills(t, r, 14, 4695, 7030, RenderOptions{})
	if !isColor(img, 50, 50, s52DEPVS) || !isColor(img, 52, 52, s52DEPCN) || !isColor(img, 200, 50, s52LANDA) {
		t.Errorf("got %v, %v, %v", img.At(50, 50), img.At(52, 52), img.At(200, 50))
	}
}

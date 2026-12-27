package imagelimit

import (
	"image"
	"math"
	"testing"
)

func TestDecodable(t *testing.T) {
	for _, tc := range []struct {
		width, height int
		want          bool
	}{
		{1, 1, true},
		{0, 1, false},
		{1, 0, false},
		{-1, -1, false},
		{10_000, 5_000, true},
		{10_000, 5_001, false},
		{65_535, 1, true},
		{65_536, 1, false},
		{1, 65_536, false},
		{math.MaxInt32, math.MaxInt32, false},
	} {
		if got := Decodable(image.Config{Width: tc.width, Height: tc.height}); got != tc.want {
			t.Errorf("Decodable(%dx%d) = %v, want %v", tc.width, tc.height, got, tc.want)
		}
	}
}

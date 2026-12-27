// Package imagelimit bounds the images that zut decodes in memory.
package imagelimit

import "image"

// A tiny file can declare huge dimensions. These limits leave room for
// 48-megapixel photos and long page captures. The side matters on its own,
// because scaling needs memory for every source row.
const (
	maxPixels = 50_000_000
	maxSide   = 65_535
)

// Decodable reports whether an image with this header is safe to decode.
func Decodable(cfg image.Config) bool {
	return cfg.Width > 0 && cfg.Height > 0 &&
		cfg.Width <= maxSide && cfg.Height <= maxSide &&
		int64(cfg.Width)*int64(cfg.Height) <= maxPixels
}

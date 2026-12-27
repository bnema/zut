package provider

import (
	"bytes"
	"encoding/base64"
	"fmt"
	"image"
	"image/color"
	"image/jpeg"
	"image/png"

	"github.com/bnema/zut/packages/internal/imagelimit"
	xdraw "golang.org/x/image/draw"

	// With JPEG and PNG above, these register every format Anthropic accepts.
	_ "image/gif"

	_ "golang.org/x/image/webp"
)

// anthMaxImageSide is Anthropic's per-image dimension cap when a
// request contains more than one image. Single-image requests are
// allowed up to 8000 px, but zut conversations routinely include
// multiple images (a screenshot here, a tool result image there)
// so we always normalise down to the stricter limit. 2000 px on the
// longest side is well below their cap and still readable for the
// kinds of screenshots / charts the model usually consumes.
const anthMaxImageSide = 2000

// anthMaxImageBase64 caps the base64 size of one image. Amazon Bedrock allows
// 5 MB and the Claude API 10 MB; the stricter limit fits both, and the model
// downsamples larger images anyway. Pixel dimensions do not bound this size: a
// 16-bit PNG screenshot can exceed 10 MB within anthMaxImageSide.
const anthMaxImageBase64 = 5_000_000

const anthJPEGQuality = 85

// anthSniffImageMIME returns the media type implied by an image's
// leading magic bytes, independent of any declared type or stdlib
// decoder registration. Returns "" when the signature is unrecognized,
// leaving the caller's declared MIME untouched.
func anthSniffImageMIME(data []byte) string {
	switch {
	case len(data) >= 8 && bytes.Equal(data[:8], []byte{0x89, 'P', 'N', 'G', 0x0D, 0x0A, 0x1A, 0x0A}):
		return "image/png"
	case len(data) >= 3 && data[0] == 0xFF && data[1] == 0xD8 && data[2] == 0xFF:
		return "image/jpeg"
	case len(data) >= 6 && (bytes.Equal(data[:6], []byte("GIF87a")) || bytes.Equal(data[:6], []byte("GIF89a"))):
		return "image/gif"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	}
	return ""
}

// anthFitImage returns an image that respects Anthropic's per-image dimension
// and size caps, with the media type of its actual bytes. An image within both
// caps is returned unchanged. It runs on every outbound request, so an oversized
// image already stored in a transcript cannot block its session.
//
// ok is false when the header is unreadable or a needed reduction is unsafe or
// fails. The caller must not send the image: Anthropic would reject the whole
// request, and every later one that carries the same transcript. Pixel data of
// an image within both caps is not checked, because decoding it is expensive.
func anthFitImage(data []byte, mime string) (out []byte, outMIME string, ok bool) {
	// Callers and stored transcripts can mislabel images (a .png that is
	// really JPEG), and Anthropic rejects a type that disagrees with the bytes.
	if real := anthSniffImageMIME(data); real != "" {
		mime = real
	}
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil || cfg.Width <= 0 || cfg.Height <= 0 {
		return data, mime, false
	}
	if cfg.Width <= anthMaxImageSide && cfg.Height <= anthMaxImageSide && anthImageSizeFits(data, anthMaxImageBase64) {
		return data, mime, true
	}
	if !imagelimit.Decodable(cfg) {
		return data, mime, false
	}
	if reduced, reducedMIME, ok := anthReduceImage(data, anthMaxImageBase64); ok {
		return reduced, reducedMIME, true
	}
	return data, mime, false
}

// anthReduceImage re-encodes an image within anthMaxImageSide and maxBase64.
// Only the first frame of an animated GIF is kept.
func anthReduceImage(data []byte, maxBase64 int) (out []byte, mime string, ok bool) {
	src, format, err := image.Decode(bytes.NewReader(data))
	// A GIF can hold an empty frame in a canvas that is not empty.
	if err != nil || src.Bounds().Empty() {
		return nil, "", false
	}
	side := min(anthMaxImageSide, max(src.Bounds().Dx(), src.Bounds().Dy()))
	// Drawing into RGBA reduces 16-bit channels to 8 bits before encoding.
	scaled := anthScaleImage(src, side)
	if format != "jpeg" {
		var buf bytes.Buffer
		if err := png.Encode(&buf, scaled); err != nil {
			return nil, "", false
		}
		if anthImageSizeFits(buf.Bytes(), maxBase64) {
			return buf.Bytes(), "image/png", true
		}
	}
	// JPEG drops transparency but keeps far more detail than a smaller PNG.
	for {
		var buf bytes.Buffer
		if err := jpeg.Encode(&buf, anthFlattenImage(scaled), &jpeg.Options{Quality: anthJPEGQuality}); err != nil {
			return nil, "", false
		}
		if anthImageSizeFits(buf.Bytes(), maxBase64) {
			return buf.Bytes(), "image/jpeg", true
		}
		if side /= 2; side == 0 {
			return nil, "", false
		}
		scaled = anthScaleImage(src, side)
	}
}

func anthImageSizeFits(data []byte, maxBase64 int) bool {
	return base64.StdEncoding.EncodedLen(len(data)) <= maxBase64
}

// anthScaleImage draws src with its longest side at side pixels, using
// Catmull-Rom (a good balance of quality and speed for downscaling).
func anthScaleImage(src image.Image, side int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	longest := max(w, h)
	dst := image.NewRGBA(image.Rect(0, 0, max(1, w*side/longest), max(1, h*side/longest)))
	if side == longest {
		xdraw.Draw(dst, dst.Bounds(), src, src.Bounds().Min, xdraw.Src)
		return dst
	}
	xdraw.CatmullRom.Scale(dst, dst.Bounds(), src, src.Bounds(), xdraw.Over, nil)
	return dst
}

// anthFlattenImage puts img on white, because JPEG has no transparency.
func anthFlattenImage(img *image.RGBA) image.Image {
	if img.Opaque() {
		return img
	}
	dst := image.NewRGBA(img.Bounds())
	xdraw.Draw(dst, dst.Bounds(), image.NewUniform(color.White), image.Point{}, xdraw.Src)
	xdraw.Draw(dst, dst.Bounds(), img, img.Bounds().Min, xdraw.Over)
	return dst
}

// anthOmittedImageText replaces an image that anthFitImage refused.
func anthOmittedImageText(data []byte, mime string) string {
	return fmt.Sprintf("[image omitted: %s, %d bytes, unreadable or too large to send]", mime, len(data))
}

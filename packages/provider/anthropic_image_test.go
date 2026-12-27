package provider

import (
	"bytes"
	"encoding/base64"
	"encoding/json"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand"
	"strings"
	"testing"
)

func makeRect(w, h int) image.Image {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	// Fill with a recognisable colour so a buggy resize that goes
	// transparent or zero-size is obvious.
	c := color.RGBA{R: 80, G: 200, B: 120, A: 255}
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.Set(x, y, c)
		}
	}
	return img
}

func encodePNG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := png.Encode(&buf, img); err != nil {
		t.Fatalf("encode png: %v", err)
	}
	return buf.Bytes()
}

func encodeJPEG(t *testing.T, img image.Image) []byte {
	t.Helper()
	var buf bytes.Buffer
	if err := jpeg.Encode(&buf, img, &jpeg.Options{Quality: 90}); err != nil {
		t.Fatalf("encode jpeg: %v", err)
	}
	return buf.Bytes()
}

func decodeConfig(t *testing.T, data []byte) image.Config {
	t.Helper()
	cfg, _, err := image.DecodeConfig(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("decode config: %v", err)
	}
	return cfg
}

func TestAnthFitImage_PassesThroughWhenSmall(t *testing.T) {
	src := encodePNG(t, makeRect(800, 600))
	out, mime, ok := anthFitImage(src, "image/png")
	if !ok {
		t.Fatal("valid image was refused")
	}
	if !bytes.Equal(out, src) {
		t.Errorf("small image was rewritten; expected pass-through")
	}
	if mime != "image/png" {
		t.Errorf("mime changed unexpectedly: %s", mime)
	}
}

func TestAnthFitImage_CorrectsMislabeledMimeWhenSmall(t *testing.T) {
	// A JPEG that fits within the cap but is wrongly declared as PNG.
	// Anthropic 400s on the mismatch, so the builder must rewrite the
	// declared media type to match the bytes even without resizing.
	src := encodeJPEG(t, makeRect(800, 600))
	out, mime, ok := anthFitImage(src, "image/png")
	if !ok {
		t.Fatal("valid image was refused")
	}
	if !bytes.Equal(out, src) {
		t.Errorf("small image bytes were rewritten; expected pass-through")
	}
	if mime != "image/jpeg" {
		t.Errorf("mislabeled mime not corrected: got %s want image/jpeg", mime)
	}
}

func TestAnthBuildToolResultContent_RepairsMislabeledImageOnResume(t *testing.T) {
	// Simulates continuing a session whose transcript already carries a
	// tool_result image with the wrong declared media type (.png name,
	// JPEG bytes). The outbound request builder must rewrite the media
	// type to match the bytes so Anthropic accepts the resumed request.
	jpegBytes := encodeJPEG(t, makeRect(64, 64))
	blocks := []Content{
		TextBlock{Text: "screenshot"},
		ImageBlock{MimeType: "image/png", Data: jpegBytes},
	}
	raw, err := anthBuildToolResultContent(blocks)
	if err != nil {
		t.Fatalf("build tool result: %v", err)
	}
	if !bytes.Contains(raw, []byte(`"media_type":"image/jpeg"`)) {
		t.Fatalf("media type not repaired in outbound request: %s", raw)
	}
	if bytes.Contains(raw, []byte(`"media_type":"image/png"`)) {
		t.Fatalf("stale image/png media type still present: %s", raw)
	}
}

func TestAnthFitImage_DownscalesWhenTooWide(t *testing.T) {
	src := encodePNG(t, makeRect(4000, 1000))
	out, mime, ok := anthFitImage(src, "image/png")
	if !ok {
		t.Fatal("valid image was refused")
	}
	if bytes.Equal(out, src) {
		t.Fatalf("image was not resized")
	}
	if mime != "image/png" {
		t.Errorf("mime changed: %s", mime)
	}
	cfg := decodeConfig(t, out)
	if cfg.Width != anthMaxImageSide {
		t.Errorf("width: got %d want %d", cfg.Width, anthMaxImageSide)
	}
	// Aspect ratio preserved: 4000:1000 -> 2000:500.
	if cfg.Height != 500 {
		t.Errorf("height: got %d want 500", cfg.Height)
	}
}

func TestAnthFitImage_DownscalesWhenTooTall(t *testing.T) {
	src := encodePNG(t, makeRect(1500, 6000))
	out, _, ok := anthFitImage(src, "image/png")
	if !ok {
		t.Fatal("valid image was refused")
	}
	cfg := decodeConfig(t, out)
	if cfg.Height != anthMaxImageSide {
		t.Errorf("height: got %d want %d", cfg.Height, anthMaxImageSide)
	}
	// 1500:6000 -> 500:2000.
	if cfg.Width != 500 {
		t.Errorf("width: got %d want 500", cfg.Width)
	}
}

func TestAnthFitImage_PreservesJPEGFormat(t *testing.T) {
	src := encodeJPEG(t, makeRect(3000, 2500))
	out, mime, ok := anthFitImage(src, "image/jpeg")
	if !ok {
		t.Fatal("valid image was refused")
	}
	if mime != "image/jpeg" {
		t.Errorf("mime should stay image/jpeg, got %s", mime)
	}
	cfg := decodeConfig(t, out)
	if cfg.Width > anthMaxImageSide || cfg.Height > anthMaxImageSide {
		t.Errorf("dimensions exceed cap: %dx%d", cfg.Width, cfg.Height)
	}
}

func TestAnthFitImage_RefusesBadData(t *testing.T) {
	src := []byte("not an image at all")
	out, mime, ok := anthFitImage(src, "image/png")
	if ok {
		t.Errorf("invalid image was accepted")
	}
	if !bytes.Equal(out, src) {
		t.Errorf("garbage input was mutated")
	}
	if mime != "image/png" {
		t.Errorf("mime was changed on bad input: %s", mime)
	}
}

// noise16 returns a 16-bit image that PNG cannot compress. lowBits keeps the
// noise in the low byte only, so its 8-bit version compresses well.
func noise16(w, h int, lowBits bool) image.Image {
	rng := rand.New(rand.NewSource(1))
	img := image.NewNRGBA64(image.Rect(0, 0, w, h))
	rng.Read(img.Pix)
	for i := 0; i < len(img.Pix); i += 2 {
		if lowBits {
			img.Pix[i] = 0x80
		}
		if i%8 == 6 {
			img.Pix[i], img.Pix[i+1] = 0xFF, 0xFF
		}
	}
	return img
}

func TestAnthFitImage_ReducesHeavyImageWithinDimensions(t *testing.T) {
	src := encodePNG(t, noise16(1300, 1100, true))
	if n := base64.StdEncoding.EncodedLen(len(src)); n <= 5_000_000 {
		t.Fatalf("test image is only %d base64 bytes", n)
	}
	original := bytes.Clone(src)
	out, mime, ok := anthFitImage(src, "image/png")
	if !ok || mime != "image/png" || base64.StdEncoding.EncodedLen(len(out)) > 5_000_000 {
		t.Fatalf("got ok=%v mime=%s size=%d", ok, mime, len(out))
	}
	if cfg := decodeConfig(t, out); cfg.Width != 1300 || cfg.Height != 1100 {
		t.Errorf("dimensions changed to %dx%d", cfg.Width, cfg.Height)
	}
	if !bytes.Equal(src, original) {
		t.Error("the transcript image was modified")
	}
}

func TestAnthReduceImage(t *testing.T) {
	for _, tc := range []struct {
		name          string
		src           []byte
		maxBase64     int
		wantMIME      string
		width, height int
	}{
		{"8-bit png is enough", encodePNG(t, noise16(100, 50, true)), 20_000, "image/png", 100, 50},
		{"png falls back to jpeg", encodePNG(t, noise16(100, 50, false)), 10_000, "image/jpeg", 100, 50},
		{"jpeg is halved until it fits", encodeJPEG(t, noise16(100, 50, false)), 2_500, "image/jpeg", 50, 25},
		{"thin image keeps one pixel", encodePNG(t, makeRect(4500, 1)), 20_000, "image/png", 2000, 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			out, mime, ok := anthReduceImage(tc.src, tc.maxBase64)
			if !ok || mime != tc.wantMIME || anthSniffImageMIME(out) != mime {
				t.Fatalf("got ok=%v mime=%s, want %s", ok, mime, tc.wantMIME)
			}
			if n := base64.StdEncoding.EncodedLen(len(out)); n > tc.maxBase64 {
				t.Errorf("%d base64 bytes exceed %d", n, tc.maxBase64)
			}
			if cfg := decodeConfig(t, out); cfg.Width != tc.width || cfg.Height != tc.height {
				t.Errorf("got %dx%d, want %dx%d", cfg.Width, cfg.Height, tc.width, tc.height)
			}
			// The prompt cache needs identical bytes on every request.
			if again, _, _ := anthReduceImage(tc.src, tc.maxBase64); !bytes.Equal(out, again) {
				t.Error("two runs gave different bytes")
			}
		})
	}
}

func TestAnthReduceImage_KeepsTransparencyInPNG(t *testing.T) {
	out, _, ok := anthReduceImage(encodePNG(t, image.NewNRGBA(image.Rect(0, 0, 4, 4))), anthMaxImageBase64)
	if !ok {
		t.Fatal("valid image was refused")
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if _, _, _, a := img.At(0, 0).RGBA(); a != 0 {
		t.Errorf("transparent pixel now has alpha %d", a)
	}
}

func TestAnthFlattenImage_PutsTransparencyOnWhite(t *testing.T) {
	img := image.NewRGBA(image.Rect(0, 0, 2, 1))
	img.Set(1, 0, color.NRGBA{A: 128})
	flat := anthFlattenImage(img)
	if got := color.RGBAModel.Convert(flat.At(0, 0)); got != (color.RGBA{255, 255, 255, 255}) {
		t.Errorf("transparent pixel became %v", got)
	}
	if got := color.RGBAModel.Convert(flat.At(1, 0)); got != (color.RGBA{127, 127, 127, 255}) {
		t.Errorf("half-transparent black became %v", got)
	}
}

func TestAnthImageSizeFits_CountsBase64Padding(t *testing.T) {
	data := make([]byte, 3_750_001)
	if !anthImageSizeFits(data[:3_750_000], anthMaxImageBase64) {
		t.Error("5,000,000 base64 bytes must fit")
	}
	if anthImageSizeFits(data, anthMaxImageBase64) {
		t.Error("5,000,004 base64 bytes must not fit")
	}
}

func TestAnthFitImage_AcceptsMislabeledWebP(t *testing.T) {
	// A 3x2 red lossless WebP.
	src, err := base64.StdEncoding.DecodeString("UklGRhwAAABXRUJQVlA4TA8AAAAvAkAAAAcQ/Y/+ByKi/wEA")
	if err != nil {
		t.Fatal(err)
	}
	if out, mime, ok := anthFitImage(src, "image/png"); !ok || mime != "image/webp" || !bytes.Equal(out, src) {
		t.Errorf("got ok=%v mime=%s", ok, mime)
	}
	if out, mime, ok := anthReduceImage(src, 1000); !ok || mime != "image/png" || decodeConfig(t, out).Width != 3 {
		t.Errorf("webp was not decoded: ok=%v mime=%s", ok, mime)
	}
}

// encodeGIF returns a one-frame GIF whose canvas is w x h.
func encodeGIF(t *testing.T, w, h int, frame *image.Paletted) []byte {
	t.Helper()
	var buf bytes.Buffer
	err := gif.EncodeAll(&buf, &gif.GIF{
		Image: []*image.Paletted{frame}, Delay: []int{0}, Config: image.Config{Width: w, Height: h},
	})
	if err != nil {
		t.Fatal(err)
	}
	return buf.Bytes()
}

func TestAnthReduceImage_KeepsOnlyTheGIFFrame(t *testing.T) {
	red := color.RGBA{R: 255, A: 255}
	frame := image.NewPaletted(image.Rect(50, 40, 60, 45), color.Palette{red})
	out, _, ok := anthReduceImage(encodeGIF(t, 300, 200, frame), anthMaxImageBase64)
	if !ok {
		t.Fatal("valid image was refused")
	}
	img, err := png.Decode(bytes.NewReader(out))
	if err != nil {
		t.Fatal(err)
	}
	if size := img.Bounds().Size(); size != image.Pt(10, 5) {
		t.Errorf("got %v, want the 10x5 frame", size)
	}
	if got := color.RGBAModel.Convert(img.At(9, 4)); got != red {
		t.Errorf("got pixel %v, want red", got)
	}
}

func TestAnthFitImage_RefusesUnsafeImages(t *testing.T) {
	pixel := image.NewPaletted(image.Rect(0, 0, 1, 1), color.Palette{color.Black, color.White})
	// A 0x0 frame in a 3000x3000 canvas.
	emptyFrame := []byte("GIF89a\xb8\x0b\xb8\x0b\x80\x00\x00\x00\x00\x00\xff\xff\xff" +
		"\x2c\x00\x00\x00\x00\x00\x00\x00\x00\x00\x02\x01\x2c\x00\x3b")
	if frame, err := gif.Decode(bytes.NewReader(emptyFrame)); err != nil || !frame.Bounds().Empty() {
		t.Fatalf("the GIF must decode to an empty frame: %v", err)
	}
	// Animated WebP is not supported: only the canvas size can be read.
	animatedWebPHeader := []byte("RIFF\x16\x00\x00\x00WEBPVP8X\x0a\x00\x00\x00\x02\x00\x00\x00\xb7\x0b\x00\xb7\x0b\x00")

	// Without the size limits, the two oversized images would be cheap to
	// decode and accepted.
	for name, src := range map[string][]byte{
		"empty file":      nil,
		"too many pixels": encodeGIF(t, 10_000, 10_000, pixel),
		"too long":        encodePNG(t, makeRect(70_000, 1)),
		"empty gif frame": emptyFrame,
		"animated webp":   animatedWebPHeader,
	} {
		t.Run(name, func(t *testing.T) {
			if src != nil {
				decodeConfig(t, src) // The refusal must not come from the header.
			}
			if _, _, ok := anthFitImage(src, "image/png"); ok {
				t.Error("image was accepted")
			}
		})
	}
}

// Images reach the API in user messages and inside tool results. Both must
// carry the reduced image, and a note in place of one that cannot be sent.
func TestImagesFitInAnthropicAndBedrockRequests(t *testing.T) {
	images := []Content{
		ImageBlock{MimeType: "image/png", Data: encodePNG(t, makeRect(2500, 10))},
		ImageBlock{MimeType: "image/png", Data: []byte("broken")},
	}
	messages := []Message{
		{Role: RoleUser, Content: images},
		{Role: RoleAssistant, Content: []Content{ToolCallBlock{ID: "read-1", Name: "read", Arguments: json.RawMessage(`{}`)}}},
		{Role: RoleTool, Content: []Content{ToolResultBlock{CallID: "read-1", Content: images}}},
	}
	anthropic, err := (&anthropicClient{}).buildRequest(Request{Model: "claude-opus-5-6", Messages: messages})
	if err != nil {
		t.Fatal(err)
	}
	bedrock, err := (&bedrockClient{region: "us-east-1"}).buildRequest(Request{Model: "amazon.nova-pro-v1:0", Messages: messages})
	if err != nil {
		t.Fatal(err)
	}

	type block struct {
		Text      string
		MediaType string
		Data      []byte
	}
	var anthropicWire struct {
		Messages []struct {
			Content []struct {
				anthImageWire
				ToolUseID string `json:"tool_use_id"`
				Content   []anthImageWire
			}
		}
	}
	var bedrockWire struct {
		Messages []struct {
			Content []struct {
				bedrockImageWire
				ToolResult struct {
					ToolUseID string `json:"toolUseId"`
					Content   []bedrockImageWire
				}
			}
		}
	}
	for wire, req := range map[any]any{&anthropicWire: anthropic, &bedrockWire: bedrock} {
		raw, err := json.Marshal(req)
		if err != nil {
			t.Fatal(err)
		}
		if err := json.Unmarshal(raw, wire); err != nil {
			t.Fatal(err)
		}
	}
	fromAnthropic := func(w anthImageWire) block { return block{w.Text, w.Source.MediaType, w.Source.Data} }
	fromBedrock := func(w bedrockImageWire) block {
		return block{w.Text, "image/" + w.Image.Format, w.Image.Source.Bytes}
	}
	aUser, aTool := anthropicWire.Messages[0].Content, anthropicWire.Messages[2].Content[0]
	bUser, bTool := bedrockWire.Messages[0].Content, bedrockWire.Messages[2].Content[0].ToolResult
	if aTool.ToolUseID != "read-1" || bTool.ToolUseID != "read-1" {
		t.Errorf("tool results lost their call: %q, %q", aTool.ToolUseID, bTool.ToolUseID)
	}
	for name, got := range map[string][2]block{
		"anthropic user": {fromAnthropic(aUser[0].anthImageWire), fromAnthropic(aUser[1].anthImageWire)},
		"anthropic tool": {fromAnthropic(aTool.Content[0]), fromAnthropic(aTool.Content[1])},
		"bedrock user":   {fromBedrock(bUser[0].bedrockImageWire), fromBedrock(bUser[1].bedrockImageWire)},
		"bedrock tool":   {fromBedrock(bTool.Content[0]), fromBedrock(bTool.Content[1])},
	} {
		if got[0].MediaType != "image/png" {
			t.Errorf("%s: media type %q", name, got[0].MediaType)
		} else if cfg := decodeConfig(t, got[0].Data); cfg.Width != 2000 {
			t.Errorf("%s: image is %d px wide, want 2000", name, cfg.Width)
		}
		if !strings.HasPrefix(got[1].Text, "[image omitted: image/png, 6 bytes") || got[1].Data != nil {
			t.Errorf("%s: broken image was not replaced by a note: %+v", name, got[1])
		}
	}
}

// anthImageWire and bedrockImageWire read image or text blocks back from JSON.
type anthImageWire struct {
	Text   string
	Source struct {
		MediaType string `json:"media_type"`
		Data      []byte
	}
}

type bedrockImageWire struct {
	Text  string
	Image struct {
		Format string
		Source struct{ Bytes []byte }
	}
}

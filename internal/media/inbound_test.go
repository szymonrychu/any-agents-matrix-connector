package media

import (
	"bytes"
	"encoding/binary"
	"errors"
	"fmt"
	"image"
	"image/color"
	"image/gif"
	"math/rand/v2"
	"os"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/gen2brain/heic"
	"golang.org/x/image/webp"
)

func testLimits() Limits {
	return Limits{
		InboundMaxBytes:       25 << 20,
		InboundImageMaxEdge:   2576,
		InboundImageMaxPixels: 16_000_000,
		InboundAttachMaxBytes: 6 << 20,
		ImageMaxBytes:         8_000_000,
		FileMaxBytes:          25_000_000,
	}
}

func wantRefused(t *testing.T, err error, reason string) {
	t.Helper()
	var r *Refused
	if !errors.As(err, &r) {
		t.Fatalf("error %v is not a *Refused", err)
	}
	if r.Reason != reason {
		t.Fatalf("reason %q, want %q", r.Reason, reason)
	}
}

func inbound(t *testing.T, data []byte) Prepared {
	t.Helper()
	p, err := PrepareInbound(data, testLimits())
	if err != nil {
		t.Fatalf("PrepareInbound: %v", err)
	}
	return p
}

func TestInbound_DownscalesToMaxEdge(t *testing.T) {
	p := inbound(t, toJPEG(t, gradient(3000, 2000), 90))
	if p.Mime != "image/jpeg" || p.Ext != "jpg" || p.W != 2576 || p.H != 1717 {
		t.Fatalf("got %s %s %dx%d", p.Mime, p.Ext, p.W, p.H)
	}
	if b := decodeAny(t, p.Data).Bounds(); b.Dx() != 2576 || b.Dy() != 1717 {
		t.Fatalf("bounds %v", b)
	}
	if Sniff(p.Data) != "image/jpeg" {
		t.Fatal("output is not sniffed as a JPEG")
	}
}

func TestInbound_ExifOrientationAppliedAndMetadataGone(t *testing.T) {
	src := jpegWithExif(t, toJPEG(t, quadrants(32, 16), 95), tiff(6, true))
	p := inbound(t, src)
	if p.W != 16 || p.H != 32 {
		t.Fatalf("size %dx%d, want 16x32", p.W, p.H)
	}
	for _, leak := range []string{"Exif", "http://ns.adobe.com", fakeDescription, string(fakeGPS)} {
		if strings.Contains(string(p.Data), leak) {
			t.Fatalf("output still holds %q", leak)
		}
	}
}

// Corners of a 32x16 image (red, green, blue, yellow clockwise from the top left) as the viewer
// shows it for each Exif orientation: top left, top right, bottom left, bottom right.
func TestInbound_AllEightOrientations(t *testing.T) {
	r, g, b, y := red, green, blue, yellow
	tests := []struct {
		orientation int
		w, h        int
		tl, tr      color.RGBA
		bl, br      color.RGBA
	}{
		{1, 32, 16, r, g, b, y},
		{2, 32, 16, g, r, y, b},
		{3, 32, 16, y, b, g, r},
		{4, 32, 16, b, y, r, g},
		{5, 16, 32, r, b, g, y},
		{6, 16, 32, b, r, y, g},
		{7, 16, 32, y, g, b, r},
		{8, 16, 32, g, y, r, b},
	}
	for _, tt := range tests {
		t.Run(fmt.Sprint(tt.orientation), func(t *testing.T) {
			src := jpegWithExif(t, toJPEG(t, quadrants(32, 16), 98), tiff(tt.orientation, false))
			p := inbound(t, src)
			img := decodeAny(t, p.Data)
			if img.Bounds().Dx() != tt.w || img.Bounds().Dy() != tt.h {
				t.Fatalf("size %v, want %dx%d", img.Bounds(), tt.w, tt.h)
			}
			w, h := tt.w, tt.h
			for name, c := range map[string]struct {
				x, y int
				want color.RGBA
			}{
				"top left": {w / 4, h / 4, tt.tl}, "top right": {3 * w / 4, h / 4, tt.tr},
				"bottom left": {w / 4, 3 * h / 4, tt.bl}, "bottom right": {3 * w / 4, 3 * h / 4, tt.br},
			} {
				if !near(img.At(c.x, c.y), c.want) {
					t.Errorf("%s is %v, want about %v", name, img.At(c.x, c.y), c.want)
				}
			}
		})
	}
}

func TestInbound_PNGWithAlphaStaysPNG(t *testing.T) {
	img := gradient(300, 200)
	for i := 3; i < len(img.Pix); i += 4 {
		img.Pix[i] = 128
	}
	p := inbound(t, toPNG(t, img))
	if p.Mime != "image/png" || p.Ext != "png" {
		t.Fatalf("got %s", p.Mime)
	}
	_, _, _, a := decodeAny(t, p.Data).At(10, 10).RGBA()
	if a>>8 < 120 || a>>8 > 136 {
		t.Fatalf("alpha lost: %d", a>>8)
	}
}

func TestInbound_PNGWithoutAlphaBecomesJPEG(t *testing.T) {
	p := inbound(t, toPNG(t, gradient(300, 200)))
	if p.Mime != "image/jpeg" || p.Ext != "jpg" {
		t.Fatalf("got %s", p.Mime)
	}
}

func TestInbound_PalettePNGWithTransparencyStaysPNG(t *testing.T) {
	pal := image.NewPaletted(image.Rect(0, 0, 40, 30), color.Palette{color.NRGBA{255, 0, 0, 0}, color.NRGBA{0, 255, 0, 255}})
	for x := 20; x < 40; x++ {
		for y := 0; y < 30; y++ {
			pal.SetColorIndex(x, y, 1)
		}
	}
	p := inbound(t, toPNG(t, pal))
	if p.Mime != "image/png" {
		t.Fatalf("got %s", p.Mime)
	}
	if _, _, _, a := decodeAny(t, p.Data).At(2, 2).RGBA(); a != 0 {
		t.Fatalf("transparent pixel has alpha %d", a)
	}
}

func TestInbound_StepsQualityAndSizeDownToFit(t *testing.T) {
	src := toPNG(t, noise(700, 700))
	q85 := len(toJPEG(t, noise(700, 700), 85))
	l := testLimits()
	l.InboundAttachMaxBytes = int64(q85 * 7 / 10)
	p, err := PrepareInbound(src, l)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(p.Data)) > l.InboundAttachMaxBytes {
		t.Fatalf("%d bytes over the cap %d", len(p.Data), l.InboundAttachMaxBytes)
	}
	l.InboundAttachMaxBytes = int64(q85 / 8)
	p, err = PrepareInbound(src, l)
	if err != nil {
		t.Fatal(err)
	}
	if int64(len(p.Data)) > l.InboundAttachMaxBytes || p.W >= 700 {
		t.Fatalf("tight cap: %d bytes, %dx%d", len(p.Data), p.W, p.H)
	}
}

func TestInbound_TooBigEvenWhenTiny(t *testing.T) {
	l := testLimits()
	l.InboundAttachMaxBytes = 500
	_, err := PrepareInbound(toPNG(t, noise(600, 600)), l)
	wantRefused(t, err, "too_large")
}

func TestHEIC_WithoutCgo(t *testing.T) {
	// The decoder is WebAssembly run by wazero: it needs neither cgo nor a shared library, so this
	// test runs with CGO_ENABLED=0 and the tag nodynamic like the release build.
	p := inbound(t, heicGradient(t))
	if p.Mime != "image/jpeg" || p.Ext != "jpg" || p.W != 64 || p.H != 48 {
		t.Fatalf("got %s %dx%d", p.Mime, p.W, p.H)
	}
	img := decodeAny(t, p.Data)
	if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 48 {
		t.Fatalf("bounds %v", img.Bounds())
	}
	// The gradient has more red to the right and more green to the bottom.
	r1, _, _, _ := img.At(4, 24).RGBA()
	r2, _, _, _ := img.At(60, 24).RGBA()
	if r2 <= r1 {
		t.Errorf("red does not grow to the right: %d then %d", r1>>8, r2>>8)
	}
	_, g3, _, _ := img.At(32, 4).RGBA()
	_, g4, _, _ := img.At(32, 44).RGBA()
	if g4 <= g3 {
		t.Errorf("green does not grow to the bottom: %d then %d", g3>>8, g4>>8)
	}
}

func TestHEIC_RotationIsApplied(t *testing.T) {
	p := inbound(t, withIrot(t, heicGradient(t), 1))
	if p.W != 48 || p.H != 64 {
		t.Fatalf("got %dx%d, want 48x64", p.W, p.H)
	}
	flat := inbound(t, heicGradient(t))
	rot := decodeAny(t, p.Data)
	// A turn by 90 degrees counter-clockwise moves the top right corner to the top left.
	if !near(rot.At(2, 2), colorOf(decodeAny(t, flat.Data).At(61, 2))) {
		t.Errorf("corner is %v after the turn", rot.At(2, 2))
	}
}

func colorOf(c color.Color) color.RGBA {
	r, g, b, _ := c.RGBA()
	return color.RGBA{uint8(r >> 8), uint8(g >> 8), uint8(b >> 8), 255}
}

func TestInbound_GIFKeepsItsFormatWithFirstFrameOnly(t *testing.T) {
	frames := &gif.GIF{}
	for i := 0; i < 3; i++ {
		p := image.NewPaletted(image.Rect(0, 0, 60, 40), color.Palette{red, green, blue})
		for y := 0; y < 40; y++ {
			for x := 0; x < 60; x++ {
				p.SetColorIndex(x, y, uint8(i))
			}
		}
		frames.Image = append(frames.Image, p)
		frames.Delay = append(frames.Delay, 5)
	}
	var b bytes.Buffer
	if err := gif.EncodeAll(&b, frames); err != nil {
		t.Fatal(err)
	}
	p := inbound(t, b.Bytes())
	if p.Mime != "image/gif" || p.Ext != "gif" || p.W != 60 || p.H != 40 {
		t.Fatalf("got %s %dx%d", p.Mime, p.W, p.H)
	}
	all, err := gif.DecodeAll(bytes.NewReader(p.Data))
	if err != nil || len(all.Image) != 1 {
		t.Fatalf("frames: %v %v", len(all.Image), err)
	}
	if !near(all.Image[0].At(5, 5), red) {
		t.Errorf("not the first frame: %v", all.Image[0].At(5, 5))
	}
}

func TestInbound_GIFLargerThanTheCapFallsBack(t *testing.T) {
	r := rand.New(rand.NewPCG(3, 4))
	palette := make(color.Palette, 256)
	for i := range palette {
		palette[i] = color.RGBA{uint8(r.UintN(256)), uint8(r.UintN(256)), uint8(r.UintN(256)), 255}
	}
	pal := image.NewPaletted(image.Rect(0, 0, 300, 300), palette)
	for i := range pal.Pix {
		pal.Pix[i] = uint8(r.UintN(256))
	}
	src := toGIF(t, pal)
	l := testLimits()
	l.InboundAttachMaxBytes = int64(len(src) / 2)
	p, err := PrepareInbound(src, l)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mime != "image/png" && p.Mime != "image/jpeg" {
		t.Fatalf("got %s", p.Mime)
	}
	if int64(len(p.Data)) > l.InboundAttachMaxBytes {
		t.Fatalf("%d bytes over the cap", len(p.Data))
	}
}

func TestInbound_WebPStillStaysWebPWithoutMetadata(t *testing.T) {
	src := webpWithMetadata(100, 80, color.RGBA{10, 200, 30, 255}, tiff(0, true))
	p := inbound(t, src)
	if p.Mime != "image/webp" || p.Ext != "webp" || p.W != 100 || p.H != 80 {
		t.Fatalf("got %s %dx%d", p.Mime, p.W, p.H)
	}
	for _, leak := range []string{"EXIF", "XMP ", fakeDescription, string(fakeGPS)} {
		if strings.Contains(string(p.Data), leak) {
			t.Fatalf("output still holds %q", leak)
		}
	}
	if _, err := webp.Decode(bytes.NewReader(p.Data)); err != nil {
		t.Fatalf("output does not decode: %v", err)
	}
}

func TestInbound_WebPWithAlphaStaysWebP(t *testing.T) {
	p := inbound(t, webpSimple(100, 100, color.RGBA{10, 20, 30, 100}))
	if p.Mime != "image/webp" {
		t.Fatalf("got %s", p.Mime)
	}
}

func TestInbound_WebPThatNeedsAChangeBecomesJPEGOrPNG(t *testing.T) {
	l := testLimits()
	l.InboundImageMaxEdge = 50
	p, err := PrepareInbound(webpSimple(100, 80, color.RGBA{10, 200, 30, 255}), l)
	if err != nil {
		t.Fatal(err)
	}
	if p.Mime != "image/jpeg" || p.W != 50 || p.H != 40 {
		t.Fatalf("scaled: %s %dx%d", p.Mime, p.W, p.H)
	}
	p, err = PrepareInbound(webpSimple(100, 80, color.RGBA{10, 20, 30, 100}), l)
	if err != nil || p.Mime != "image/png" {
		t.Fatalf("scaled with alpha: %v %v", p.Mime, err)
	}
	// An orientation other than 1 cannot be written back into a WebP: the pixels are turned.
	oriented := webpWithMetadata(100, 80, red, tiff(6, false))
	p = inbound(t, oriented)
	if p.Mime != "image/jpeg" || p.W != 80 || p.H != 100 {
		t.Fatalf("oriented: %s %dx%d", p.Mime, p.W, p.H)
	}
}

func TestInbound_AnimatedWebPGivesTheFirstFrame(t *testing.T) {
	p := inbound(t, webpAnimated(64, 48, color.RGBA{250, 10, 10, 255}, color.RGBA{10, 10, 250, 255}))
	if p.Mime != "image/jpeg" && p.Mime != "image/webp" {
		t.Fatalf("got %s", p.Mime)
	}
	img := decodeAnyOrWebP(t, p)
	if img.Bounds().Dx() != 64 || img.Bounds().Dy() != 48 || !near(img.At(10, 10), color.RGBA{250, 10, 10, 255}) {
		t.Fatalf("not the first frame: %v %v", img.Bounds(), img.At(10, 10))
	}
}

func decodeAnyOrWebP(t *testing.T, p Prepared) image.Image {
	t.Helper()
	if p.Mime == "image/webp" {
		img, err := webp.Decode(bytes.NewReader(p.Data))
		if err != nil {
			t.Fatal(err)
		}
		return img
	}
	return decodeAny(t, p.Data)
}

func TestInbound_PixelLimitBeforeDecode(t *testing.T) {
	// Every file below is a few bytes that claim 17 million pixels (the limit is 16 million) and
	// cannot be decoded: it is refused as too large only if the header is read and judged first.
	const w, h = 4100, 4146
	// The HEIC is a real solid-colour picture of that size (testdata, made with the macOS encoder).
	big, err := os.ReadFile("testdata/solid-17mp.heic")
	if err != nil {
		t.Fatal(err)
	}
	for name, data := range map[string][]byte{
		"png":  pngHeaderOnly(w, h),
		"jpeg": jpegHeaderOnly(w, h),
		"webp": webpSimple(w, h, red),
		"gif":  gifHeaderOnly(w, h),
		"heic": big,
	} {
		t.Run(name, func(t *testing.T) {
			if got := Sniff(data); !strings.HasPrefix(got, "image/") {
				t.Fatalf("fixture sniffs as %q", got)
			}
			_, err := PrepareInbound(data, testLimits())
			wantRefused(t, err, "too_large")
		})
	}
}

func TestInbound_PixelLimitIsExact(t *testing.T) {
	l := testLimits()
	l.InboundImageMaxPixels = 100 * 80
	if _, err := PrepareInbound(toPNG(t, gradient(100, 80)), l); err != nil {
		t.Fatalf("exactly at the limit: %v", err)
	}
	_, err := PrepareInbound(toPNG(t, gradient(101, 80)), l)
	wantRefused(t, err, "too_large")
}

func TestInbound_FileOverTheDownloadLimitIsRefused(t *testing.T) {
	l := testLimits()
	l.InboundMaxBytes = 100
	_, err := PrepareInbound(append([]byte("%PDF-1.4\n"), make([]byte, 200)...), l)
	wantRefused(t, err, "too_large")
}

func TestInbound_TruncatedJPEGIsUndecodable(t *testing.T) {
	data := toJPEG(t, noise(400, 400), 85)
	_, err := PrepareInbound(data[:len(data)/2], testLimits())
	wantRefused(t, err, "undecodable")
}

func TestInbound_PDFTextAndJSONPassAndAreCapped(t *testing.T) {
	pdf := append([]byte("%PDF-1.4\n"), bytes.Repeat([]byte("x"), 100)...)
	p := inbound(t, pdf)
	if !bytes.Equal(p.Data, pdf) || p.Mime != "application/pdf" || p.Ext != "pdf" || p.W != 0 || p.H != 0 {
		t.Fatalf("pdf: %s %s", p.Mime, p.Ext)
	}
	if p := inbound(t, []byte("hello")); p.Mime != "text/plain" || p.Ext != "txt" {
		t.Errorf("text: %s %s", p.Mime, p.Ext)
	}
	if p := inbound(t, []byte(`{"a": 1}`)); p.Mime != "application/json" || p.Ext != "json" {
		t.Errorf("json: %s %s", p.Mime, p.Ext)
	}
	l := testLimits()
	l.InboundAttachMaxBytes = 50
	_, err := PrepareInbound(pdf, l)
	wantRefused(t, err, "too_large")
	_, err = PrepareInbound(bytes.Repeat([]byte("x"), 100), l)
	wantRefused(t, err, "too_large")
}

func TestInbound_UnsupportedTypes(t *testing.T) {
	for name, data := range map[string][]byte{
		"video":  append(ftyp("isom"), make([]byte, 64)...),
		"audio":  []byte("OggSrest"),
		"binary": {0, 1, 2, 3},
		"zip":    []byte("PK\x03\x04\x00\x00"),
	} {
		_, err := PrepareInbound(data, testLimits())
		if err == nil {
			t.Errorf("%s: no error", name)
			continue
		}
		wantRefused(t, err, "unsupported_type")
	}
}

func TestInbound_ExtTable(t *testing.T) {
	for mime, ext := range map[string]string{
		"image/jpeg": "jpg", "image/png": "png", "image/gif": "gif", "image/webp": "webp",
		"application/pdf": "pdf", "text/plain": "txt", "application/json": "json",
	} {
		if got := extOf(mime); got != ext {
			t.Errorf("extOf(%q) = %q, want %q", mime, got, ext)
		}
	}
	for mime, ext := range map[string]string{
		"video/mp4": "mp4", "audio/mp4": "m4a", "video/quicktime": "mov", "video/webm": "webm",
		"audio/ogg": "ogg", "audio/wav": "wav", "audio/mpeg": "mp3", "application/octet-stream": "bin",
	} {
		if got := extOf(mime); got != ext {
			t.Errorf("extOf(%q) = %q, want %q", mime, got, ext)
		}
	}
}

// Whatever a stranger sends, the answer is an image, a *Refused or an error that is a *Refused:
// never a panic and never another type of error.
func TestInbound_BrokenFilesGiveRefusedNeverAPanic(t *testing.T) {
	r := rand.New(rand.NewPCG(5, 6))
	good := map[string][]byte{
		"jpeg": toJPEG(t, quadrants(64, 48), 80),
		"png":  toPNG(t, quadrants(64, 48)),
		"gif":  toGIF(t, quadrants(64, 48)),
		"webp": webpWithMetadata(64, 48, red, tiff(6, true)),
		"anim": webpAnimated(64, 48, red, blue),
		"heic": heicGradient(t),
	}
	for name, src := range good {
		t.Run(name, func(t *testing.T) {
			if _, err := PrepareInbound(src, testLimits()); err != nil {
				t.Fatalf("the intact file is refused: %v", err)
			}
			for i := 0; i < 60; i++ {
				data := append([]byte{}, src...)
				switch i % 4 {
				case 0: // cut
					data = data[:r.IntN(len(data))]
				case 1: // flip bytes after the magic
					for k := 0; k < 8; k++ {
						data[12+r.IntN(len(data)-12)] ^= byte(1 + r.IntN(255))
					}
				case 2: // garbage after the magic
					for k := 12; k < len(data); k++ {
						data[k] = byte(r.UintN(256))
					}
				case 3: // zeros after a short head
					n := 12 + r.IntN(60)
					if n > len(data) {
						n = len(data)
					}
					data = append(data[:n:n], make([]byte, 40)...)
				}
				if _, err := PrepareInbound(data, testLimits()); err != nil {
					var ref *Refused
					if !errors.As(err, &ref) {
						t.Fatalf("variant %d: error %T is not *Refused: %v", i, err, err)
					}
				}
			}
		})
	}
}

func TestInbound_DoesNotChangeTheCallersBytes(t *testing.T) {
	src := jpegWithExif(t, toJPEG(t, quadrants(32, 16), 90), tiff(6, true))
	keep := append([]byte{}, src...)
	inbound(t, src)
	if !bytes.Equal(src, keep) {
		t.Fatal("the input was changed")
	}
}

func TestHEIC_DeclaredSizeSmallCodedSizeLarge(t *testing.T) {
	// The decoder reports the size of the ispe box and decodes the size that the file codes. With
	// every ispe box changed to 64x48 it still reports 64x48 and then returns 4100x4146 pixels:
	// the file must be refused from what it codes.
	big, err := os.ReadFile("testdata/solid-17mp.heic")
	if err != nil {
		t.Fatal(err)
	}
	lie := append([]byte{}, big...)
	n := 0
	for off := 0; ; {
		i := bytes.Index(lie[off:], []byte("ispe"))
		if i < 0 {
			break
		}
		i += off
		binary.BigEndian.PutUint32(lie[i+8:], 64)
		binary.BigEndian.PutUint32(lie[i+12:], 48)
		off = i + 4
		n++
	}
	if n < 2 {
		t.Fatalf("only %d ispe boxes patched", n)
	}
	if cfg, err := heic.DecodeConfig(bytes.NewReader(lie)); err != nil || cfg.Width != 64 {
		t.Fatalf("the fixture no longer shows the problem: %v %v", cfg, err)
	}
	_, err = PrepareInbound(lie, testLimits())
	wantRefused(t, err, "too_large")
}

func TestHEIC_CodedSizesAreReadFromTheFile(t *testing.T) {
	big, err := os.ReadFile("testdata/solid-17mp.heic")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := heicPixels(big); err != nil || n != 4100*4146 {
		t.Fatalf("grid file: %d %v, want %d", n, err, 4100*4146)
	}
	// A single picture: the coded size is the 64x48 picture padded to the coding blocks.
	if n, err := heicPixels(heicGradient(t)); err != nil || n < 64*48 || n > 128*128 {
		t.Fatalf("single picture: %d %v", n, err)
	}
	// A file at the limit is decoded, not refused by the check.
	l := testLimits()
	l.InboundImageMaxPixels = 4100 * 4146
	if p, err := PrepareInbound(big, l); err != nil || p.H != 2576 {
		t.Fatalf("17 MP with a limit of 17 MP: %v %v", p.H, err)
	}
	for name, cut := range map[string][]byte{"empty": nil, "box too long": append([]byte{0, 0, 0xff, 0xff}, big[4:64]...), "truncated": big[:100]} {
		if _, err := heicPixels(cut); err == nil {
			t.Errorf("%s: no error", name)
		}
	}
}

func TestHEIC_OnlyTwoDecodesRunAtOnce(t *testing.T) {
	if cap(heicSlots) != 2 {
		t.Fatalf("slots: %d", cap(heicSlots))
	}
	src := heicGradient(t)
	var running, peak atomic.Int32
	done := make(chan struct{})
	for i := 0; i < 6; i++ {
		go func() {
			defer func() { done <- struct{}{} }()
			heicSlots <- struct{}{}
			n := running.Add(1)
			for {
				p := peak.Load()
				if n <= p || peak.CompareAndSwap(p, n) {
					break
				}
			}
			time.Sleep(20 * time.Millisecond)
			running.Add(-1)
			<-heicSlots
		}()
	}
	for i := 0; i < 6; i++ {
		<-done
	}
	if peak.Load() > 2 {
		t.Fatalf("%d at once", peak.Load())
	}
	// And the real path takes a slot: with both taken, a decode waits.
	heicSlots <- struct{}{}
	heicSlots <- struct{}{}
	finished := make(chan struct{})
	go func() { inbound(t, src); close(finished) }()
	select {
	case <-finished:
		t.Fatal("a decode ran without a free slot")
	case <-time.After(100 * time.Millisecond):
	}
	<-heicSlots
	<-heicSlots
	<-finished
}

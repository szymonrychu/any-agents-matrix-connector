package media

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	"image/color"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math/rand/v2"
	"os"
	"testing"
)

// Every file in these tests is generated here or in testdata from a synthetic gradient: no photo,
// no real place, no real GPS data. The fake position below is 12/34/56 degrees, a marker to look for.

var (
	red    = color.RGBA{255, 0, 0, 255}
	green  = color.RGBA{0, 255, 0, 255}
	blue   = color.RGBA{0, 0, 255, 255}
	yellow = color.RGBA{255, 255, 0, 255}
)

// quadrants is an image with a different colour in each corner block.
func quadrants(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			c := red
			switch {
			case x >= w/2 && y < h/2:
				c = green
			case x < w/2 && y >= h/2:
				c = blue
			case x >= w/2 && y >= h/2:
				c = yellow
			}
			img.SetRGBA(x, y, c)
		}
	}
	return img
}

func gradient(w, h int) *image.RGBA {
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			img.SetRGBA(x, y, color.RGBA{uint8(x), uint8(y), uint8(x + y), 255})
		}
	}
	return img
}

func noise(w, h int) *image.RGBA {
	r := rand.New(rand.NewPCG(1, 2))
	img := image.NewRGBA(image.Rect(0, 0, w, h))
	for i := 0; i < len(img.Pix); i += 4 {
		img.Pix[i], img.Pix[i+1], img.Pix[i+2], img.Pix[i+3] = uint8(r.UintN(256)), uint8(r.UintN(256)), uint8(r.UintN(256)), 255
	}
	return img
}

func toJPEG(t testing.TB, img image.Image, quality int) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: quality}); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func toPNG(t testing.TB, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := png.Encode(&b, img); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

func toGIF(t testing.TB, img image.Image) []byte {
	t.Helper()
	var b bytes.Buffer
	if err := gif.Encode(&b, img, nil); err != nil {
		t.Fatal(err)
	}
	return b.Bytes()
}

// decodeAny decodes a JPEG, PNG or GIF produced by the code under test.
func decodeAny(t testing.TB, data []byte) image.Image {
	t.Helper()
	img, _, err := image.Decode(bytes.NewReader(data))
	if err != nil {
		t.Fatalf("output does not decode: %v", err)
	}
	return img
}

func samePixels(t testing.TB, a, b image.Image) {
	t.Helper()
	if a.Bounds() != b.Bounds() {
		t.Fatalf("bounds %v and %v differ", a.Bounds(), b.Bounds())
	}
	for y := a.Bounds().Min.Y; y < a.Bounds().Max.Y; y++ {
		for x := a.Bounds().Min.X; x < a.Bounds().Max.X; x++ {
			ar, ag, ab, aa := a.At(x, y).RGBA()
			br, bg, bb, ba := b.At(x, y).RGBA()
			if ar != br || ag != bg || ab != bb || aa != ba {
				t.Fatalf("pixel %d,%d differs", x, y)
			}
		}
	}
}

// near says that c is close to want in every channel.
func near(c color.Color, want color.RGBA) bool {
	r, g, b, _ := c.RGBA()
	d := func(a uint32, w uint8) bool {
		x := int(a>>8) - int(w)
		return x > -60 && x < 60
	}
	return d(r, want.R) && d(g, want.G) && d(b, want.B)
}

const (
	fakeDescription = "SECRET-DESCRIPTION"
)

// fakeGPS is what a position looks like in the GPS IFD: 12/34/56 as three rationals.
var fakeGPS = func() []byte {
	var b []byte
	for _, v := range []uint32{12, 1, 34, 1, 56, 1} {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}()

// tiff builds a big-endian TIFF block (what Exif carries) with a description, an orientation (when
// not 0) and a GPS IFD with a fake position.
func tiff(orientation int, gps bool) []byte {
	type entry struct {
		tag, typ uint16
		count    uint32
		value    []byte // 4 bytes
	}
	desc := append([]byte(fakeDescription), 0)
	var entries []entry
	nEntries := 1
	if orientation != 0 {
		nEntries++
	}
	if gps {
		nEntries++
	}
	ifd0Size := 2 + nEntries*12 + 4
	dataOff := 8 + ifd0Size
	u32 := func(v uint32) []byte { return binary.BigEndian.AppendUint32(nil, v) }
	entries = append(entries, entry{0x010E, 2, uint32(len(desc)), u32(uint32(dataOff))})
	if orientation != 0 {
		entries = append(entries, entry{0x0112, 3, 1, []byte{0, byte(orientation), 0, 0}})
	}
	gpsOff := dataOff + len(desc)
	if gps {
		entries = append(entries, entry{0x8825, 4, 1, u32(uint32(gpsOff))})
	}
	b := []byte("MM\x00\x2a")
	b = append(b, u32(8)...)
	b = binary.BigEndian.AppendUint16(b, uint16(len(entries)))
	for _, e := range entries {
		b = binary.BigEndian.AppendUint16(b, e.tag)
		b = binary.BigEndian.AppendUint16(b, e.typ)
		b = append(b, u32(e.count)...)
		b = append(b, e.value...)
	}
	b = append(b, u32(0)...)
	b = append(b, desc...)
	if gps {
		// GPS IFD: LatitudeRef "N" inline, Latitude at gpsOff+2+24+4.
		b = binary.BigEndian.AppendUint16(b, 2)
		b = append(b, 0, 1, 0, 2, 0, 0, 0, 2, 'N', 0, 0, 0)
		b = append(b, 0, 2, 0, 5, 0, 0, 0, 3)
		b = append(b, u32(uint32(gpsOff+2+24+4))...)
		b = append(b, u32(0)...)
		b = append(b, fakeGPS...)
	}
	return b
}

// jpegWithExif puts an Exif APP1 segment and an XMP APP1 segment after the SOI of a JPEG.
func jpegWithExif(t testing.TB, jpg, tiffBlock []byte) []byte {
	t.Helper()
	seg := func(marker byte, payload []byte) []byte {
		b := []byte{0xFF, marker}
		b = binary.BigEndian.AppendUint16(b, uint16(len(payload)+2))
		return append(b, payload...)
	}
	out := append([]byte{}, jpg[:2]...)
	out = append(out, seg(0xE1, append([]byte("Exif\x00\x00"), tiffBlock...))...)
	out = append(out, seg(0xE1, []byte("http://ns.adobe.com/xap/1.0/\x00<x:xmpmeta>"+fakeDescription+"</x:xmpmeta>"))...)
	out = append(out, seg(0xFE, []byte("comment "+fakeDescription))...)
	return append(out, jpg[2:]...)
}

func pngChunkOf(kind string, data []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	b = append(b, kind...)
	b = append(b, data...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(append([]byte(kind), data...)))
}

// pngWithMetadata puts text and Exif chunks after the IHDR of a PNG.
func pngWithMetadata(t testing.TB, p, tiffBlock []byte) []byte {
	t.Helper()
	const ihdrEnd = 8 + 4 + 4 + 13 + 4
	out := append([]byte{}, p[:ihdrEnd]...)
	out = append(out, pngChunkOf("tEXt", []byte("Author\x00"+fakeDescription))...)
	out = append(out, pngChunkOf("eXIf", tiffBlock)...)
	out = append(out, pngChunkOf("tIME", []byte{7, 234, 10, 25, 12, 0, 0})...)
	return append(out, p[ihdrEnd:]...)
}

// bitWriter writes bits least significant first, as WebP lossless does.
type bitWriter struct {
	buf  []byte
	nbit int
}

func (w *bitWriter) put(v uint32, n int) {
	for i := 0; i < n; i++ {
		if w.nbit%8 == 0 {
			w.buf = append(w.buf, 0)
		}
		w.buf[len(w.buf)-1] |= byte(v>>i&1) << (w.nbit % 8)
		w.nbit++
	}
}

// vp8l is a lossless WebP bitstream of a single colour: five prefix codes with one symbol each, so
// no pixel costs a bit. It is how the tests get a valid WebP without an encoder, in any size.
func vp8l(w, h int, c color.RGBA) []byte {
	var b bitWriter
	b.put(0x2f, 8)
	b.put(uint32(w-1), 14)
	b.put(uint32(h-1), 14)
	alpha := uint32(0)
	if c.A != 255 {
		alpha = 1
	}
	b.put(alpha, 1)
	b.put(0, 3) // version
	b.put(0, 1) // no transform
	b.put(0, 1) // no colour cache
	b.put(0, 1) // no meta prefix codes
	for _, sym := range []uint8{c.G, c.R, c.B, c.A} {
		b.put(1, 1) // simple code
		b.put(0, 1) // one symbol
		b.put(1, 1) // 8-bit symbol
		b.put(uint32(sym), 8)
	}
	b.put(1, 1) // distance code: simple, one symbol 0
	b.put(0, 1)
	b.put(0, 1)
	b.put(0, 1)
	return b.buf
}

func riffChunk(id string, data []byte) []byte {
	b := append([]byte(id), binary.LittleEndian.AppendUint32(nil, uint32(len(data)))...)
	b = append(b, data...)
	if len(data)%2 == 1 {
		b = append(b, 0)
	}
	return b
}

func riff(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

func le24(v int) []byte { return []byte{byte(v), byte(v >> 8), byte(v >> 16)} }

func vp8x(flags byte, w, h int) []byte {
	return riffChunk("VP8X", append(append([]byte{flags, 0, 0, 0}, le24(w-1)...), le24(h-1)...))
}

func webpSimple(w, h int, c color.RGBA) []byte {
	return riff(riffChunk("VP8L", vp8l(w, h, c)))
}

// webpWithMetadata is a VP8X file with an Exif and an XMP chunk.
func webpWithMetadata(w, h int, c color.RGBA, tiffBlock []byte) []byte {
	return riff(vp8x(0x08|0x04, w, h), riffChunk("VP8L", vp8l(w, h, c)),
		riffChunk("EXIF", tiffBlock), riffChunk("XMP ", []byte("<x:xmpmeta>"+fakeDescription+"</x:xmpmeta>")))
}

// webpAnimated has two frames of different colours.
func webpAnimated(w, h int, first, second color.RGBA) []byte {
	frame := func(c color.RGBA) []byte {
		hdr := append(append(append(append(le24(0), le24(0)...), le24(w-1)...), le24(h-1)...), le24(100)...)
		hdr = append(hdr, 0)
		return riffChunk("ANMF", append(hdr, riffChunk("VP8L", vp8l(w, h, c))...))
	}
	return riff(vp8x(0x02, w, h), riffChunk("ANIM", []byte{0, 0, 0, 0, 0, 0}), frame(first), frame(second))
}

// heicGradient is a 64x48 HEIC made from a synthetic gradient with the macOS encoder (sips); the
// one in testdata is 623 bytes.
func heicGradient(t testing.TB) []byte {
	t.Helper()
	b, err := os.ReadFile("testdata/gradient.heic")
	if err != nil {
		t.Fatal(err)
	}
	return b
}

// withIrot sets the rotation of a HEIC, in steps of 90 degrees counter-clockwise.
func withIrot(t testing.TB, heic []byte, steps byte) []byte {
	t.Helper()
	i := bytes.Index(heic, []byte("irot"))
	if i < 0 {
		t.Fatal("no irot box in the HEIC fixture")
	}
	out := append([]byte{}, heic...)
	out[i+4] = steps
	return out
}

func ftyp(brand string) []byte {
	b := binary.BigEndian.AppendUint32(nil, 24)
	b = append(b, "ftyp"...)
	b = append(b, brand...)
	b = append(b, 0, 0, 0, 0)
	b = append(b, brand...)
	return append(b, "isom"...)
}

// gifHeaderOnly is a GIF whose screen and first frame claim w x h and that has no image data.
func gifHeaderOnly(w, h int) []byte {
	b := append([]byte("GIF89a"), le16(w)...)
	b = append(append(b, le16(h)...), 0, 0, 0)
	b = append(b, 0x2C, 0, 0, 0, 0)
	return append(append(append(b, le16(w)...), le16(h)...), 0)
}

func le16(v int) []byte { return []byte{byte(v), byte(v >> 8)} }

// pngHeaderOnly is a PNG that claims w x h and has no image data: a decoder would fail on it.
func pngHeaderOnly(w, h int) []byte {
	ihdr := binary.BigEndian.AppendUint32(nil, uint32(w))
	ihdr = binary.BigEndian.AppendUint32(ihdr, uint32(h))
	ihdr = append(ihdr, 8, 2, 0, 0, 0)
	return append(append([]byte("\x89PNG\r\n\x1a\n"), pngChunkOf("IHDR", ihdr)...), pngChunkOf("IEND", nil)...)
}

// jpegHeaderOnly is a JPEG with a frame header that claims w x h and no scan.
func jpegHeaderOnly(w, h int) []byte {
	sof := []byte{8}
	sof = binary.BigEndian.AppendUint16(sof, uint16(h))
	sof = binary.BigEndian.AppendUint16(sof, uint16(w))
	sof = append(sof, 1, 1, 0x11, 0)
	b := []byte{0xFF, 0xD8, 0xFF, 0xC0}
	b = binary.BigEndian.AppendUint16(b, uint16(len(sof)+2))
	b = append(append(b, sof...), 0xFF, 0xDA, 0, 8, 1, 1, 0, 0, 63, 0) // a scan header: Go reads the size up to it
	return append(b, 0xFF, 0xD9)
}

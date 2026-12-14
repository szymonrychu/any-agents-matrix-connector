package media

import (
	"bytes"
	"errors"
	"image/color"
	"math/rand/v2"
	"strings"
	"testing"

	"golang.org/x/image/webp"
)

func outbound(t *testing.T, data []byte, name string) Prepared {
	t.Helper()
	p, err := PrepareOutbound(data, name, testLimits())
	if err != nil {
		t.Fatalf("PrepareOutbound: %v", err)
	}
	return p
}

func leaks(data []byte) []string {
	var found []string
	for _, marker := range []string{fakeDescription, string(fakeGPS), "Exif\x00", "Author", "http://ns.adobe.com", "EXIF", "XMP "} {
		if bytes.Contains(data, []byte(marker)) {
			found = append(found, marker)
		}
	}
	return found
}

func TestOutbound_MetadataRemoved(t *testing.T) {
	t.Run("jpeg", func(t *testing.T) {
		plain := toJPEG(t, gradient(100, 80), 90)
		src := jpegWithExif(t, plain, tiff(0, true))
		if len(leaks(src)) == 0 {
			t.Fatal("the fixture holds no metadata")
		}
		p := outbound(t, src, "x.jpg")
		if l := leaks(p.Data); len(l) > 0 {
			t.Fatalf("output still holds %q", l)
		}
		if p.Mime != "image/jpeg" || p.MsgType != "m.image" || p.W != 100 || p.H != 80 {
			t.Fatalf("got %s %s %dx%d", p.Mime, p.MsgType, p.W, p.H)
		}
		samePixels(t, decodeAny(t, plain), decodeAny(t, p.Data))
		if !bytes.Equal(p.Data, plain) {
			t.Error("the output is not the original without its metadata segments")
		}
	})
	t.Run("png", func(t *testing.T) {
		plain := toPNG(t, gradient(50, 40))
		src := pngWithMetadata(t, plain, tiff(0, true))
		if len(leaks(src)) == 0 {
			t.Fatal("the fixture holds no metadata")
		}
		p := outbound(t, src, "x.png")
		if l := leaks(p.Data); len(l) > 0 {
			t.Fatalf("output still holds %q", l)
		}
		if p.Mime != "image/png" || p.W != 50 || p.H != 40 {
			t.Fatalf("got %s %dx%d", p.Mime, p.W, p.H)
		}
		samePixels(t, decodeAny(t, plain), decodeAny(t, p.Data))
		if !bytes.Equal(p.Data, plain) {
			t.Error("the output is not the original without its metadata chunks")
		}
	})
	t.Run("webp", func(t *testing.T) {
		c := color.RGBA{10, 200, 30, 255}
		src := webpWithMetadata(50, 40, c, tiff(0, true))
		if len(leaks(src)) == 0 {
			t.Fatal("the fixture holds no metadata")
		}
		p := outbound(t, src, "x.webp")
		if l := leaks(p.Data); len(l) > 0 {
			t.Fatalf("output still holds %q", l)
		}
		if p.Mime != "image/webp" || p.W != 50 || p.H != 40 {
			t.Fatalf("got %s %dx%d", p.Mime, p.W, p.H)
		}
		before, err := webp.Decode(bytes.NewReader(src))
		if err != nil {
			t.Fatal(err)
		}
		after, err := webp.Decode(bytes.NewReader(p.Data))
		if err != nil {
			t.Fatalf("output does not decode: %v", err)
		}
		samePixels(t, before, after)
		// The VP8X flags no longer announce Exif and XMP.
		if i := bytes.Index(p.Data, []byte("VP8X")); i >= 0 && p.Data[i+8]&0x0C != 0 {
			t.Errorf("VP8X flags %#x still announce metadata", p.Data[i+8])
		}
	})
}

func TestOutbound_CleanFilesComeBackUnchanged(t *testing.T) {
	for name, src := range map[string][]byte{
		"jpeg": toJPEG(t, gradient(50, 40), 90),
		"png":  toPNG(t, gradient(50, 40)),
		"webp": webpSimple(50, 40, red),
		"gif":  toGIF(t, gradient(50, 40)),
	} {
		if p := outbound(t, src, "f"); !bytes.Equal(p.Data, src) || p.W != 50 || p.H != 40 {
			t.Errorf("%s: changed or wrong size %dx%d", name, p.W, p.H)
		}
	}
}

func TestOutbound_OrientationIsKeptAloneAndPixelsStayTheSame(t *testing.T) {
	// A photo that is turned by its Exif tag must still show the right way up, and its position
	// must be gone. Only the orientation survives, in an Exif block of its own.
	jpg := jpegWithExif(t, toJPEG(t, quadrants(32, 16), 95), tiff(6, true))
	p := outbound(t, jpg, "x.jpg")
	if l := leaks(p.Data); len(l) != 1 || l[0] != "Exif\x00" {
		t.Fatalf("leaks: %q (only the Exif header of the orientation block may remain)", l)
	}
	if got := inbound(t, p.Data); got.W != 16 || got.H != 32 {
		t.Errorf("the orientation was lost: %dx%d", got.W, got.H)
	}
	samePixels(t, decodeAny(t, jpg), decodeAny(t, p.Data))

	png := pngWithMetadata(t, toPNG(t, quadrants(32, 16)), tiff(8, true))
	p = outbound(t, png, "x.png")
	if bytes.Contains(p.Data, []byte(fakeDescription)) || bytes.Contains(p.Data, fakeGPS) {
		t.Fatal("png leaks")
	}
	if got := inbound(t, p.Data); got.W != 16 || got.H != 32 {
		t.Errorf("png: the orientation was lost: %dx%d", got.W, got.H)
	}

	wp := webpWithMetadata(32, 16, red, tiff(6, true))
	p = outbound(t, wp, "x.webp")
	if bytes.Contains(p.Data, []byte(fakeDescription)) || bytes.Contains(p.Data, fakeGPS) {
		t.Fatal("webp leaks")
	}
	if _, err := webp.Decode(bytes.NewReader(p.Data)); err != nil {
		t.Fatalf("webp does not decode: %v", err)
	}
	if got := orientationOf(p.Data, "image/webp"); got != 6 {
		t.Errorf("webp orientation %d, want 6", got)
	}
}

func TestOutbound_JPEGSegmentsThatCarryDataAreDropped(t *testing.T) {
	plain := toJPEG(t, gradient(40, 30), 90)
	seg := func(marker byte, payload string) []byte {
		n := len(payload) + 2
		return append([]byte{0xFF, marker, byte(n >> 8), byte(n)}, payload...)
	}
	src := append([]byte{}, plain[:2]...)
	src = append(src, seg(0xE0, "JFIF\x00\x01\x01\x00\x00\x01\x00\x01\x00\x00")...)
	src = append(src, seg(0xE0, "JFXX\x00"+fakeDescription)...)
	src = append(src, seg(0xE2, "MPF\x00"+fakeDescription)...)
	src = append(src, seg(0xE2, "ICC_PROFILE\x00\x01\x01profile")...)
	src = append(src, seg(0xED, "Photoshop 3.0\x00"+fakeDescription)...)
	src = append(src, seg(0xEC, "Ducky"+fakeDescription)...)
	src = append(src, plain[2:]...)
	src = append(src, []byte("trailing "+fakeDescription)...)
	p := outbound(t, src, "x.jpg")
	if bytes.Contains(p.Data, []byte(fakeDescription)) {
		t.Fatal("a segment or the trailer was kept")
	}
	for _, keep := range []string{"JFIF\x00", "ICC_PROFILE\x00"} {
		if !bytes.Contains(p.Data, []byte(keep)) {
			t.Errorf("%q was dropped", keep)
		}
	}
	samePixels(t, decodeAny(t, plain), decodeAny(t, p.Data))
}

func TestOutbound_BrokenImagesAreRefusedNotPassedOn(t *testing.T) {
	jpg := jpegWithExif(t, toJPEG(t, gradient(40, 30), 90), tiff(0, true))
	pngSrc := pngWithMetadata(t, toPNG(t, gradient(40, 30)), tiff(0, true))
	for name, data := range map[string][]byte{
		"truncated jpeg":        jpg[:len(jpg)-300],
		"jpeg segment too long": append(append([]byte{}, jpg[:2]...), 0xFF, 0xE1, 0xFF, 0xFF, 'E', 'x'),
		"truncated png":         pngSrc[:len(pngSrc)-20],
		"png with a bad crc":    append(append([]byte{}, pngSrc[:40]...), append([]byte{pngSrc[40] ^ 1}, pngSrc[41:]...)...),
		"truncated webp":        webpWithMetadata(40, 30, red, tiff(0, true))[:60],
		"webp chunk too long":   append(webpSimple(40, 30, red)[:16], 0xFF, 0xFF, 0xFF, 0x7F),
		"riff that is no webp":  append([]byte("RIFF\x04\x00\x00\x00WEBP"), 1, 2, 3, 4),
		"gif header only":       []byte("GIF89a"),
	} {
		t.Run(name, func(t *testing.T) {
			_, err := PrepareOutbound(data, "f", testLimits())
			wantRefused(t, err, "undecodable")
		})
	}
}

func TestOutbound_BrokenFilesGiveRefusedNeverAPanic(t *testing.T) {
	r := rand.New(rand.NewPCG(7, 8))
	good := map[string][]byte{
		"jpeg": jpegWithExif(t, toJPEG(t, quadrants(64, 48), 80), tiff(6, true)),
		"png":  pngWithMetadata(t, toPNG(t, quadrants(64, 48)), tiff(6, true)),
		"webp": webpWithMetadata(64, 48, red, tiff(6, true)),
		"gif":  toGIF(t, quadrants(64, 48)),
	}
	for name, src := range good {
		t.Run(name, func(t *testing.T) {
			for i := 0; i < 200; i++ {
				data := append([]byte{}, src...)
				switch i % 3 {
				case 0:
					data = data[:r.IntN(len(data))]
				case 1:
					for k := 0; k < 6; k++ {
						data[4+r.IntN(len(data)-4)] ^= byte(1 + r.IntN(255))
					}
				case 2:
					for k := 12; k < len(data); k++ {
						data[k] = byte(r.UintN(256))
					}
				}
				if _, err := PrepareOutbound(data, "f", testLimits()); err != nil {
					var ref *Refused
					if !errors.As(err, &ref) {
						t.Fatalf("variant %d: error %T is not *Refused: %v", i, err, err)
					}
				}
			}
		})
	}
}

func TestOutbound_MsgTypeCapsAndNames(t *testing.T) {
	l := testLimits()
	l.ImageMaxBytes, l.FileMaxBytes = 2000, 5000
	tests := []struct {
		name    string
		data    []byte
		file    string
		mime    string
		msgType string
		outName string
	}{
		{"png", toPNG(t, gradient(8, 8)), "out/My Chart (1).png", "image/png", "m.image", "My_Chart__1_.png"},
		{"webp", webpSimple(8, 8, red), "a.webp", "image/webp", "m.image", "a.webp"},
		{"video", append(ftyp("qt  "), 1), "m.mov", "video/quicktime", "m.video", "m.mov"},
		{"audio", []byte("OggSrest"), "m.ogg", "audio/ogg", "m.audio", "m.ogg"},
		{"pdf", []byte("%PDF-1.4"), "doc.pdf", "application/pdf", "m.file", "doc.pdf"},
		{"heic goes as a file", heicGradient(t), "IMG.HEIC", "image/heic", "m.file", "IMG.HEIC"},
		{"unnamed", []byte("hello"), "", "text/plain", "m.file", "file"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			p, err := PrepareOutbound(tt.data, tt.file, l)
			if err != nil {
				t.Fatal(err)
			}
			if p.Mime != tt.mime || p.MsgType != tt.msgType || p.Name != tt.outName {
				t.Fatalf("got %s %s %q", p.Mime, p.MsgType, p.Name)
			}
		})
	}
	// An image has the lower cap, other files the higher one; the size is judged on the input.
	big := toPNG(t, noise(60, 60))
	if len(big) < 2000 || len(big) > 5000+100000 {
		t.Fatalf("fixture size %d", len(big))
	}
	_, err := PrepareOutbound(big, "x.png", l)
	wantRefused(t, err, "too_large")
	if _, err := PrepareOutbound(append([]byte("%PDF-1.4"), make([]byte, 4000)...), "x.pdf", l); err != nil {
		t.Errorf("a file under the file cap: %v", err)
	}
	_, err = PrepareOutbound(append([]byte("%PDF-1.4"), make([]byte, 6000)...), "x.pdf", l)
	wantRefused(t, err, "too_large")
}

func TestOutbound_MimeFromExtensionNeverMakesMedia(t *testing.T) {
	tests := []struct {
		data []byte
		name string
		want string
	}{
		{[]byte("\x00\x01\x02"), "x.docx", "application/vnd.openxmlformats-officedocument.wordprocessingml.document"},
		{[]byte("\x00\x01\x02"), "x.xlsx", "application/vnd.openxmlformats-officedocument.spreadsheetml.sheet"},
		{[]byte("\x00\x01\x02"), "x.zip", "application/zip"},
		{[]byte("\x00\x01\x02"), "x.CSV", "text/csv"},
		{[]byte("PK\x03\x04\x00"), "x.png", "application/octet-stream"},
		{[]byte("\x00\x01"), "x.mp4", "application/octet-stream"},
		{[]byte("\x00\x01"), "x.mp3", "application/octet-stream"},
		{[]byte("\x00\x01"), "noext", "application/octet-stream"},
		{toPNG(t, gradient(8, 8)), "x.bin", "image/png"},
	}
	for _, tt := range tests {
		p := outbound(t, tt.data, tt.name)
		if p.Mime != tt.want || p.MsgType != "m.file" && !strings.HasPrefix(tt.want, "image/") {
			t.Errorf("%q: got %s %s, want %s", tt.name, p.Mime, p.MsgType, tt.want)
		}
	}
}

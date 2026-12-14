package media

import (
	"bytes"
	"encoding/binary"
	"os"
	"testing"
	"time"
)

// Forged HEIC structures: only the parser has to read them, so no encoder is needed.

func box(typ string, body ...[]byte) []byte {
	b := bytes.Join(body, nil)
	return append(append(binary.BigEndian.AppendUint32(nil, uint32(len(b)+8)), typ...), b...)
}

func fullbox(typ string, version byte, body ...[]byte) []byte {
	return box(typ, append([][]byte{{version, 0, 0, 0}}, body...)...)
}

// heicFile wraps meta children into a file that starts with an ftyp box.
func heicFile(children ...[]byte) []byte {
	return append(box("ftyp", []byte("heic\x00\x00\x00\x00mif1")), fullbox("meta", 0, children...)...)
}

// msbBits writes bits most significant first, as HEVC does.
type msbBits struct {
	b []byte
	n int
}

func (w *msbBits) put(v uint64, n int) {
	for i := n - 1; i >= 0; i-- {
		if w.n%8 == 0 {
			w.b = append(w.b, 0)
		}
		w.b[len(w.b)-1] |= byte(v>>i&1) << (7 - w.n%8)
		w.n++
	}
}

// ue writes an Exp-Golomb code number.
func (w *msbBits) ue(v uint64) {
	v++
	n := 0
	for v>>n > 1 {
		n++
	}
	w.put(0, n)
	w.put(v, n+1)
}

// sps is an HEVC sequence parameter set NAL unit (without emulation prevention: the profile bits
// are all ones, so no 00 00 03 pattern can occur) that says a picture of w x h.
func sps(w, h uint64) []byte {
	var b msbBits
	b.put(0, 4) // video parameter set id
	b.put(0, 3) // max sub layers - 1
	b.put(1, 1) // temporal id nesting
	b.put(^uint64(0), 64)
	b.put(^uint64(0), 32) // general profile, tier and level: 96 bits
	b.ue(0)               // parameter set id
	b.ue(1)               // chroma format
	b.ue(w)
	b.ue(h)
	b.put(1, 1) // stop bit
	return append([]byte{0x42, 0x01}, b.b...)
}

func hvcC(nals ...[]byte) []byte {
	b := make([]byte, 22)
	b = append(b, 1, 0x80|33)
	b = binary.BigEndian.AppendUint16(b, uint16(len(nals)))
	for _, n := range nals {
		b = binary.BigEndian.AppendUint16(b, uint16(len(n)))
		b = append(b, n...)
	}
	return box("hvcC", b)
}

func ispe(w, h uint32) []byte {
	return fullbox("ispe", 0, binary.BigEndian.AppendUint32(nil, w), binary.BigEndian.AppendUint32(nil, h))
}

func iprp(props ...[]byte) []byte { return box("iprp", box("ipco", props...)) }

func TestHEIC_SPSSizeIsRead(t *testing.T) {
	for _, tt := range [][2]uint64{{64, 48}, {4100, 4146}, {1, 1}, {16383, 16383}} {
		w, h, err := spsSize(sps(tt[0], tt[1]))
		if err != nil || w != tt[0] || h != tt[1] {
			t.Errorf("%v: got %d x %d, %v", tt, w, h, err)
		}
	}
}

func TestHEIC_LieAboutTheSPSSizeIsSeen(t *testing.T) {
	// ispe says 64x48 and the coded picture says 4100x4146: the decoder would produce the latter.
	file := heicFile(iprp(ispe(64, 48), hvcC(sps(4100, 4146))))
	n, err := heicPixels(file)
	if err != nil || n != 4100*4146 {
		t.Fatalf("got %d, %v", n, err)
	}
}

func TestHEIC_SideThatOverflowsAProductIsRefused(t *testing.T) {
	// 2^32 times 2^32 is 0 in 64 bits; every side above 2^20 is refused before any product.
	huge := uint64(1) << 32
	if _, _, err := spsSize(sps(huge, huge)); err == nil {
		t.Error("spsSize accepted 2^32 x 2^32")
	}
	if _, _, err := hevcSize(hvcC(sps(huge, huge))[8:]); err == nil {
		t.Error("hevcSize accepted 2^32 x 2^32")
	}
	if _, err := heicPixels(heicFile(iprp(hvcC(sps(huge, huge))))); err == nil {
		t.Error("heicPixels accepted a huge SPS")
	}
	if _, err := heicPixels(heicFile(iprp(ispe(1<<31, 1<<31)))); err == nil {
		t.Error("heicPixels accepted a huge ispe")
	}
	grid := append([]byte{0, 1, 0, 0}, binary.BigEndian.AppendUint32(nil, 1<<31)...)
	grid = binary.BigEndian.AppendUint32(grid, 1<<31)
	if _, _, _, err := heicDerived("grid", grid); err != nil {
		t.Fatal(err) // read as it says; the caller refuses the size
	}
	file := gridFile(grid)
	if _, err := heicPixels(file); err == nil {
		t.Error("heicPixels accepted a huge grid")
	}
}

// gridFile has one grid item whose descriptor sits in idat.
func gridFile(descriptor []byte) []byte {
	infe := fullbox("infe", 2, []byte{0, 1, 0, 0}, []byte("grid"), []byte{0})
	iinf := fullbox("iinf", 0, []byte{0, 1}, infe)
	// iloc v1: offset 4 bytes, length 4 bytes, base 0, index 0; one item, method 1 (idat).
	iloc := fullbox("iloc", 1, []byte{0x44, 0x00}, []byte{0, 1}, []byte{0, 1, 0, 1, 0, 0, 0, 1},
		binary.BigEndian.AppendUint32(nil, 0), binary.BigEndian.AppendUint32(nil, uint32(len(descriptor))))
	return heicFile(iinf, iloc, box("idat", descriptor))
}

func TestHEIC_GridDescriptorInIdatIsRead(t *testing.T) {
	grid := append([]byte{0, 0, 1, 1}, binary.BigEndian.AppendUint16(nil, 640)...)
	grid = binary.BigEndian.AppendUint16(grid, 480)
	n, err := heicPixels(gridFile(grid))
	if err != nil || n != 640*480 {
		t.Fatalf("got %d, %v", n, err)
	}
}

func TestHEIC_ForgedIlocCannotKeepTheParserBusy(t *testing.T) {
	// 65535 items of 65535 extents each, no bytes for any extent: 4 billion rounds if believed.
	var items []byte
	for i := 0; i < 65535; i++ {
		items = append(items, 0, 1, 0, 0, 0xff, 0xff) // id, data reference, extent count
	}
	for _, sizes := range [][]byte{{0x00, 0x00}, {0x44, 0x00}} {
		iloc := fullbox("iloc", 0, sizes, []byte{0xff, 0xff}, items)
		start := time.Now()
		_, err := heicPixels(heicFile(iloc))
		if err == nil {
			t.Errorf("sizes %x: accepted", sizes)
		}
		if d := time.Since(start); d > 200*time.Millisecond {
			t.Errorf("sizes %x: took %v", sizes, d)
		}
	}
	// A count of items that the bytes cannot hold is refused at once, also in version 2.
	iloc := fullbox("iloc", 2, []byte{0x00, 0x00}, []byte{0xff, 0xff, 0xff, 0xff}, []byte{1, 2, 3})
	start := time.Now()
	if _, err := heicPixels(heicFile(iloc)); err == nil || time.Since(start) > 200*time.Millisecond {
		t.Errorf("huge item count: %v after %v", err, time.Since(start))
	}
}

func TestHEIC_OffsetsThatWrapAreRefused(t *testing.T) {
	infe := fullbox("infe", 2, []byte{0, 1, 0, 0}, []byte("grid"), []byte{0})
	iinf := fullbox("iinf", 0, []byte{0, 1}, infe)
	for name, c := range map[string]struct{ base, off, ln uint64 }{
		"offset plus length wraps": {0, ^uint64(0) - 1, 4},
		"base plus offset wraps":   {^uint64(0), 5, 1},
		"length past the file":     {0, 8, 1 << 40},
	} {
		put := func(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
		iloc := fullbox("iloc", 1, []byte{0x88, 0x80}, []byte{0, 1}, []byte{0, 1, 0, 0, 0, 0}, put(c.base),
			[]byte{0, 1}, put(c.off), put(c.ln))
		if _, err := heicPixels(heicFile(iinf, iloc)); err == nil {
			t.Errorf("%s: accepted", name)
		}
	}
}

func TestHEIC_PaddingAfterTheLastBoxIsFine(t *testing.T) {
	file := append(heicFile(iprp(ispe(64, 48))), 0, 0, 0, 0, 0)
	if n, err := heicPixels(file); err != nil || n != 64*48 {
		t.Fatalf("got %d, %v", n, err)
	}
	for _, pad := range []int{1, 7} {
		if _, err := heicPixels(append(heicFile(iprp(ispe(64, 48))), make([]byte, pad)...)); err != nil {
			t.Errorf("%d bytes of padding: %v", pad, err)
		}
	}
}

func FuzzHEICPixels(f *testing.F) {
	for _, name := range []string{"testdata/gradient.heic", "testdata/solid-17mp.heic"} {
		b, err := os.ReadFile(name)
		if err != nil {
			f.Fatal(err)
		}
		f.Add(b)
	}
	f.Add(heicFile(iprp(ispe(64, 48), hvcC(sps(64, 48)))))
	f.Add(gridFile(append([]byte{0, 0, 1, 1}, 2, 128, 1, 224)))
	f.Fuzz(func(t *testing.T, data []byte) {
		start := time.Now()
		_, _ = heicPixels(data) // must neither panic nor run long
		if d := time.Since(start); d > time.Second {
			t.Fatalf("took %v", d)
		}
	})
}

func TestHEIC_BasePlusOffsetThatWrapsToAValidDescriptorIsRefused(t *testing.T) {
	grid := append([]byte{0, 0, 1, 1}, binary.BigEndian.AppendUint16(nil, 640)...)
	grid = binary.BigEndian.AppendUint16(grid, 480)
	infe := fullbox("infe", 2, []byte{0, 1, 0, 0}, []byte("grid"), []byte{0})
	iinf := fullbox("iinf", 0, []byte{0, 1}, infe)
	put := func(v uint64) []byte { return binary.BigEndian.AppendUint64(nil, v) }
	// base 2^64-1 plus offset 1 wraps to 0: the start of idat, where a good descriptor is.
	iloc := fullbox("iloc", 1, []byte{0x88, 0x80}, []byte{0, 1}, []byte{0, 1, 0, 1, 0, 0}, put(^uint64(0)),
		[]byte{0, 1}, put(1), put(uint64(len(grid))))
	if n, err := heicPixels(heicFile(iinf, iloc, box("idat", grid))); err == nil {
		t.Fatalf("accepted, %d pixels", n)
	}
}

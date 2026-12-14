package media

import (
	"bytes"
	"encoding/binary"
	"errors"
)

// The HEIC decoder (gen2brain/heic, WebAssembly) believes the size in the ispe box when it reports
// a size, but decodes what the file codes: a grid item says its output size in its own descriptor,
// a coded picture in its HEVC parameter set. A file can therefore claim a small picture and decode
// to a huge one. heicPixels reads every one of these sizes from the file, so that PrepareInbound
// can judge the largest of them before the decoder runs. A file that cannot be read this way is
// refused.

// maxSide is the longest side that is looked at; a longer one is refused before any multiplication.
const maxSide = 1 << 20

var errHEIC = errors.New("heic: structure not understood")

// heicSlots limits how many HEIC decodes run at once: each takes memory in proportion to the picture.
var heicSlots = make(chan struct{}, 2)

type heicBox struct {
	typ  string
	body []byte // after the header
}

// heicBoxes reads a run of ISO base media file boxes.
func heicBoxes(b []byte) ([]heicBox, error) {
	var out []heicBox
	for len(b) > 0 {
		if len(b) < 8 { // padding after the last box
			break
		}
		size, hdr := uint64(binary.BigEndian.Uint32(b)), 8
		switch size {
		case 1:
			if len(b) < 16 {
				return nil, errHEIC
			}
			size, hdr = binary.BigEndian.Uint64(b[8:]), 16
		case 0:
			size = uint64(len(b))
		}
		if size < uint64(hdr) || size > uint64(len(b)) {
			return nil, errHEIC
		}
		out = append(out, heicBox{string(b[4:8]), b[hdr:size]})
		b = b[size:]
	}
	return out, nil
}

func heicFind(boxes []heicBox, typ string) []byte {
	for _, b := range boxes {
		if b.typ == typ {
			return b.body
		}
	}
	return nil
}

type heicItem struct {
	typ        string
	method     int
	offset, ln uint64
	located    bool
}

// heicPixels is the largest number of pixels that decoding the file could produce: the largest of
// every ispe size, every HEVC picture size, every grid or overlay output size, and half the area
// of all tiles of a grid (they cover the output about once).
func heicPixels(data []byte) (int64, error) {
	top, err := heicBoxes(data)
	if err != nil {
		return 0, err
	}
	meta := heicFind(top, "meta")
	if len(meta) < 4 {
		return 0, errHEIC
	}
	boxes, err := heicBoxes(meta[4:])
	if err != nil {
		return 0, err
	}
	var most, coded int64 // coded is the largest picture that is coded as a picture
	note := func(w, h uint64) error {
		if w == 0 || h == 0 || w > maxSide || h > maxSide {
			return errHEIC
		}
		most = max(most, int64(w*h))
		return nil
	}
	if iprp := heicFind(boxes, "iprp"); iprp != nil {
		kids, err := heicBoxes(iprp)
		if err != nil {
			return 0, err
		}
		props, err := heicBoxes(heicFind(kids, "ipco"))
		if err != nil {
			return 0, err
		}
		for _, p := range props {
			switch p.typ {
			case "ispe":
				if len(p.body) < 12 {
					return 0, errHEIC
				}
				if err := note(uint64(binary.BigEndian.Uint32(p.body[4:])), uint64(binary.BigEndian.Uint32(p.body[8:]))); err != nil {
					return 0, err
				}
			case "hvcC":
				w, h, err := hevcSize(p.body)
				if err != nil {
					return 0, err
				}
				if err := note(w, h); err != nil {
					return 0, err
				}
				coded = max(coded, int64(w*h))
			}
		}
	}
	items, err := heicItems(boxes)
	if err != nil {
		return 0, err
	}
	idat := heicFind(boxes, "idat")
	for _, it := range items {
		if it.typ != "grid" && it.typ != "iovl" {
			continue
		}
		var d []byte
		switch {
		case !it.located:
			return 0, errHEIC
		case it.method == 0 && fits(it.offset, it.ln, len(data)):
			d = data[it.offset : it.offset+it.ln]
		case it.method == 1 && fits(it.offset, it.ln, len(idat)):
			d = idat[it.offset : it.offset+it.ln]
		default:
			return 0, errHEIC
		}
		w, h, tiles, err := heicDerived(it.typ, d)
		if err != nil {
			return 0, err
		}
		if err := note(w, h); err != nil {
			return 0, err
		}
		most = max(most, int64(tiles)*coded/2) // tiles cover the output, a little more than once
	}
	return most, nil
}

// fits tells that offset+length lies inside size bytes, without any sum that could wrap.
func fits(offset, length uint64, size int) bool {
	return offset <= uint64(size) && length <= uint64(size)-offset
}

// heicDerived reads the output size of a grid or overlay descriptor, and the number of tiles.
func heicDerived(typ string, d []byte) (w, h, tiles uint64, err error) {
	var at int
	tiles = 1
	if typ == "grid" {
		if len(d) < 8 {
			return 0, 0, 0, errHEIC
		}
		tiles, at = (uint64(d[2])+1)*(uint64(d[3])+1), 4
	} else {
		if len(d) < 10 {
			return 0, 0, 0, errHEIC
		}
		at = 10
	}
	if d[1]&1 == 1 {
		if len(d) < at+8 {
			return 0, 0, 0, errHEIC
		}
		return uint64(binary.BigEndian.Uint32(d[at:])), uint64(binary.BigEndian.Uint32(d[at+4:])), tiles, nil
	}
	if len(d) < at+4 {
		return 0, 0, 0, errHEIC
	}
	return uint64(binary.BigEndian.Uint16(d[at:])), uint64(binary.BigEndian.Uint16(d[at+2:])), tiles, nil
}

// heicItems joins the item types of iinf with the locations of iloc.
func heicItems(meta []heicBox) (map[uint32]*heicItem, error) {
	items := map[uint32]*heicItem{}
	if iinf := heicFind(meta, "iinf"); iinf != nil {
		if len(iinf) < 6 {
			return nil, errHEIC
		}
		skip := 6
		if iinf[0] != 0 {
			skip = 8
		}
		if len(iinf) < skip {
			return nil, errHEIC
		}
		entries, err := heicBoxes(iinf[skip:])
		if err != nil {
			return nil, err
		}
		for _, e := range entries {
			if e.typ != "infe" || len(e.body) < 12 || e.body[0] < 2 {
				continue
			}
			var id uint32
			var rest []byte
			if e.body[0] == 2 {
				id, rest = uint32(binary.BigEndian.Uint16(e.body[4:])), e.body[6:]
			} else {
				id, rest = binary.BigEndian.Uint32(e.body[4:]), e.body[8:]
			}
			if len(rest) < 6 {
				return nil, errHEIC
			}
			items[id] = &heicItem{typ: string(rest[2:6])}
		}
	}
	iloc := heicFind(meta, "iloc")
	if iloc == nil {
		return items, nil
	}
	if len(iloc) < 8 {
		return nil, errHEIC
	}
	r := &byteReader{b: iloc[4:]}
	version := iloc[0]
	sizes, more := r.u(1), r.u(1)
	offSize, lenSize, baseSize, indexSize := int(sizes>>4), int(sizes&15), int(more>>4), int(more&15)
	var count uint64
	if version < 2 {
		count = r.u(2)
	} else {
		count = r.u(4)
	}
	// Every item takes at least its id, a data reference and an extent count; every extent takes
	// at least one byte. The work is therefore bounded by the bytes that are there.
	idSize := 2
	if version >= 2 {
		idSize = 4
	}
	if count > uint64(len(r.b)/(idSize+4)) {
		return nil, errHEIC
	}
	extentSize := offSize + lenSize
	if version >= 1 && indexSize > 0 {
		extentSize += indexSize
	}
	for i := uint64(0); i < count && !r.bad; i++ {
		var id uint64
		if version < 2 {
			id = r.u(2)
		} else {
			id = r.u(4)
		}
		method := uint64(0)
		if version >= 1 {
			method = r.u(2) & 15
		}
		r.u(2) // data reference index
		base := r.u(baseSize)
		extents := r.u(2)
		if extents > 0 && (extentSize == 0 || extents > uint64(len(r.b)/extentSize)) {
			return nil, errHEIC
		}
		var first heicItem
		for e := uint64(0); e < extents && !r.bad; e++ {
			if version >= 1 && indexSize > 0 {
				r.u(indexSize)
			}
			off, ln := r.u(offSize), r.u(lenSize)
			if e == 0 {
				if off > ^uint64(0)-base {
					return nil, errHEIC
				}
				first = heicItem{method: int(method), offset: base + off, ln: ln, located: true}
			}
		}
		if it := items[uint32(id)]; it != nil {
			it.method, it.offset, it.ln, it.located = first.method, first.offset, first.ln, first.located
		}
	}
	if r.bad {
		return nil, errHEIC
	}
	return items, nil
}

// byteReader reads big-endian numbers of 0 to 8 bytes; bad is set when it runs out.
type byteReader struct {
	b   []byte
	bad bool
}

func (r *byteReader) u(n int) uint64 {
	if n > 8 || n > len(r.b) {
		r.bad = true
		return 0
	}
	var v uint64
	for _, c := range r.b[:n] {
		v = v<<8 | uint64(c)
	}
	r.b = r.b[n:]
	return v
}

// hevcSize is the largest picture size among the sequence parameter sets in an hvcC box.
func hevcSize(hvcC []byte) (w, h uint64, err error) {
	if len(hvcC) < 23 {
		return 0, 0, errHEIC
	}
	r := &byteReader{b: hvcC[22:]}
	arrays := r.u(1)
	for i := uint64(0); i < arrays && !r.bad; i++ {
		typ := r.u(1) & 0x3f
		n := r.u(2)
		for j := uint64(0); j < n && !r.bad; j++ {
			ln := int(r.u(2))
			if ln > len(r.b) {
				return 0, 0, errHEIC
			}
			nal := r.b[:ln]
			r.b = r.b[ln:]
			if typ != 33 {
				continue
			}
			sw, sh, err := spsSize(nal)
			if err != nil {
				return 0, 0, err
			}
			if sw*sh > w*h {
				w, h = sw, sh
			}
		}
	}
	if r.bad || w == 0 {
		return 0, 0, errHEIC
	}
	return w, h, nil
}

type bitReader struct {
	b   []byte
	pos int
	bad bool
}

func (r *bitReader) bit() uint64 {
	if r.pos>>3 >= len(r.b) {
		r.bad = true
		return 0
	}
	v := r.b[r.pos>>3] >> (7 - r.pos&7) & 1
	r.pos++
	return uint64(v)
}

func (r *bitReader) bits(n int) uint64 {
	var v uint64
	for i := 0; i < n; i++ {
		v = v<<1 | r.bit()
	}
	return v
}

func (r *bitReader) ue() uint64 {
	zeros := 0
	for r.bit() == 0 && !r.bad {
		if zeros++; zeros > 32 {
			r.bad = true
		}
	}
	if r.bad {
		return 0
	}
	return 1<<zeros - 1 + r.bits(zeros)
}

// spsSize reads the picture size from an HEVC sequence parameter set NAL unit.
func spsSize(nal []byte) (w, h uint64, err error) {
	if len(nal) < 3 {
		return 0, 0, errHEIC
	}
	rbsp := bytes.ReplaceAll(nal[2:], []byte{0, 0, 3}, []byte{0, 0})
	r := &bitReader{b: rbsp}
	r.bits(4) // video parameter set id
	subLayers := int(r.bits(3))
	r.bits(1)  // temporal id nesting
	r.bits(96) // general profile, tier and level
	var profile, level [8]bool
	for i := 0; i < subLayers; i++ {
		profile[i], level[i] = r.bit() == 1, r.bit() == 1
	}
	if subLayers > 0 {
		r.bits(2 * (8 - subLayers))
	}
	for i := 0; i < subLayers; i++ {
		if profile[i] {
			r.bits(88)
		}
		if level[i] {
			r.bits(8)
		}
	}
	r.ue() // parameter set id
	if r.ue() == 3 {
		r.bit()
	}
	w, h = r.ue(), r.ue()
	if r.bad || w == 0 || h == 0 || w > maxSide || h > maxSide {
		return 0, 0, errHEIC
	}
	return w, h, nil
}

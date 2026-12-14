package media

import (
	"bytes"
	"encoding/binary"
	"hash/crc32"
	"image"
	_ "image/gif" // registers the formats image.DecodeConfig reads
	_ "image/jpeg"
	_ "image/png"
	"mime"
	"path"
	"strings"
)

var msgTypes = map[string]string{
	"image/jpeg": "m.image", "image/png": "m.image", "image/gif": "m.image", "image/webp": "m.image",
	"video/mp4": "m.video", "video/quicktime": "m.video", "video/webm": "m.video",
	"audio/mpeg": "m.audio", "audio/mp4": "m.audio", "audio/wav": "m.audio", "audio/ogg": "m.audio",
}

const office = "application/vnd.openxmlformats-officedocument"

var extensionMimes = map[string]string{
	".docx": office + ".wordprocessingml.document",
	".xlsx": office + ".spreadsheetml.sheet",
	".pptx": office + ".presentationml.presentation",
	".zip":  "application/zip",
	".csv":  "text/csv",
	".md":   "text/markdown",
}

// PrepareOutbound readies a file that an agent sends to a room: its type from its bytes, its
// Matrix message type, a safe name, the size cap of that type (ImageMaxBytes for images,
// FileMaxBytes for the rest), and for JPEG, PNG, WebP and GIF the removal of everything that
// is not picture: Exif, XMP, text chunks, comments, thumbnails and trailing data. The pixels are
// not touched, because the image is not decoded and encoded again. An Exif orientation, which
// decides which way up a viewer shows the picture, is the one thing that stays, in a block of
// its own. A file that cannot be inspected is refused; the original never passes on.
func PrepareOutbound(data []byte, name string, l Limits) (p Prepared, err error) {
	defer func() {
		if recover() != nil {
			p, err = Prepared{}, refused(ReasonUndecodable)
		}
	}()
	m := outboundMime(data, name)
	msgType := outboundMsgType(m)
	limit := l.FileMaxBytes
	if msgType == "m.image" {
		limit = l.ImageMaxBytes
	}
	if int64(len(data)) > limit {
		return Prepared{}, refused(ReasonTooLarge)
	}
	out := Prepared{Data: data, Mime: m, Ext: extOf(m), MsgType: msgType, Name: SafeName(name)}
	switch m {
	case "image/jpeg", "image/png", "image/webp", "image/gif":
		out.Data, out.W, out.H, err = stripMetadata(data, m)
		if err != nil {
			return Prepared{}, err
		}
		if int64(len(out.Data)) > limit {
			return Prepared{}, refused(ReasonTooLarge)
		}
	}
	return out, nil
}

func outboundMsgType(m string) string {
	if t, ok := msgTypes[m]; ok {
		return t
	}
	return "m.file"
}

// outboundMime is the sniffed mime; an unrecognised file may take a mime from its extension, but
// never an image, video or audio one: an extension does not make a file media.
func outboundMime(data []byte, name string) string {
	m := Sniff(data)
	if m != "application/octet-stream" {
		return m
	}
	ext := strings.ToLower(path.Ext(name))
	guess := extensionMimes[ext]
	if guess == "" && ext != "" {
		guess, _, _ = strings.Cut(mime.TypeByExtension(ext), ";")
	}
	if guess != "" && !strings.HasPrefix(guess, "image/") && !strings.HasPrefix(guess, "video/") && !strings.HasPrefix(guess, "audio/") {
		return guess
	}
	return m
}

// stripMetadata returns data of the mime type m without metadata, and the size of the picture.
func stripMetadata(data []byte, m string) (out []byte, w, h int, err error) {
	switch m {
	case "image/jpeg":
		out, err = stripJPEG(data)
	case "image/png":
		out, err = stripPNG(data)
	case "image/webp":
		out, w, h, err = stripWebP(data)
	default: // gif: kept as it is after a check that it is one
		out = data
	}
	if err != nil {
		return nil, 0, 0, err
	}
	if w == 0 {
		cfg, _, cerr := image.DecodeConfig(bytes.NewReader(out))
		if cerr != nil {
			return nil, 0, 0, refused(ReasonUndecodable)
		}
		w, h = cfg.Width, cfg.Height
	}
	return out, w, h, nil
}

// exifOrientation is the orientation (1 to 8) in a TIFF block as Exif and PNG and WebP carry it,
// with or without the "Exif\0\0" prefix of JPEG. 1 when there is none or it is not valid.
func exifOrientation(b []byte) int {
	b = bytes.TrimPrefix(b, []byte("Exif\x00\x00"))
	if len(b) < 8 {
		return 1
	}
	var bo binary.ByteOrder
	switch string(b[:4]) {
	case "II*\x00":
		bo = binary.LittleEndian
	case "MM\x00*":
		bo = binary.BigEndian
	default:
		return 1
	}
	ifd := int64(bo.Uint32(b[4:8]))
	if ifd+2 > int64(len(b)) {
		return 1
	}
	n := int64(bo.Uint16(b[ifd:]))
	for i := int64(0); i < n; i++ {
		e := ifd + 2 + i*12
		if e+12 > int64(len(b)) {
			return 1
		}
		if bo.Uint16(b[e:]) == 0x0112 && bo.Uint16(b[e+2:]) == 3 && bo.Uint32(b[e+4:]) == 1 {
			if o := int(bo.Uint16(b[e+8:])); o >= 1 && o <= 8 {
				return o
			}
			return 1
		}
	}
	return 1
}

// orientationBlock is a TIFF block that holds only an orientation.
func orientationBlock(o int) []byte {
	b := []byte("MM\x00*\x00\x00\x00\x08\x00\x01")
	b = append(b, 0x01, 0x12, 0x00, 0x03, 0x00, 0x00, 0x00, 0x01, 0x00, byte(o), 0x00, 0x00)
	return append(b, 0, 0, 0, 0)
}

// orientationOf is the Exif orientation of an image file of type m, 1 when it has none or the
// file cannot be read.
func orientationOf(data []byte, m string) int {
	switch m {
	case "image/jpeg":
		if segs, err := jpegSegments(data); err == nil {
			return jpegOrientation(data, segs)
		}
	case "image/png":
		if chunks, err := pngChunks(data); err == nil {
			return pngOrientation(data, chunks)
		}
	case "image/webp":
		if items, err := riffItems(data); err == nil {
			return webpOrientation(items)
		}
	}
	return 1
}

// ---- JPEG

type jpegSegment struct {
	marker     byte
	start, end int // data[start:end] holds the marker, the length and the payload (and for a scan its data)
}

// jpegSegments splits a JPEG into segments up to and including the end of image marker. Anything
// after it is not part of the picture. A file that does not end in that marker is an error.
func jpegSegments(data []byte) ([]jpegSegment, error) {
	if len(data) < 4 || data[0] != 0xFF || data[1] != 0xD8 {
		return nil, refused(ReasonUndecodable)
	}
	var segs []jpegSegment
	pos := 2
	for {
		if pos+2 > len(data) || data[pos] != 0xFF {
			return nil, refused(ReasonUndecodable)
		}
		for pos+2 < len(data) && data[pos+1] == 0xFF { // fill bytes
			pos++
		}
		m := data[pos+1]
		switch {
		case m == 0xD9:
			return append(segs, jpegSegment{m, pos, pos + 2}), nil
		case m == 0x00 || m == 0xD8 || (m >= 0xD0 && m <= 0xD7):
			return nil, refused(ReasonUndecodable)
		case m == 0x01:
			segs = append(segs, jpegSegment{m, pos, pos + 2})
			pos += 2
			continue
		}
		if pos+4 > len(data) {
			return nil, refused(ReasonUndecodable)
		}
		n := int(binary.BigEndian.Uint16(data[pos+2:]))
		end := pos + 2 + n
		if n < 2 || end > len(data) {
			return nil, refused(ReasonUndecodable)
		}
		if m == 0xDA { // the entropy-coded data runs to the next marker that is not stuffing or a restart
			i := end
			for {
				j := bytes.IndexByte(data[i:], 0xFF)
				if j < 0 || i+j+1 >= len(data) {
					return nil, refused(ReasonUndecodable)
				}
				i += j
				if b := data[i+1]; b == 0x00 || (b >= 0xD0 && b <= 0xD7) {
					i += 2
				} else if b == 0xFF {
					i++
				} else {
					break
				}
			}
			end = i
		}
		segs = append(segs, jpegSegment{m, pos, end})
		pos = end
	}
}

// keepJPEGSegment tells whether a segment is part of the picture or of its colours.
func keepJPEGSegment(data []byte, s jpegSegment) bool {
	payload := data[s.start+4 : s.end]
	switch {
	case s.marker == 0xE0:
		return bytes.HasPrefix(payload, []byte("JFIF\x00"))
	case s.marker == 0xE2:
		return bytes.HasPrefix(payload, []byte("ICC_PROFILE\x00"))
	case s.marker == 0xEE:
		return bytes.HasPrefix(payload, []byte("Adobe"))
	case s.marker >= 0xE1 && s.marker <= 0xEF, s.marker == 0xFE:
		return false
	}
	return true
}

func jpegOrientation(data []byte, segs []jpegSegment) int {
	for _, s := range segs {
		if s.marker == 0xE1 && bytes.HasPrefix(data[s.start+4:s.end], []byte("Exif\x00\x00")) {
			if o := exifOrientation(data[s.start+4 : s.end]); o != 1 {
				return o
			}
		}
	}
	return 1
}

func stripJPEG(data []byte) ([]byte, error) {
	segs, err := jpegSegments(data)
	if err != nil {
		return nil, err
	}
	o := jpegOrientation(data, segs)
	out := make([]byte, 0, len(data))
	out = append(out, 0xFF, 0xD8)
	placed := o == 1
	for _, s := range segs {
		if s.end-s.start > 2 && !keepJPEGSegment(data, s) { // a marker without a length is end of image or the like
			continue
		}
		if !placed && s.marker != 0xE0 { // the orientation block follows the JFIF segment, if there is one
			out = append(out, exifSegment(o)...)
			placed = true
		}
		out = append(out, data[s.start:s.end]...)
	}
	return out, nil
}

func exifSegment(o int) []byte {
	payload := append([]byte("Exif\x00\x00"), orientationBlock(o)...)
	b := []byte{0xFF, 0xE1}
	b = binary.BigEndian.AppendUint16(b, uint16(len(payload)+2))
	return append(b, payload...)
}

// ---- PNG

type pngChunk struct {
	typ        string
	start, end int // data[start:end] is length, type, data and CRC
}

var pngSignature = []byte("\x89PNG\r\n\x1a\n")

// pngChunks splits a PNG into chunks up to and including IEND, checking each CRC. Anything after
// IEND is not part of the picture.
func pngChunks(data []byte) ([]pngChunk, error) {
	if !bytes.HasPrefix(data, pngSignature) {
		return nil, refused(ReasonUndecodable)
	}
	var chunks []pngChunk
	pos := 8
	for pos+12 <= len(data) {
		n := uint64(binary.BigEndian.Uint32(data[pos:]))
		end := uint64(pos) + 12 + n
		if end > uint64(len(data)) {
			return nil, refused(ReasonUndecodable)
		}
		if crc32.ChecksumIEEE(data[pos+4:pos+8+int(n)]) != binary.BigEndian.Uint32(data[pos+8+int(n):]) {
			return nil, refused(ReasonUndecodable)
		}
		c := pngChunk{string(data[pos+4 : pos+8]), pos, int(end)}
		if len(chunks) == 0 && c.typ != "IHDR" {
			return nil, refused(ReasonUndecodable)
		}
		chunks = append(chunks, c)
		if c.typ == "IEND" {
			return chunks, nil
		}
		pos = int(end)
	}
	return nil, refused(ReasonUndecodable)
}

// pngKept are the chunks that are picture or colour; the rest (text, time, Exif, unknown) goes.
var pngKept = map[string]bool{
	"IHDR": true, "PLTE": true, "IDAT": true, "IEND": true, "tRNS": true, "gAMA": true, "cHRM": true,
	"sRGB": true, "iCCP": true, "sBIT": true, "bKGD": true, "hIST": true, "pHYs": true,
	"acTL": true, "fcTL": true, "fdAT": true, "cICP": true, "mDCV": true, "cLLI": true,
}

func pngOrientation(data []byte, chunks []pngChunk) int {
	for _, c := range chunks {
		if c.typ == "eXIf" {
			return exifOrientation(data[c.start+8 : c.end-4])
		}
	}
	return 1
}

func stripPNG(data []byte) ([]byte, error) {
	chunks, err := pngChunks(data)
	if err != nil {
		return nil, err
	}
	o := pngOrientation(data, chunks)
	out := append([]byte{}, pngSignature...)
	for _, c := range chunks {
		if !pngKept[c.typ] {
			continue
		}
		out = append(out, data[c.start:c.end]...)
		if c.typ == "IHDR" && o != 1 {
			out = append(out, pngChunkBytes("eXIf", orientationBlock(o))...)
		}
	}
	return out, nil
}

func pngChunkBytes(typ string, data []byte) []byte {
	b := binary.BigEndian.AppendUint32(nil, uint32(len(data)))
	b = append(b, typ...)
	b = append(b, data...)
	return binary.BigEndian.AppendUint32(b, crc32.ChecksumIEEE(append([]byte(typ), data...)))
}

// ---- WebP (and other RIFF)

type riffItem struct {
	id   string
	data []byte // without header and padding
}

// riffItems reads the chunks of a WebP file: RIFF, size, WEBP and chunks. The size must fit the file.
func riffItems(data []byte) ([]riffItem, error) {
	if len(data) < 12 || string(data[:4]) != "RIFF" || string(data[8:12]) != "WEBP" {
		return nil, refused(ReasonUndecodable)
	}
	size := uint64(binary.LittleEndian.Uint32(data[4:8]))
	if size < 4 || 8+size > uint64(len(data)) {
		return nil, refused(ReasonUndecodable)
	}
	return riffChunks(data[12 : 8+size])
}

// riffChunks reads a run of chunks.
func riffChunks(b []byte) ([]riffItem, error) {
	var items []riffItem
	for pos := 0; pos < len(b); {
		if pos+8 > len(b) {
			return nil, refused(ReasonUndecodable)
		}
		n := uint64(binary.LittleEndian.Uint32(b[pos+4:]))
		if uint64(pos)+8+n > uint64(len(b)) {
			return nil, refused(ReasonUndecodable)
		}
		items = append(items, riffItem{string(b[pos : pos+4]), b[pos+8 : pos+8+int(n)]})
		pos += 8 + int(n) + int(n&1)
	}
	return items, nil
}

func riffChunkBytes(id string, data []byte) []byte {
	b := append([]byte(id), binary.LittleEndian.AppendUint32(nil, uint32(len(data)))...)
	b = append(b, data...)
	if len(data)&1 == 1 {
		b = append(b, 0)
	}
	return b
}

func riffFile(chunks ...[]byte) []byte {
	body := []byte("WEBP")
	for _, c := range chunks {
		body = append(body, c...)
	}
	return append(append([]byte("RIFF"), binary.LittleEndian.AppendUint32(nil, uint32(len(body)))...), body...)
}

const (
	vp8xAnimation = 0x02
	vp8xXMP       = 0x04
	vp8xExif      = 0x08
)

var webpKept = map[string]bool{"VP8X": true, "ICCP": true, "ANIM": true, "ANMF": true, "ALPH": true, "VP8 ": true, "VP8L": true}

// webpCanvas is the size in the VP8X chunk and its flags.
func webpCanvas(x []byte) (w, h int, flags byte, ok bool) {
	if len(x) < 10 {
		return 0, 0, 0, false
	}
	le24 := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
	return le24(x[4:]) + 1, le24(x[7:]) + 1, x[0], true
}

func webpOrientation(items []riffItem) int {
	for _, it := range items {
		if it.id == "EXIF" {
			return exifOrientation(it.data)
		}
	}
	return 1
}

func stripWebP(data []byte) (out []byte, w, h int, err error) {
	items, err := riffItems(data)
	if err != nil {
		return nil, 0, 0, err
	}
	o := webpOrientation(items)
	hasX := false
	var kept [][]byte
	hasImage := false
	for _, it := range items {
		if !webpKept[it.id] {
			continue
		}
		switch it.id {
		case "VP8X":
			_, _, flags, ok := webpCanvas(it.data)
			if !ok {
				return nil, 0, 0, refused(ReasonUndecodable)
			}
			hasX = true
			flags &^= vp8xExif | vp8xXMP
			if o != 1 {
				flags |= vp8xExif
			}
			kept = append(kept, riffChunkBytes("VP8X", append([]byte{flags}, it.data[1:]...)))
			continue
		case "VP8 ", "VP8L", "ANMF":
			hasImage = true
		}
		kept = append(kept, riffChunkBytes(it.id, it.data))
	}
	if !hasImage {
		return nil, 0, 0, refused(ReasonUndecodable)
	}
	if hasX && o != 1 {
		kept = append(kept, riffChunkBytes("EXIF", orientationBlock(o)))
	}
	w, h, err = webpSize(items)
	if err != nil || w == 0 || h == 0 {
		return nil, 0, 0, refused(ReasonUndecodable)
	}
	return riffFile(kept...), w, h, nil
}

// webpSize is the size of the picture from the headers alone, with no decoder involved: the VP8X
// canvas when there is one, else the header of the lossless or lossy bitstream.
func webpSize(items []riffItem) (w, h int, err error) {
	for _, it := range items {
		switch it.id {
		case "VP8X":
			cw, ch, _, ok := webpCanvas(it.data)
			if ok {
				return cw, ch, nil
			}
		case "VP8L":
			if len(it.data) >= 5 && it.data[0] == 0x2f {
				d := it.data
				return 1 + (int(d[1]) | int(d[2]&0x3f)<<8), 1 + (int(d[2]>>6) | int(d[3])<<2 | int(d[4]&0x0f)<<10), nil
			}
		case "VP8 ":
			if d := it.data; len(d) >= 10 && d[3] == 0x9d && d[4] == 0x01 && d[5] == 0x2a {
				return int(binary.LittleEndian.Uint16(d[6:]) & 0x3fff), int(binary.LittleEndian.Uint16(d[8:]) & 0x3fff), nil
			}
		}
	}
	return 0, 0, refused(ReasonUndecodable)
}

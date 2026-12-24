package media

import (
	"bytes"
	"encoding/binary"
	"image"
	"image/draw"
	"image/gif"
	"image/jpeg"
	"image/png"
	"math"
	"strings"

	"github.com/gen2brain/heic"
	xdraw "golang.org/x/image/draw"
	"golang.org/x/image/webp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

// Limits are the size limits of the files that move through the connector.
type Limits struct {
	InboundMaxBytes       int64 // a file that people send, as downloaded
	InboundImageMaxEdge   int   // images are scaled down to this many pixels on the long side
	InboundImageMaxPixels int   // width times height, judged from the header before any decoding
	InboundAttachMaxBytes int64 // what an agent receives, after conversion
	ImageMaxBytes         int64 // an image that an agent sends
	FileMaxBytes          int64 // any other file that an agent sends
}

// LimitsFrom takes the limits from the settings.
func LimitsFrom(l settings.Limits) Limits {
	return Limits{
		InboundMaxBytes:       l.InboundMedia.MaxBytes,
		InboundImageMaxEdge:   l.InboundMedia.ImageMaxEdge,
		InboundImageMaxPixels: l.InboundMedia.ImageMaxPixels,
		InboundAttachMaxBytes: l.InboundMedia.AttachMaxBytes,
		ImageMaxBytes:         l.Agent.ImageMaxBytes,
		FileMaxBytes:          l.Agent.FileMaxBytes,
	}
}

// Prepared is a file ready to hand over. W and H are set for images. MsgType and Name are set by
// PrepareOutbound only.
type Prepared struct {
	Data      []byte
	Mime, Ext string
	MsgType   string
	Name      string
	W, H      int
}

// InboundReason says from the event alone (declared mime type and size) whether an attachment
// is refused before it is downloaded: too_large, unsupported_type (video and audio), or empty
// when an agent can fetch it.
func InboundReason(mime string, size int64, l Limits) string {
	if size > l.InboundMaxBytes {
		return ReasonTooLarge
	}
	if strings.HasPrefix(mime, "video/") || strings.HasPrefix(mime, "audio/") {
		return ReasonUnsupportedType
	}
	return ""
}

// PrepareInbound converts a file that a person sent into what an agent receives. The type comes
// from the bytes. PDF, text and JSON pass as they are, capped at InboundAttachMaxBytes. A picture
// (JPEG, PNG, GIF, WebP, HEIC) has its size judged from the header against InboundImageMaxPixels
// before it is decoded, is turned upright by its Exif orientation, scaled to InboundImageMaxEdge
// and written again without metadata: a GIF as its first frame, a WebP as it is without metadata
// when nothing has to change, else as JPEG, or PNG when it has transparency. Quality and size go
// down until it fits InboundAttachMaxBytes. Anything else is unsupported. A refusal is a *Refused,
// also for a broken file or a decoder that panics.
func PrepareInbound(data []byte, l Limits) (p Prepared, err error) {
	defer func() {
		if recover() != nil {
			p, err = Prepared{}, refused(ReasonUndecodable)
		}
	}()
	if int64(len(data)) > l.InboundMaxBytes {
		return Prepared{}, refused(ReasonTooLarge)
	}
	mime := Sniff(data)
	switch mime {
	case "application/pdf", "text/plain", "application/json":
		if int64(len(data)) > l.InboundAttachMaxBytes {
			return Prepared{}, refused(ReasonTooLarge)
		}
		return Prepared{Data: data, Mime: mime, Ext: extOf(mime)}, nil
	case "image/jpeg", "image/png", "image/gif", "image/webp", "image/heic":
		return prepareImage(data, mime, l)
	}
	return Prepared{}, refused(ReasonUnsupportedType)
}

func prepareImage(data []byte, mime string, l Limits) (Prepared, error) {
	src, still, err := decodable(data, mime, l)
	if err != nil {
		return Prepared{}, err
	}
	img, err := decode(src, mime)
	if err != nil {
		return Prepared{}, refused(ReasonUndecodable)
	}
	orientation := orientationOf(data, mime)
	rgba := toRGBA(img)
	if orientation != 1 {
		rgba = orient(rgba, orientation)
	}
	w, h := rgba.Bounds().Dx(), rgba.Bounds().Dy()
	if w < 1 || h < 1 {
		return Prepared{}, refused(ReasonUndecodable)
	}
	fits := max(w, h) <= l.InboundImageMaxEdge
	if fits {
		if p, ok := keepFormat(data, img, mime, still && orientation == 1, l); ok {
			return p, nil
		}
	} else {
		rgba = scaled(rgba, float64(l.InboundImageMaxEdge)/float64(max(w, h)))
	}
	return encodeJPEGOrPNG(rgba, !opaque(rgba), l.InboundAttachMaxBytes)
}

// decodable checks the size of an image from its header and returns the bytes to decode: the file,
// or for an animated WebP its first frame as a file of its own. still is false for the latter.
func decodable(data []byte, mime string, l Limits) (src []byte, still bool, err error) {
	src, still = data, true
	var w, h int
	switch mime {
	case "image/webp":
		items, ierr := riffItems(data)
		if ierr != nil {
			return nil, false, ierr
		}
		frame, animated, serr := webpStill(items)
		if serr != nil {
			return nil, false, serr
		}
		if animated {
			src, still = frame, false
		}
		if w, h, err = webpSize(items); err != nil {
			return nil, false, err
		}
		if !still { // the size of the frame is judged as well
			frameItems, ferr := riffItems(src)
			if ferr != nil {
				return nil, false, ferr
			}
			fw, fh, serr := webpSize(frameItems)
			if serr != nil {
				return nil, false, serr
			}
			if int64(fw)*int64(fh) > int64(l.InboundImageMaxPixels) {
				return nil, false, refused(ReasonTooLarge)
			}
		}
	case "image/heic":
		cfg, cerr := heic.DecodeConfig(bytes.NewReader(data))
		if cerr != nil {
			return nil, false, refused(ReasonUndecodable)
		}
		w, h = cfg.Width, cfg.Height
		// The size above is what the file declares; the largest size it codes is judged as well.
		pixels, perr := heicPixels(data)
		if perr != nil {
			return nil, false, refused(ReasonUndecodable)
		}
		if pixels > int64(l.InboundImageMaxPixels) {
			return nil, false, refused(ReasonTooLarge)
		}
	case "image/gif":
		w, h, err = gifFirstFrameSize(data)
		if err != nil {
			return nil, false, err
		}
	default:
		cfg, _, cerr := image.DecodeConfig(bytes.NewReader(data))
		if cerr != nil {
			return nil, false, refused(ReasonUndecodable)
		}
		w, h = cfg.Width, cfg.Height
	}
	if w < 1 || h < 1 {
		return nil, false, refused(ReasonUndecodable)
	}
	if int64(w)*int64(h) > int64(l.InboundImageMaxPixels) {
		return nil, false, refused(ReasonTooLarge)
	}
	return src, still, nil
}

func decode(src []byte, mime string) (image.Image, error) {
	r := bytes.NewReader(src)
	switch mime {
	case "image/jpeg":
		return jpeg.Decode(r)
	case "image/png":
		return png.Decode(r)
	case "image/gif":
		return gif.Decode(r)
	case "image/webp":
		return webp.Decode(r)
	default:
		heicSlots <- struct{}{}
		defer func() { <-heicSlots }()
		return heic.Decode(r)
	}
}

// gifFirstFrameSize is the size of the logical screen and of the first frame; the larger area
// counts, since the decoder allocates the frame by its own header.
func gifFirstFrameSize(data []byte) (w, h int, err error) {
	if len(data) < 13 {
		return 0, 0, refused(ReasonUndecodable)
	}
	w, h = int(binary.LittleEndian.Uint16(data[6:])), int(binary.LittleEndian.Uint16(data[8:]))
	pos := 13
	if data[10]&0x80 != 0 {
		pos += 3 << (data[10]&7 + 1)
	}
	for pos < len(data) {
		switch data[pos] {
		case 0x21: // extension: label, then blocks of a length byte and that many bytes
			pos += 2
			for pos < len(data) && data[pos] != 0 {
				pos += int(data[pos]) + 1
			}
			pos++
		case 0x2C:
			if pos+9 > len(data) {
				return 0, 0, refused(ReasonUndecodable)
			}
			fw, fh := int(binary.LittleEndian.Uint16(data[pos+5:])), int(binary.LittleEndian.Uint16(data[pos+7:]))
			if int64(fw)*int64(fh) > int64(w)*int64(h) {
				return fw, fh, nil
			}
			return w, h, nil
		default:
			return 0, 0, refused(ReasonUndecodable)
		}
	}
	return 0, 0, refused(ReasonUndecodable)
}

// webpStill returns the first frame of an animated WebP as a file of its own; animated is false
// for a still picture.
func webpStill(items []riffItem) (frame []byte, animated bool, err error) {
	var x []byte
	for _, it := range items {
		if it.id == "VP8X" {
			x = it.data
		}
	}
	_, _, flags, ok := webpCanvas(x)
	if !ok || flags&vp8xAnimation == 0 {
		return nil, false, nil
	}
	for _, it := range items {
		if it.id != "ANMF" {
			continue
		}
		if len(it.data) < 16 {
			return nil, false, refused(ReasonUndecodable)
		}
		le24 := func(b []byte) int { return int(b[0]) | int(b[1])<<8 | int(b[2])<<16 }
		fw, fh := le24(it.data[6:])+1, le24(it.data[9:])+1
		sub, serr := riffChunks(it.data[16:])
		if serr != nil {
			return nil, false, serr
		}
		var chunks [][]byte
		alpha := false
		for _, c := range sub {
			if c.id == "ALPH" {
				alpha = true
			}
			if c.id == "ALPH" || c.id == "VP8 " || c.id == "VP8L" {
				chunks = append(chunks, riffChunkBytes(c.id, c.data))
			}
		}
		if alpha {
			head := []byte{0x10, 0, 0, 0, byte(fw - 1), byte((fw - 1) >> 8), byte((fw - 1) >> 16), byte(fh - 1), byte((fh - 1) >> 8), byte((fh - 1) >> 16)}
			chunks = append([][]byte{riffChunkBytes("VP8X", head)}, chunks...)
		}
		return riffFile(chunks...), true, nil
	}
	return nil, false, refused(ReasonUndecodable)
}

// keepFormat returns the picture in its own format when that needs no change of pixels: a GIF as
// its first frame, a WebP without its metadata. ok is false when the format cannot be kept or the
// result does not fit.
func keepFormat(data []byte, img image.Image, mime string, unchanged bool, l Limits) (Prepared, bool) {
	switch mime {
	case "image/gif":
		first, ok := img.(*image.Paletted)
		if !ok {
			return Prepared{}, false
		}
		b := first.Bounds()
		frame := image.NewPaletted(image.Rect(0, 0, b.Dx(), b.Dy()), first.Palette)
		draw.Draw(frame, frame.Bounds(), first, b.Min, draw.Src)
		var out bytes.Buffer
		if gif.Encode(&out, frame, nil) != nil || int64(out.Len()) > l.InboundAttachMaxBytes {
			return Prepared{}, false
		}
		return Prepared{Data: out.Bytes(), Mime: mime, Ext: extOf(mime), W: b.Dx(), H: b.Dy()}, true
	case "image/webp":
		if !unchanged {
			return Prepared{}, false
		}
		out, w, h, err := stripWebP(data)
		if err != nil || int64(len(out)) > l.InboundAttachMaxBytes {
			return Prepared{}, false
		}
		return Prepared{Data: out, Mime: mime, Ext: extOf(mime), W: w, H: h}, true
	}
	return Prepared{}, false
}

const (
	minEdge   = 256
	stepScale = 0.75
)

// encodeJPEGOrPNG writes the picture as PNG when it has transparency, else as JPEG at quality 85,
// 75, 65, and scales it down by a quarter and tries again (quality 65 only) until it fits limit or
// is smaller than 256 pixels on the long side.
func encodeJPEGOrPNG(img *image.RGBA, alpha bool, limit int64) (Prepared, error) {
	mime := "image/jpeg"
	qualities := []int{85, 75, 65}
	if alpha {
		mime, qualities = "image/png", []int{0}
	}
	for {
		for _, q := range qualities {
			out, err := encodeOne(img, alpha, q)
			if err != nil {
				return Prepared{}, refused(ReasonUndecodable)
			}
			if int64(len(out)) <= limit {
				return Prepared{Data: out, Mime: mime, Ext: extOf(mime), W: img.Bounds().Dx(), H: img.Bounds().Dy()}, nil
			}
		}
		if edge := max(img.Bounds().Dx(), img.Bounds().Dy()); edge < minEdge {
			return Prepared{}, refused(ReasonTooLarge)
		}
		img = scaled(img, stepScale)
		if !alpha {
			qualities = []int{65}
		}
	}
}

func encodeOne(img *image.RGBA, alpha bool, quality int) ([]byte, error) {
	var b bytes.Buffer
	if alpha {
		enc := png.Encoder{CompressionLevel: png.BestCompression}
		if err := enc.Encode(&b, img); err != nil {
			return nil, err
		}
	} else if err := jpeg.Encode(&b, img, &jpeg.Options{Quality: quality}); err != nil {
		return nil, err
	}
	return b.Bytes(), nil
}

// toRGBA copies any image into an RGBA image whose origin is 0,0.
func toRGBA(img image.Image) *image.RGBA {
	b := img.Bounds()
	out := image.NewRGBA(image.Rect(0, 0, b.Dx(), b.Dy()))
	draw.Draw(out, out.Bounds(), img, b.Min, draw.Src)
	return out
}

// opaque tells that no pixel has any transparency.
func opaque(img *image.RGBA) bool {
	for i := 3; i < len(img.Pix); i += 4 {
		if img.Pix[i] != 255 {
			return false
		}
	}
	return true
}

// scaled is img with its sides multiplied by factor, at least one pixel each.
func scaled(img *image.RGBA, factor float64) *image.RGBA {
	b := img.Bounds()
	w := max(1, int(math.Round(float64(b.Dx())*factor)))
	h := max(1, int(math.Round(float64(b.Dy())*factor)))
	out := image.NewRGBA(image.Rect(0, 0, w, h))
	xdraw.CatmullRom.Scale(out, out.Bounds(), img, b, xdraw.Src, nil)
	return out
}

// orient turns an image the way its Exif orientation (2 to 8) says, so that it is shown upright.
func orient(src *image.RGBA, o int) *image.RGBA {
	w, h := src.Bounds().Dx(), src.Bounds().Dy()
	dw, dh := w, h
	if o >= 5 {
		dw, dh = h, w
	}
	dst := image.NewRGBA(image.Rect(0, 0, dw, dh))
	for y := 0; y < h; y++ {
		for x := 0; x < w; x++ {
			var nx, ny int
			switch o {
			case 2:
				nx, ny = w-1-x, y
			case 3:
				nx, ny = w-1-x, h-1-y
			case 4:
				nx, ny = x, h-1-y
			case 5:
				nx, ny = y, x
			case 6:
				nx, ny = h-1-y, x
			case 7:
				nx, ny = h-1-y, w-1-x
			default: // 8
				nx, ny = y, w-1-x
			}
			copy(dst.Pix[ny*dst.Stride+nx*4:ny*dst.Stride+nx*4+4], src.Pix[y*src.Stride+x*4:y*src.Stride+x*4+4])
		}
	}
	return dst
}

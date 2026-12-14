// Package media looks at, converts and names the files that move between chat rooms and agents.
// It is pure: no network, no database, no files. The type of a file never comes from a sender's
// mime type, file name or extension: Sniff reads the bytes, and everything PrepareInbound returns
// is derived from the bytes it produced. Re-encoding never copies Exif, XMP, ICC or text chunks.
package media

import (
	"bytes"
	"encoding/json"
	"unicode/utf8"
)

// Reasons of a *Refused.
const (
	ReasonTooLarge        = "too_large"
	ReasonUnsupportedType = "unsupported_type"
	ReasonUndecodable     = "undecodable"
)

// Refused says that a file is not delivered. Reason is one of the Reason constants.
type Refused struct{ Reason string }

func (r *Refused) Error() string { return "media refused: " + r.Reason }

func refused(reason string) error { return &Refused{Reason: reason} }

var heicBrands = [][]byte{[]byte("heic"), []byte("heix"), []byte("mif1"), []byte("msf1")}

// Sniff is the mime type of data from its first bytes and, for text, from its content.
func Sniff(data []byte) string {
	head := data[:min(12, len(data))]
	switch {
	case bytes.HasPrefix(head, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case bytes.HasPrefix(head, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(head, []byte("GIF87a")), bytes.HasPrefix(head, []byte("GIF89a")):
		return "image/gif"
	case len(head) == 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WEBP":
		return "image/webp"
	case len(head) == 12 && string(head[:4]) == "RIFF" && string(head[8:12]) == "WAVE":
		return "audio/wav"
	case len(head) >= 8 && string(head[4:8]) == "ftyp":
		brand := head[8:]
		for _, b := range heicBrands {
			if bytes.Equal(brand, b) {
				return "image/heic"
			}
		}
		switch string(brand) {
		case "M4A ":
			return "audio/mp4"
		case "qt  ":
			return "video/quicktime"
		}
		return "video/mp4"
	case bytes.HasPrefix(head, []byte("%PDF-")):
		return "application/pdf"
	case bytes.HasPrefix(head, []byte{0x1a, 0x45, 0xdf, 0xa3}):
		return "video/webm"
	case bytes.HasPrefix(head, []byte("OggS")):
		return "audio/ogg"
	case bytes.HasPrefix(head, []byte("ID3")), len(head) > 1 && head[0] == 0xff && head[1]&0xf0 == 0xf0:
		return "audio/mpeg"
	}
	if bytes.IndexByte(data, 0) >= 0 || !utf8.Valid(data) {
		return "application/octet-stream"
	}
	var v any
	if json.Unmarshal(data, &v) == nil {
		switch v.(type) {
		case map[string]any, []any:
			return "application/json"
		}
	}
	return "text/plain"
}

var extensions = map[string]string{
	"image/jpeg":               "jpg",
	"image/png":                "png",
	"image/gif":                "gif",
	"image/webp":               "webp",
	"application/pdf":          "pdf",
	"text/plain":               "txt",
	"application/json":         "json",
	"video/mp4":                "mp4",
	"audio/mp4":                "m4a",
	"video/quicktime":          "mov",
	"video/webm":               "webm",
	"audio/ogg":                "ogg",
	"audio/wav":                "wav",
	"audio/mpeg":               "mp3",
	"application/octet-stream": "bin",
}

// extOf is the file extension for a mime type; bin for one that is not known.
func extOf(mime string) string {
	if e, ok := extensions[mime]; ok {
		return e
	}
	return "bin"
}

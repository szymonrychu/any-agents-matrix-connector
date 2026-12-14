package media

import (
	"strings"
	"testing"
)

func TestSniff(t *testing.T) {
	tests := []struct {
		name string
		data []byte
		mime string
	}{
		{"jpeg", []byte("\xff\xd8\xff\xe0abc"), "image/jpeg"},
		{"png", []byte("\x89PNG\r\n\x1a\nxxxx"), "image/png"},
		{"gif87", []byte("GIF87a...."), "image/gif"},
		{"gif89", []byte("GIF89a...."), "image/gif"},
		{"webp", []byte("RIFF\x00\x00\x00\x00WEBPVP8 "), "image/webp"},
		{"heic", ftyp("heic"), "image/heic"},
		{"heix", ftyp("heix"), "image/heic"},
		{"mif1", ftyp("mif1"), "image/heic"},
		{"msf1", ftyp("msf1"), "image/heic"},
		{"pdf", []byte("%PDF-1.7\n"), "application/pdf"},
		{"mp4", ftyp("isom"), "video/mp4"},
		{"m4a", ftyp("M4A "), "audio/mp4"},
		{"mov", ftyp("qt  "), "video/quicktime"},
		{"webm", []byte("\x1a\x45\xdf\xa3rest"), "video/webm"},
		{"ogg", []byte("OggSrest"), "audio/ogg"},
		{"wav", []byte("RIFF\x00\x00\x00\x00WAVEfmt "), "audio/wav"},
		{"mp3 id3", []byte("ID3\x04rest"), "audio/mpeg"},
		{"mp3 frame", []byte("\xff\xfbrest"), "audio/mpeg"},
		{"json object", []byte("{}"), "application/json"},
		{"json array", []byte(`[1, "a"]`), "application/json"},
		{"text", []byte("hello world"), "text/plain"},
		{"a bare number is text", []byte("3"), "text/plain"},
		{"nul byte", []byte("a\x00b"), "application/octet-stream"},
		{"not utf-8", []byte("\xfe\xfd\xfc\x00"), "application/octet-stream"},
		{"not utf-8 without nul", []byte("\xfe\xfd\xfc"), "application/octet-stream"},
		{"empty", nil, "text/plain"},
		{"one byte of a jpeg", []byte("\xff"), "application/octet-stream"},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			if got := Sniff(tt.data); got != tt.mime {
				t.Fatalf("Sniff = %q, want %q", got, tt.mime)
			}
		})
	}
}

func TestSniff_IgnoresLabels(t *testing.T) {
	// The type comes from the bytes, whatever the sender called the file.
	if got := Sniff(toPNG(t, gradient(8, 8))); got != "image/png" {
		t.Fatalf("got %q", got)
	}
}

func TestSafeName(t *testing.T) {
	long := SafeName(strings.Repeat("a", 300) + ".png")
	if len(long) != 128 || !strings.HasSuffix(long, ".png") {
		t.Errorf("long name: %d %q", len(long), long)
	}
	for in, want := range map[string]string{
		"out/My Chart (1).png": "My_Chart__1_.png",
		"...hidden":            "hidden",
		"":                     "file",
		"a/b/":                 "file",
		"..":                   "file",
		`C:\dir\x.txt`:         "x.txt",
		"na\u00efve.txt":       "na_ve.txt",
		"a\x00b":               "a_b",
	} {
		if got := SafeName(in); got != want {
			t.Errorf("SafeName(%q) = %q, want %q", in, got, want)
		}
	}
}

func TestParseMXC(t *testing.T) {
	const server = "example.com"
	if s, id, ok := ParseMXC("mxc://example.com/abc_DEF-1", server); !ok || s != server || id != "abc_DEF-1" {
		t.Errorf("valid url: %q %q %v", s, id, ok)
	}
	for _, bad := range []string{
		"mxc://other.org/abc", "mxc://example.com/../x", "mxc://example.com/a/b", "mxc://example.com/",
		"mxc://example.comx/abc", "https://example.com/abc", "mxc://example.com/abc\n", "", "mxc://example.com",
	} {
		if _, _, ok := ParseMXC(bad, server); ok {
			t.Errorf("%q was accepted", bad)
		}
	}
}

func TestInboundReason(t *testing.T) {
	l := testLimits()
	tests := []struct {
		mime string
		size int64
		want string
	}{
		{"image/jpeg", 1000, ""},
		{"application/pdf", l.InboundMaxBytes, ""},
		{"image/jpeg", l.InboundMaxBytes + 1, "too_large"},
		{"video/mp4", 1000, "unsupported_type"},
		{"audio/ogg", 1000, "unsupported_type"},
		{"video/mp4", l.InboundMaxBytes + 1, "too_large"},
		{"", 0, ""},
		{"", -1, ""},
		{"application/octet-stream", 5, ""},
	}
	for _, tt := range tests {
		if got := InboundReason(tt.mime, tt.size, l); got != tt.want {
			t.Errorf("InboundReason(%q, %d) = %q, want %q", tt.mime, tt.size, got, tt.want)
		}
	}
}

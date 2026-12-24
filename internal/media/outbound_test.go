package media

import (
	"strings"
	"testing"
)

func TestOutboundMime(t *testing.T) {
	for _, tt := range []struct {
		prefix        []byte
		name          string
		mime, msgType string
	}{
		{toPNG(t, gradient(8, 8)), "x.txt", "image/png", "m.image"},
		{[]byte("a,b\n"), "t.csv", "text/csv", "m.file"},
		{[]byte("%PDF-1.7"), "d", "application/pdf", "m.file"},
		{[]byte(strings.Repeat("a", 511) + "\xc5"), "notes.md", "text/markdown", "m.file"}, // cut inside a rune
		{[]byte("\x00\x01"), "x.png", "application/octet-stream", "m.file"},
	} {
		got := OutboundMime(tt.prefix, tt.name)
		if got != tt.mime || MsgType(got) != tt.msgType {
			t.Errorf("%s: got %s %s, want %s %s", tt.name, got, MsgType(got), tt.mime, tt.msgType)
		}
	}
}

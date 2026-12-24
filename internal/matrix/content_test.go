package matrix

import (
	"encoding/json"
	"strings"
	"testing"
)

func TestContents(t *testing.T) {
	for _, c := range []struct {
		label string
		got   json.RawMessage
		want  string
	}{
		{"text", TextContent("hi", ""), `{"body":"hi","msgtype":"m.text"}`},
		{"reply", TextContent("hi", "$a"), `{"body":"hi","m.relates_to":{"m.in_reply_to":{"event_id":"$a"}},"msgtype":"m.text"}`},
		{"reaction", ReactionContent("$a", "\U0001F44D"), `{"m.relates_to":{"event_id":"$a","key":"` + "\U0001F44D" + `","rel_type":"m.annotation"}}`},
		{"file", FileContent("mxc://example.org/a", "a.png", "image/png", "", 3), `{"body":"a.png","filename":"a.png","info":{"mimetype":"image/png","size":3},"msgtype":"m.image","url":"mxc://example.org/a"}`},
		{"file reply", FileContent("mxc://example.org/a", "a.pdf", "application/pdf", "$a", 3), `{"body":"a.pdf","filename":"a.pdf","info":{"mimetype":"application/pdf","size":3},"m.relates_to":{"m.in_reply_to":{"event_id":"$a"}},"msgtype":"m.file","url":"mxc://example.org/a"}`},
	} {
		if string(c.got) != c.want {
			t.Errorf("%s:\n got %s\nwant %s", c.label, c.got, c.want)
		}
	}
}

func TestTxnID(t *testing.T) {
	if TxnID("a", "bc") == TxnID("ab", "c") {
		t.Error("part boundaries are not in the id")
	}
	if a := TxnID("a", "bc"); a != TxnID("a", "bc") || !strings.HasPrefix(a, "amc-") || len(a) != 68 {
		t.Errorf("id = %q", a)
	}
}

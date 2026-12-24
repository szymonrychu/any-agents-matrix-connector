package tools

import (
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
)

type sentIDs struct {
	EventIDs []string `json:"eventIds"`
}

func TestSendInParts(t *testing.T) {
	w := newWorld(t)
	question := w.hs.Post(roomA, alice, text("tell me"))
	long := strings.Repeat("a", 4000) + strings.Repeat("b", 4000) + strings.Repeat("c", 1000)
	var out sentIDs
	ok(t, w.as("a"), "matrix_send", map[string]any{"text": long, "replyTo": question}, &out)

	sent := w.hs.Sent(roomA)
	if len(sent) != 3 {
		t.Fatalf("%d events", len(sent))
	}
	var ids []string
	var bodies strings.Builder
	for i, e := range sent {
		ids = append(ids, e.EventID)
		bodies.WriteString(e.Content["body"].(string))
		relates, _ := e.Content["m.relates_to"].(map[string]any)
		if i == 0 {
			reply, _ := relates["m.in_reply_to"].(map[string]any)
			if reply["event_id"] != question {
				t.Fatalf("first part: %v", relates)
			}
		} else if relates != nil {
			t.Fatalf("part %d: %v", i+1, relates)
		}
	}
	if bodies.String() != long || !slices.Equal(ids, out.EventIDs) {
		t.Fatalf("ids %v, answer %v", ids, out.EventIDs)
	}
}

func TestSendTwicePostsOnce(t *testing.T) {
	w := newWorld(t)
	a := w.as("a")
	var first, again sentIDs
	ok(t, a, "matrix_send", map[string]any{"text": "once"}, &first)
	w.clock.add(30 * time.Second) // into the next minute
	ok(t, a, "matrix_send", map[string]any{"text": "once"}, &again)
	if len(w.hs.Sent(roomA)) != 1 || !slices.Equal(first.EventIDs, again.EventIDs) {
		t.Fatalf("%d events, %v and %v", len(w.hs.Sent(roomA)), first, again)
	}

	long := strings.Repeat("a", 4000) + "b"
	window := strconv.FormatInt(w.clock.now().Unix()/60, 10)
	w.hs.FailNext(matrix.TxnID("uid-a", "send", long, "", "2", window), 500, 0)
	out := refused(t, a, "matrix_send", map[string]any{"text": long}, "partly_sent")
	if out["sent"] != 1.0 || out["parts"] != 2.0 {
		t.Fatalf("%v", out)
	}
	w.clock.add(50 * time.Second)
	ok(t, a, "matrix_send", map[string]any{"text": long}, &again)
	sent := w.hs.Sent(roomA)
	if len(sent) != 3 || !slices.Equal(again.EventIDs, []string{sent[1].EventID, sent[2].EventID}) || sent[2].Content["body"] != "b" {
		t.Fatalf("%d events, answer %v", len(sent), again)
	}
}

func TestReact(t *testing.T) {
	w := newWorld(t)
	target := w.hs.Post(roomA, alice, text("nice"))
	var out struct {
		EventID string `json:"eventId"`
	}
	ok(t, w.as("a"), "matrix_react", map[string]any{"eventId": target, "key": "👍"}, &out)
	sent := w.hs.Sent(roomA)
	if len(sent) != 1 || sent[0].EventID != out.EventID || sent[0].EventType != "m.reaction" {
		t.Fatalf("%v", sent)
	}
	relates := sent[0].Content["m.relates_to"].(map[string]any)
	if relates["rel_type"] != "m.annotation" || relates["event_id"] != target || relates["key"] != "👍" {
		t.Fatalf("%v", relates)
	}
}

func TestSendThatMatrixRefuses(t *testing.T) {
	w := newWorld(t)
	w.hs.FailNext("/send/", 403, 0)
	out := refused(t, w.as("a"), "matrix_send", map[string]any{"text": "x"}, "partly_sent")
	if msg, _ := out["message"].(string); strings.Contains(msg, "call again") {
		t.Errorf("message = %q", msg)
	}
}

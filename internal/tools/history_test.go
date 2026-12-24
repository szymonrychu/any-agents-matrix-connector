package tools

import (
	"slices"
	"testing"
)

func TestHistoryPages(t *testing.T) {
	w := newWorld(t)
	room, _ := w.dir.Room(ns, "a")
	room.AllowedSenders = []string{alice}
	w.dir.Put(room)
	ids := []string{
		w.hs.Post(roomA, alice, text("one")),
		w.hs.Post(roomA, mallory, map[string]any{"msgtype": "m.file", "body": "two", "url": "mxc://example.com/two"}),
		w.hs.Post(roomA, bot, text("three")),
		w.hs.Post(roomA, alice, text("four")),
		w.hs.Post(roomA, alice, text("five")),
	}
	a := w.as("a")
	var all []historyMessage
	before := ""
	w.hs.EmptyPageNext()
	for i, want := range [][]string{ids[3:], ids[1:3], ids[:1]} {
		args := map[string]any{"limit": 2}
		if before != "" {
			args["before"] = before
		}
		var page historyOut
		ok(t, a, "matrix_history", args, &page)
		var got []string
		for _, m := range page.Messages {
			got = append(got, m.EventID)
		}
		if !slices.Equal(got, want) {
			t.Fatalf("page %d: %v, want %v", i+1, got, want)
		}
		if wantBefore := map[bool]string{true: want[0]}[i < 2]; page.Before != wantBefore || page.Note == "" {
			t.Fatalf("page %d: before %q note %q", i+1, page.Before, page.Note)
		}
		before = page.Before
		all = append(page.Messages, all...)
	}
	withheld := all[1]
	if !withheld.Withheld || withheld.Sender != mallory || withheld.Text != "" || withheld.Name != "" || withheld.Attachment != nil || withheld.Own {
		t.Fatalf("%+v", withheld)
	}
	if own := all[2]; !own.Own || own.Withheld || own.Text != "three" {
		t.Fatalf("%+v", own)
	}
	if first := all[0]; first.Own || first.Text != "one" || first.Name != "Alice Example" || first.At.IsZero() {
		t.Fatalf("%+v", first)
	}
}

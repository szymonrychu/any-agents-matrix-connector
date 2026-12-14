package store_test

import (
	"crypto/sha256"
	"encoding/hex"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

const sfRoom = "!a:example.com"

func sha(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func putSend(t *testing.T, db store.DB, roomID, status string, files ...[]byte) int64 {
	t.Helper()
	id := scalar[int64](t, db, "INSERT INTO sends (session_id, kind, room_id, status) VALUES ($1, 'message', $2, $3) RETURNING id", uuid.New(), roomID, status)
	var rows []store.SendFile
	w, h := 4, 3
	for n, d := range files {
		rows = append(rows, store.SendFile{SendID: id, Position: n, UploadID: uuid.New(), Name: "f.png", Mime: "image/png", Msgtype: "m.image",
			Size: int64(len(d)), SHA256: sha(d), W: &w, H: &h, Data: d})
	}
	if err := store.InsertSendFiles(t.Context(), db, rows); err != nil {
		t.Fatal(err)
	}
	return id
}

func TestSendFiles_InsertGetListAndURI(t *testing.T) {
	db := storetest.New(t)
	id := putSend(t, db, sfRoom, "queued", []byte("one"), []byte("two"))
	f, err := store.SendFileAt(t.Context(), db, id, 1)
	if err != nil || f == nil {
		t.Fatalf("SendFileAt: %v %v", f, err)
	}
	if string(f.Data) != "two" || f.Size != 3 || f.SHA256 != sha([]byte("two")) || f.Msgtype != "m.image" || *f.W != 4 || *f.H != 3 || f.ContentURI != nil {
		t.Errorf("file = %+v", f)
	}
	if f, _ := store.SendFileAt(t.Context(), db, id, 2); f != nil {
		t.Errorf("position 2 = %+v, want none", f)
	}
	if err := store.SetSendFileURI(t.Context(), db, id, 1, "mxc://example.com/up1"); err != nil {
		t.Fatal(err)
	}
	list, err := store.SendFilesOf(t.Context(), db, id)
	if err != nil || len(list) != 2 || list[0].ContentURI != nil || *list[1].ContentURI != "mxc://example.com/up1" || list[0].Data != nil {
		t.Errorf("list = %+v %v", list, err)
	}
	if list, _ := store.SendFilesOf(t.Context(), db, id+100); len(list) != 0 {
		t.Errorf("list of another send = %+v", list)
	}
}

func TestSendFiles_Deliveries(t *testing.T) {
	db := storetest.New(t)
	id := putSend(t, db, sfRoom, "queued", []byte("a"), []byte("b"))
	exec(t, db, "INSERT INTO outbound (room_id, send_id, kind, body, file_position, txn_id, status) VALUES ($1, $2, 'agent', 'f.png', 1, 'kmc-s1-1', 'sent')", sfRoom, id)
	got, err := store.SendFileDeliveries(t.Context(), db, id)
	if err != nil || len(got) != 1 || got[1] != "sent" {
		t.Errorf("deliveries = %v %v", got, err)
	}
}

func TestSendFiles_RoomBytesSince(t *testing.T) {
	db := storetest.New(t)
	since := time.Now().Add(-time.Hour)
	if n, _ := store.RoomFileBytesSince(t.Context(), db, sfRoom, since); n != 0 {
		t.Fatalf("empty room = %d", n)
	}
	putSend(t, db, sfRoom, "queued", make([]byte, 10), make([]byte, 5))
	putSend(t, db, sfRoom, "sent", make([]byte, 7))
	putSend(t, db, sfRoom, "failed", make([]byte, 3))
	putSend(t, db, sfRoom, "refused", make([]byte, 100))
	putSend(t, db, "!other:example.com", "queued", make([]byte, 50))
	old := putSend(t, db, sfRoom, "queued", make([]byte, 1000))
	exec(t, db, "UPDATE sends SET created_at = now() - interval '61 minutes' WHERE id = $1", old)
	if n, err := store.RoomFileBytesSince(t.Context(), db, sfRoom, since); err != nil || n != 25 {
		t.Errorf("room bytes = %d %v, want 25", n, err)
	}
}

func TestSendFiles_ClearSettled(t *testing.T) {
	db := storetest.New(t)
	byStatus := map[string]int64{}
	for _, s := range []string{"queued", "sending", "sent", "failed", "refused"} {
		byStatus[s] = putSend(t, db, sfRoom, s, []byte("a"), []byte("b"))
	}
	if n, err := store.ClearSettledSendFiles(t.Context(), db); err != nil || n != 6 {
		t.Fatalf("cleared %d %v, want 6", n, err)
	}
	for s, id := range byStatus {
		f, _ := store.SendFileAt(t.Context(), db, id, 0)
		settled := s == "sent" || s == "failed" || s == "refused"
		if (f.Data == nil) != settled {
			t.Errorf("%s: data cleared = %v, want %v", s, f.Data == nil, settled)
		}
	}
	if n, _ := store.ClearSettledSendFiles(t.Context(), db); n != 0 {
		t.Errorf("second clear = %d", n)
	}
}

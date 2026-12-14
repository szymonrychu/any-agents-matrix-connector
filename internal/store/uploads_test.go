package store_test

import (
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

func TestUpload_StoredOnceAndExpiredAreDeleted(t *testing.T) {
	db := storetest.New(t)
	ctx, now, session := t.Context(), time.Now(), uuid.New()
	hash := []byte("hash-1")
	id, err := store.InsertUpload(ctx, db, store.NewUpload{TokenSHA256: hash, SessionID: session, RoomID: sfRoom, Name: "a.png", ExpiresAt: now.Add(10 * time.Minute)})
	if err != nil {
		t.Fatal(err)
	}
	u, err := store.OpenUploadByToken(ctx, db, hash, now)
	if err != nil || u == nil || u.ID != id || u.SessionID != session || u.RoomID != sfRoom {
		t.Fatalf("open upload = %+v %v", u, err)
	}
	if u, _ := store.OpenUploadByToken(ctx, db, []byte("other"), now); u != nil {
		t.Errorf("unknown token found %+v", u)
	}
	if u, _ := store.OpenUploadByToken(ctx, db, hash, now.Add(11*time.Minute)); u != nil {
		t.Errorf("expired upload found %+v", u)
	}
	s := store.StoredUpload{Mime: "image/png", Size: 3, SHA256: "ab", Data: []byte("abc")}
	if ok, err := store.StoreUpload(ctx, db, id, now, s); err != nil || !ok {
		t.Fatalf("store = %v %v", ok, err)
	}
	if ok, _ := store.StoreUpload(ctx, db, id, now, s); ok {
		t.Error("the address took a second file")
	}
	if u, _ := store.OpenUploadByToken(ctx, db, hash, now); u != nil {
		t.Error("a stored upload is still open")
	}
	if n, err := store.DeleteExpiredUploads(ctx, db, now); err != nil || n != 0 {
		t.Errorf("deleted %d %v before expiry", n, err)
	}
	if n, err := store.DeleteExpiredUploads(ctx, db, now.Add(11*time.Minute)); err != nil || n != 1 {
		t.Errorf("deleted %d %v after expiry", n, err)
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM uploads"); n != 0 {
		t.Errorf("%d uploads left", n)
	}
}

func TestDownload_TakenOnceByItsSessionOnly(t *testing.T) {
	db := storetest.New(t)
	ctx, now, session := t.Context(), time.Now(), uuid.New()
	d := store.NewDownload{TokenSHA256: []byte("h"), SessionID: session, RoomID: sfRoom, Name: "a.pdf", Mime: "application/pdf", Size: 3, SHA256: "ab", Data: []byte("abc"), ExpiresAt: now.Add(10 * time.Minute)}
	if err := store.InsertDownload(ctx, db, d); err != nil {
		t.Fatal(err)
	}
	if got, _ := store.TakeDownload(ctx, db, d.TokenSHA256, uuid.New(), now); got != nil {
		t.Fatal("another session took the file")
	}
	if got, _ := store.TakeDownload(ctx, db, d.TokenSHA256, session, now.Add(11*time.Minute)); got != nil {
		t.Fatal("an expired file was given")
	}
	got, err := store.TakeDownload(ctx, db, d.TokenSHA256, session, now)
	if err != nil || got == nil || string(got.Data) != "abc" || got.Mime != "application/pdf" {
		t.Fatalf("take = %+v %v", got, err)
	}
	if got, _ := store.TakeDownload(ctx, db, d.TokenSHA256, session, now); got != nil {
		t.Error("the file was given twice")
	}
	if n := scalar[int](t, db, "SELECT count(*) FROM downloads"); n != 0 {
		t.Errorf("%d downloads left", n)
	}
}

func TestAttachmentFetches_CountInWindow(t *testing.T) {
	db := storetest.New(t)
	ctx, now := t.Context(), time.Now()
	session := uuid.New()
	for _, age := range []time.Duration{time.Minute, 5 * time.Minute, 11 * time.Minute} {
		if err := store.InsertAttachmentFetch(ctx, db, sfRoom, 1, session, now.Add(-age)); err != nil {
			t.Fatal(err)
		}
	}
	if err := store.InsertAttachmentFetch(ctx, db, "!other:example.com", 1, session, now); err != nil {
		t.Fatal(err)
	}
	if n, err := store.CountAttachmentFetches(ctx, db, sfRoom, now.Add(-10*time.Minute)); err != nil || n != 2 {
		t.Errorf("count = %d %v, want 2", n, err)
	}
}

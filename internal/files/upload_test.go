package files

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/google/uuid"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

func sum(b []byte) string { s := sha256.Sum256(b); return hex.EncodeToString(s[:]) }

func toolErr(t *testing.T, err error) *contract.ToolError {
	t.Helper()
	var te *contract.ToolError
	if !errors.As(err, &te) {
		t.Fatalf("err = %v, want a *ToolError", err)
	}
	return te
}

func TestUpload_AnswerShape(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	out := ok(t, call(t, r.agent(s), "chat_upload", map[string]any{"name": "a.png", "size": 10}))
	url := out["url"].(string)
	token, found := strings.CutPrefix(url, public+"/files/")
	if !found || len(token) != 43 || strings.ContainsAny(token, "+/=") {
		t.Errorf("url = %q, want <public>/files/<43 base64url characters>", url)
	}
	if out["method"] != "PUT" || out["max_bytes"].(float64) != float64(r.vals.Limits.Agent.FileMaxBytes) {
		t.Errorf("answer = %v", out)
	}
	exp, err := time.Parse(time.RFC3339, out["expires_at"].(string))
	if err != nil || !exp.Equal(t0.Add(10*time.Minute)) {
		t.Errorf("expires_at = %v %v, want t0+10m", out["expires_at"], err)
	}
	if _, err := uuid.Parse(out["file_id"].(string)); err != nil {
		t.Errorf("file_id = %v", out["file_id"])
	}
	// The database holds the hash only.
	all := scalar[string](t, r.db, "SELECT string_agg(u::text, ' ') FROM uploads u")
	if strings.Contains(all, token) {
		t.Error("the token is in the uploads table")
	}
	h := sha256.Sum256([]byte(token))
	if got := scalar[[]byte](t, r.db, "SELECT token_sha256 FROM uploads"); !bytes.Equal(got, h[:]) {
		t.Error("the stored value is not the SHA-256 of the token")
	}
	if strings.Contains(r.logs.String(), token) {
		t.Error("the token is in the log")
	}
}

func TestUpload_OnceAndOnlyOwnSession(t *testing.T) {
	r := newRig(t)
	a, b := r.session(roomA, true), r.session(roomB, true)
	id, url := r.upload(r.agent(a), "a.txt", 5)
	body := []byte("hello")

	if resp := r.put(url, b, body); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("PUT by another session = %d, want 404", resp.StatusCode)
	}
	if resp := r.do(http.MethodPut, r.local(url), "", bytes.NewReader(body)); resp.StatusCode != http.StatusUnauthorized {
		t.Fatalf("PUT without a caller = %d, want 401", resp.StatusCode)
	}
	if resp := r.put(url, a, body); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT by the owner = %d, want 200 (the address of another session's try must stay)", resp.StatusCode)
	}
	if resp := r.put(url, a, body); resp.StatusCode != http.StatusNotFound {
		t.Fatalf("second PUT = %d, want 404", resp.StatusCode)
	}

	// A file of session A in a send of B is not found.
	send := r.newSend(b, roomB)
	_, err := claim(t, r, b, roomB, send, id)
	if te := toolErr(t, err); te.Code != "file_not_found" {
		t.Errorf("claim by B = %v, want file_not_found", te)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads"); n != 1 {
		t.Errorf("a refused claim changed the uploads: %d rows", n)
	}
	// The same session in another room does not find it either.
	if _, err := claim(t, r, a, roomB, send, id); err == nil || toolErr(t, err).Code != "file_not_found" {
		t.Errorf("claim of a file for another room = %v, want file_not_found", err)
	}
	// The owner claims it; the upload is deleted with its bytes.
	sendA := r.newSend(a, roomA)
	got, err := claim(t, r, a, roomA, sendA, id)
	if err != nil || len(got) != 1 {
		t.Fatalf("claim = %v %v", got, err)
	}
	if got[0].Name != "a.txt" || got[0].Mime != "text/plain" || got[0].Msgtype != "m.file" || got[0].Position != 0 || got[0].SendID != sendA {
		t.Errorf("file = %+v", got[0])
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads"); n != 0 {
		t.Errorf("used upload is still stored: %d rows", n)
	}
	if string(scalar[[]byte](t, r.db, "SELECT data FROM send_files WHERE send_id = $1", sendA)) != "hello" {
		t.Error("send_files does not hold the bytes")
	}
	if _, err := claim(t, r, a, roomA, r.newSend(a, roomA), id); err == nil || toolErr(t, err).Code != "file_not_found" {
		t.Errorf("second claim = %v, want file_not_found", err)
	}
}

func TestUpload_ExpiredIsRefusedAndDeleted(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	cs := r.agent(s)
	_, url := r.upload(cs, "a.txt", 4)
	id2, url2 := r.upload(cs, "b.txt", 6)
	if resp := r.put(url2, s, []byte("stored")); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	r.clock.add(10*time.Minute + time.Second)
	if resp := r.put(url, s, []byte("late")); resp.StatusCode != http.StatusNotFound {
		t.Errorf("PUT after 10 minutes = %d, want 404", resp.StatusCode)
	}
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), id2); err == nil || toolErr(t, err).Code != "file_not_found" {
		t.Errorf("claim of an expired file = %v, want file_not_found", err)
	}
	if n, err := r.f.Sweep(t.Context()); err != nil || n != 2 {
		t.Errorf("sweep = %d %v, want 2 uploads gone", n, err)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads"); n != 0 {
		t.Errorf("%d uploads are left", n)
	}
}

func TestUpload_WithoutFlag(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, false)
	code, _ := refusal(t, call(t, r.agent(s), "chat_upload", map[string]any{"name": "a.txt", "size": 1}))
	if code != "files_not_allowed" {
		t.Errorf("code = %s, want files_not_allowed", code)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads"); n != 0 {
		t.Errorf("an upload was stored: %d", n)
	}
	// An unbound session has no room to upload to.
	code, _ = refusal(t, call(t, r.agent(uuid.New()), "chat_upload", map[string]any{"name": "a.txt", "size": 1}))
	if code != "room_unbound" {
		t.Errorf("unbound code = %s, want room_unbound", code)
	}
}

func TestUpload_ReturnsSizeAndHash(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	_, url := r.upload(r.agent(s), "a.txt", 11)
	body := []byte("hello world")
	resp := r.put(url, s, body)
	if resp.StatusCode != http.StatusOK {
		t.Fatalf("status = %d", resp.StatusCode)
	}
	var out struct {
		Size   int64  `json:"size"`
		SHA256 string `json:"sha256"`
	}
	if err := json.Unmarshal(readAll(t, resp), &out); err != nil {
		t.Fatal(err)
	}
	if out.Size != 11 || out.SHA256 != sum(body) {
		t.Errorf("answer = %+v, want size 11 and the SHA-256 of the body", out)
	}
}

func TestUpload_DescriptionTellsToCompare(t *testing.T) {
	r := newRig(t)
	tools, err := r.agent(r.session(roomA, true)).ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	found := false
	for _, tool := range tools.Tools {
		if tool.Name != "chat_upload" {
			continue
		}
		found = true
		d := strings.ToLower(tool.Description)
		for _, want := range []string{"compare", "size", "sha256", "put"} {
			if !strings.Contains(d, want) {
				t.Errorf("description lacks %q: %s", want, tool.Description)
			}
		}
	}
	if !found {
		t.Error("no chat_upload tool")
	}
}

func TestUpload_AfterTurnEnded(t *testing.T) {
	// R48: every end other than completed.
	for _, reason := range []string{"timeout", "cancelled", "question_expired", "turn_failed", "pseudonym_disclosed"} {
		t.Run(reason, func(t *testing.T) {
			r := newRig(t)
			s := r.session(roomA, true)
			r.exec("INSERT INTO runs (room_id, agent, kind, status, reason, session_id) VALUES ($1, 'kagent/chat', 'first', 'failed', $2, $3)", roomA, reason, s)
			code, _ := refusal(t, call(t, r.agent(s), "chat_upload", map[string]any{"name": "a.txt", "size": 1}))
			if code != "turn_ended" {
				t.Errorf("code = %s, want turn_ended", code)
			}
			if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads"); n != 0 {
				t.Errorf("an upload was stored: %d", n)
			}
		})
	}
	t.Run("a finished run does not end the turn", func(t *testing.T) {
		r := newRig(t)
		s := r.session(roomA, true)
		r.exec("INSERT INTO runs (room_id, agent, kind, status, session_id) VALUES ($1, 'kagent/chat', 'first', 'done', $2)", roomA, s)
		ok(t, call(t, r.agent(s), "chat_upload", map[string]any{"name": "a.txt", "size": 1}))
	})
}

func TestUpload_TypeFromBytes(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	jpg := withExif(gradientJPEG(40, 30))
	id, url := r.upload(r.agent(s), "a.pdf", len(jpg))
	if resp := r.put(url, s, jpg); resp.StatusCode != http.StatusOK {
		t.Fatalf("PUT = %d: %s", resp.StatusCode, readAll(t, resp))
	}
	got, err := claim(t, r, s, roomA, r.newSend(s, roomA), id)
	if err != nil || len(got) != 1 {
		t.Fatalf("claim = %v %v", got, err)
	}
	f := got[0]
	if f.Msgtype != "m.image" || f.Mime != "image/jpeg" || f.Name != "a.pdf" {
		t.Errorf("file = %+v, want an image/jpeg sent as m.image", f)
	}
	if f.W == nil || *f.W != 40 || *f.H != 30 {
		t.Errorf("size of the picture = %v x %v", f.W, f.H)
	}
	data := scalar[[]byte](t, r.db, "SELECT data FROM send_files WHERE send_id = $1", f.SendID)
	if bytes.Contains(data, []byte("SECRET-GPS-MARKER")) || bytes.Contains(data, []byte("Exif")) {
		t.Error("the metadata went out with the picture")
	}
	if f.Size != int64(len(data)) || f.SHA256 != sum(data) {
		t.Errorf("size and hash describe the cleaned bytes: %d %s", f.Size, f.SHA256)
	}
}

func TestUpload_SizeLimits(t *testing.T) {
	r := newRig(t, func(_ *config.Files, v *settings.Values) {
		v.Limits.Agent.FileMaxBytes, v.Limits.Agent.ImageMaxBytes = 1000, 500
	})
	s := r.session(roomA, true)
	cs := r.agent(s)
	code, _ := refusal(t, call(t, cs, "chat_upload", map[string]any{"name": "a.txt", "size": 1001}))
	if code != "file_too_large" {
		t.Errorf("declared too large = %s, want file_too_large", code)
	}
	for _, bad := range []int{-1} {
		if res := call(t, cs, "chat_upload", map[string]any{"name": "a.txt", "size": bad}); !res.IsError {
			t.Errorf("size %d accepted", bad)
		}
	}
	_, url := r.upload(cs, "a.txt", 1000)
	big := bytes.Repeat([]byte("a"), 1001)
	if resp := r.put(url, s, big); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("PUT over the limit = %d, want 413", resp.StatusCode)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE status = 'open'"); n != 1 {
		t.Errorf("a refused body used the address: %d open", n)
	}
	// An image has the lower limit of its own.
	img := gradientJPEG(60, 60)
	if len(img) <= 500 {
		t.Fatalf("test picture too small: %d", len(img))
	}
	_, imgURL := r.upload(cs, "a.jpg", len(img))
	if resp := r.put(imgURL, s, img); resp.StatusCode != http.StatusRequestEntityTooLarge {
		t.Errorf("a picture over the image limit = %d, want 413", resp.StatusCode)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE status = 'open'"); n != 2 {
		t.Errorf("a refused picture used the address: %d open", n)
	}
	if resp := r.put(url, s, bytes.Repeat([]byte("a"), 1000)); resp.StatusCode != http.StatusOK {
		t.Errorf("a fitting body after the refusals = %d, want 200", resp.StatusCode)
	}
}

func TestUpload_StopsReadingAtTheLimit(t *testing.T) {
	r := newRig(t, func(_ *config.Files, v *settings.Values) { v.Limits.Agent.FileMaxBytes = 1000 })
	s := r.session(roomA, true)
	_, url := r.upload(r.agent(s), "a.txt", 10)
	// A declared length over the limit is refused before a byte is read.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, r.local(url), &neverRead{t: t})
	req.ContentLength = 1 << 30
	req.Header.Set("Authorization", "Bearer "+s.String())
	resp, err := http.DefaultClient.Do(req)
	if err == nil {
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != http.StatusRequestEntityTooLarge {
			t.Errorf("status = %d, want 413", resp.StatusCode)
		}
	}
}

type neverRead struct{ t *testing.T }

func (n *neverRead) Read(p []byte) (int, error) {
	time.Sleep(10 * time.Millisecond)
	for i := range p[:min(len(p), 64)] {
		p[i] = 'a'
	}
	return min(len(p), 64), nil
}

func TestUpload_UnknownAddress(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	for _, url := range []string{public + "/files/" + strings.Repeat("A", 43), public + "/files/x", public + "/files/%2e%2e"} {
		if resp := r.put(url, s, []byte("a")); resp.StatusCode != http.StatusNotFound {
			t.Errorf("PUT %s = %d, want 404", url, resp.StatusCode)
		}
		if resp := r.get(url, s); resp.StatusCode != http.StatusNotFound {
			t.Errorf("GET %s = %d, want 404", url, resp.StatusCode)
		}
	}
}

func TestUpload_UndecodablePictureIsRefused(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	broken := append([]byte{0xff, 0xd8, 0xff}, bytes.Repeat([]byte("garbage"), 10)...)
	_, url := r.upload(r.agent(s), "a.jpg", len(broken))
	resp := r.put(url, s, broken)
	if resp.StatusCode != http.StatusUnprocessableEntity {
		t.Errorf("PUT of a broken picture = %d, want 422", resp.StatusCode)
	}
}

func TestClaim_RoomByteBudget(t *testing.T) {
	r := newRig(t, func(_ *config.Files, v *settings.Values) { v.Limits.Agent.RoomFileBytesPerHour = 100 })
	s := r.session(roomA, true)
	other := r.session(roomB, true)
	cs := r.agent(s)
	put := func(n int) string {
		id, url := r.upload(cs, "a.txt", n)
		if resp := r.put(url, s, bytes.Repeat([]byte("a"), n)); resp.StatusCode != 200 {
			t.Fatal(resp.StatusCode)
		}
		return id
	}
	// Bytes of earlier sends of any session count, bytes of another room do not.
	r.exec("INSERT INTO sends (id, session_id, kind, room_id, status) VALUES (900, $1, 'message', $2, 'sent'), (901, $1, 'message', $3, 'sent')", other, roomA, roomB)
	r.exec("INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256) VALUES (900, 0, $1, 'x', 'text/plain', 'm.file', 60, 'x'), (901, 0, $1, 'x', 'text/plain', 'm.file', 1000, 'x')", uuid.New())
	if code, _ := refusal(t, call(t, cs, "chat_upload", map[string]any{"name": "a.txt", "size": 41})); code != "room_file_bytes_limit" {
		t.Errorf("chat_upload over the budget = %s, want room_file_bytes_limit", code)
	}
	id := put(40)
	// A send of another session that lands meanwhile can push the claim over the budget.
	r.exec("INSERT INTO sends (id, session_id, kind, room_id, status) VALUES (902, $1, 'message', $2, 'sent')", other, roomA)
	r.exec("INSERT INTO send_files (send_id, position, upload_id, name, mime, msgtype, size, sha256) VALUES (902, 0, $1, 'x', 'text/plain', 'm.file', 1, 'x')", uuid.New())
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), id); err == nil || toolErr(t, err).Code != "room_file_bytes_limit" {
		t.Fatalf("claim over the budget = %v, want room_file_bytes_limit", err)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads"); n != 1 {
		t.Errorf("a refused claim consumed the upload: %d", n)
	}
	r.exec("UPDATE sends SET status = 'refused' WHERE id = 902")
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), id); err != nil {
		t.Errorf("claim of exactly the rest of the budget = %v", err)
	}
	// What was claimed counts once: as a send, no longer as a waiting upload.
	if code, _ := refusal(t, call(t, cs, "chat_upload", map[string]any{"name": "a.txt", "size": 1})); code != "room_file_bytes_limit" {
		t.Errorf("chat_upload with the budget spent = %s, want room_file_bytes_limit", code)
	}
}

func TestClaim_Rules(t *testing.T) {
	r := newRig(t, func(_ *config.Files, v *settings.Values) { v.Limits.Agent.FilesPerSend = 2 })
	s := r.session(roomA, true)
	cs := r.agent(s)
	var ids []string
	for i := range 3 {
		id, url := r.upload(cs, "f"+string(rune('a'+i))+".txt", 1)
		r.put(url, s, []byte("x"))
		ids = append(ids, id)
	}
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), ids...); err == nil || toolErr(t, err).Code != "invalid_request" {
		t.Errorf("3 files with a limit of 2 = %v, want invalid_request", err)
	}
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), ids[0], ids[0]); err == nil || toolErr(t, err).Code != "file_not_found" {
		t.Errorf("the same file twice = %v, want file_not_found", err)
	}
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), uuid.NewString()); err == nil || toolErr(t, err).Code != "file_not_found" {
		t.Errorf("unknown id = %v, want file_not_found", err)
	}
	got, err := claim(t, r, s, roomA, r.newSend(s, roomA), ids[1], ids[0])
	if err != nil || len(got) != 2 || got[0].Name != "fb.txt" || got[1].Name != "fa.txt" || got[1].Position != 1 {
		t.Errorf("claim in the order given = %+v %v", got, err)
	}
	if got, err := claim(t, r, s, roomA, r.newSend(s, roomA)); err != nil || got != nil {
		t.Errorf("claim of nothing = %v %v", got, err)
	}
	// A room that stopped taking files refuses the claim.
	r.patch(roomA, store.RoomSettingsPatch{AgentsMaySendFiles: store.Put(false)})
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), ids[2]); err == nil || toolErr(t, err).Code != "files_not_allowed" {
		t.Errorf("claim without the flag = %v, want files_not_allowed", err)
	}
}

func TestUpload_PseudonymInNameIsRefusedInAnonymizedRoom(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	r.patch(roomA, store.RoomSettingsPatch{AnonymizeNames: store.Put(true)})
	code, _ := refusal(t, call(t, r.agent(s), "chat_upload", map[string]any{"name": "user-0123456789ab.txt", "size": 1}))
	if code != "pseudonym_disclosed" {
		t.Errorf("code = %s, want pseudonym_disclosed", code)
	}
	r.patch(roomA, store.RoomSettingsPatch{AnonymizeNames: store.Put(false)})
	ok(t, call(t, r.agent(s), "chat_upload", map[string]any{"name": "user-0123456789ab.txt", "size": 1}))
}

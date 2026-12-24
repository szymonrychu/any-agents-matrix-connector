package fakesynapse

import (
	"io"
	"net/http"
	"strings"
	"testing"
	"time"
)

func call(t *testing.T, s *Server, method, path, body string, token string) (int, string) {
	t.Helper()
	req, _ := http.NewRequest(method, s.URL+path, strings.NewReader(body))
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = resp.Body.Close() }()
	b, _ := io.ReadAll(resp.Body)
	return resp.StatusCode, string(b)
}

func TestTxnIsPerDeviceAndRoomAndForgettable(t *testing.T) {
	s := New(t)
	s.AddRoom("!a:example.com", nil, map[string]string{s.UserID: "Bot"})
	s.AddRoom("!b:example.com", nil, map[string]string{s.UserID: "Bot"})
	put := func(room string) string {
		_, b := call(t, s, "PUT", "/_matrix/client/v3/rooms/"+room+"/send/m.room.message/t1", `{"msgtype":"m.text","body":"x"}`, s.Token)
		return b
	}
	a1, a2, b1 := put("!a:example.com"), put("!a:example.com"), put("!b:example.com")
	if a1 != a2 || a1 == b1 {
		t.Errorf("same room same txn %s/%s, other room %s", a1, a2, b1)
	}
	s.DeviceID = "second"
	if a3 := put("!a:example.com"); a3 == a1 {
		t.Error("another device shares the transaction memory")
	}
	s.ForgetTxn()
	s.DeviceID = "amc-test-device"
	if a4 := put("!a:example.com"); a4 == a1 {
		t.Error("ForgetTxn did not forget")
	}
}

func TestMediaNeedsLogin(t *testing.T) {
	s := New(t)
	s.PutMedia("example.com", "m1", []byte("x"))
	if st, _ := call(t, s, "GET", "/_matrix/client/v1/media/download/example.com/m1", "", ""); st != 401 {
		t.Errorf("without token: %d", st)
	}
	if st, b := call(t, s, "GET", "/_matrix/client/v1/media/download/example.com/m1", "", s.Token); st != 200 || b != "x" {
		t.Errorf("with token: %d %q", st, b)
	}
	if st, _ := call(t, s, "GET", "/_matrix/media/v3/download/example.com/m1", "", s.Token); st != 404 {
		t.Errorf("unauthenticated endpoint: %d, want 404 as Synapse answers", st)
	}
}

func TestFailNextCarriesRetryAfter(t *testing.T) {
	s := New(t)
	s.FailNext("/whoami", 429, 3e9)
	req, _ := http.NewRequest("GET", s.URL+"/_matrix/client/v3/account/whoami", nil)
	req.Header.Set("Authorization", "Bearer "+s.Token)
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != 429 || resp.Header.Get("Retry-After") != "3" {
		t.Errorf("%d %q", resp.StatusCode, resp.Header.Get("Retry-After"))
	}
	if st, _ := call(t, s, "GET", "/_matrix/client/v3/account/whoami", "", s.Token); st != 200 {
		t.Errorf("failure is not one-shot: %d", st)
	}
}

func TestCutUploadIsNoUpload(t *testing.T) {
	s := New(t)
	r, w := io.Pipe()
	req, _ := http.NewRequest(http.MethodPost, s.URL+"/_matrix/media/v3/upload", r)
	req.Header.Set("Authorization", "Bearer "+s.Token)
	req.ContentLength = 128 << 10
	done := make(chan struct{})
	go func() {
		defer close(done)
		if resp, err := http.DefaultClient.Do(req); err == nil {
			_ = resp.Body.Close()
		}
	}()
	if _, err := w.Write(make([]byte, 64<<10)); err != nil {
		t.Fatal(err)
	}
	for deadline := time.Now().Add(5 * time.Second); s.UploadedBytes() == 0; time.Sleep(time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatal("the upload is not read as it arrives")
		}
	}
	_ = w.CloseWithError(io.ErrUnexpectedEOF)
	<-done
	s.srv.Close() // waits for the handler
	if up := s.Uploads(); len(up) != 0 {
		t.Errorf("a cut body became an upload of %d bytes", len(up[0].Data))
	}
}

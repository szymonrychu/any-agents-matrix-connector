package files

import (
	"bufio"
	"bytes"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptrace"
	"net/url"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/media"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

// uploadsInParallel asks for n addresses at once and counts the answers by code.
func uploadsInParallel(t *testing.T, cs *mcp.ClientSession, n, size int) map[string]int {
	t.Helper()
	var mu sync.Mutex
	got := map[string]int{}
	var wg sync.WaitGroup
	for range n {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res, err := cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "chat_upload", Arguments: map[string]any{"name": "a.txt", "size": size}})
			code := "ok"
			switch {
			case err != nil:
				code = "error"
			case res.IsError:
				code = strings.Split(strings.SplitN(text(res), `"code":"`, 2)[1], `"`)[0]
			}
			mu.Lock()
			got[code]++
			mu.Unlock()
		}()
	}
	wg.Wait()
	return got
}

func TestUpload_SessionCountIsCapped(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, true))
	if got := uploadsInParallel(t, cs, 20, 1); got["ok"] != maxPendingPerSession || got["rate_limited"] != 20-maxPendingPerSession {
		t.Fatalf("20 parallel calls = %v, want %d ok and the rest rate_limited", got, maxPendingPerSession)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads"); n != maxPendingPerSession {
		t.Errorf("%d uploads stored", n)
	}
	// Expired addresses free their share.
	r.clock.add(10*time.Minute + time.Second)
	if got := uploadsInParallel(t, cs, 3, 1); got["ok"] != 3 {
		t.Errorf("after expiry = %v", got)
	}
}

func TestUpload_StoredCountsToo(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	cs := r.agent(s)
	for range maxPendingPerSession {
		_, url := r.upload(cs, "a.txt", 1)
		if resp := r.put(url, s, []byte("x")); resp.StatusCode != http.StatusOK {
			t.Fatal(resp.StatusCode)
		}
	}
	if code, _ := refusal(t, call(t, cs, "chat_upload", map[string]any{"name": "a.txt", "size": 1})); code != "rate_limited" {
		t.Errorf("code = %s, want rate_limited", code)
	}
	// Claimed files leave the count.
	rows := scalar[string](t, r.db, "SELECT id::text FROM uploads LIMIT 1")
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), uuid.MustParse(rows).String()); err != nil {
		t.Fatal(err)
	}
	r.upload(cs, "a.txt", 1)
}

func TestUpload_RoomCountIsCapped(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	for range maxPendingPerRoom - 3 {
		r.exec("INSERT INTO uploads (token_sha256, session_id, room_id, name, size, expires_at) VALUES ($1, $2, $3, 'x', 1, $4)", []byte(uuid.NewString()), uuid.New(), roomA, t0.Add(time.Minute))
	}
	got := uploadsInParallel(t, r.agent(s), 10, 1)
	if got["ok"] != 3 || got["rate_limited"] != 7 {
		t.Errorf("10 parallel calls = %v, want 3 ok and 7 rate_limited", got)
	}
	// Another room is not affected.
	other := r.session(roomB, true)
	r.upload(r.agent(other), "a.txt", 1)
}

func TestUpload_BytesAreCapped(t *testing.T) {
	// A session: FilesPerSend * FileMaxBytes together.
	r := newRig(t, func(_ *config.Files, v *settings.Values) {
		v.Limits.Agent.FileMaxBytes = 1000
		v.Limits.Agent.FilesPerSend = 2
	})
	cs := r.agent(r.session(roomA, true))
	if got := uploadsInParallel(t, cs, 5, 1000); got["ok"] != 2 || got["room_file_bytes_limit"] != 3 {
		t.Errorf("5 parallel calls of 1000 bytes = %v, want 2 ok and 3 room_file_bytes_limit", got)
	}
	// A room: the budget of the hour covers what waits and what was sent.
	r = newRig(t, func(_ *config.Files, v *settings.Values) {
		v.Limits.Agent.RoomFileBytesPerHour = 100
		v.Limits.Agent.FilesPerSend = 8
	})
	s := r.session(roomA, true)
	cs = r.agent(s)
	if got := uploadsInParallel(t, cs, 6, 30); got["ok"] != 3 || got["room_file_bytes_limit"] != 3 {
		t.Errorf("6 parallel calls of 30 bytes against 100 = %v, want 3 ok and 3 room_file_bytes_limit", got)
	}
	r.clock.add(10*time.Minute + time.Second)
	r.upload(cs, "a.txt", 30) // expired addresses free their bytes
}

// Stored bytes count once: waiting as an upload, then as a send.
func TestUpload_StoredBytesAreNotCountedTwice(t *testing.T) {
	r := newRig(t, func(_ *config.Files, v *settings.Values) { v.Limits.Agent.RoomFileBytesPerHour = 100 })
	s := r.session(roomA, true)
	cs := r.agent(s)
	id, url := r.upload(cs, "a.txt", 60)
	if resp := r.put(url, s, bytes.Repeat([]byte("a"), 60)); resp.StatusCode != http.StatusOK {
		t.Fatal(resp.StatusCode)
	}
	if code, _ := refusal(t, call(t, cs, "chat_upload", map[string]any{"name": "b.txt", "size": 41})); code != "room_file_bytes_limit" {
		t.Errorf("41 more bytes while 60 wait = %s", code)
	}
	if _, err := claim(t, r, s, roomA, r.newSend(s, roomA), id); err != nil {
		t.Fatal(err)
	}
	r.upload(cs, "b.txt", 40) // 60 sent + 40 waiting = 100
	if code, _ := refusal(t, call(t, cs, "chat_upload", map[string]any{"name": "c.txt", "size": 1})); code != "room_file_bytes_limit" {
		t.Errorf("101 bytes = %s, want refused (counted twice would have refused the 40)", code)
	}
}

func TestUpload_SizeMustMatch(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	cs := r.agent(s)
	_, url := r.upload(cs, "a.txt", 5)
	for _, body := range []string{"123456", "1234", ""} {
		if resp := r.put(url, s, []byte(body)); resp.StatusCode != http.StatusBadRequest {
			t.Errorf("PUT of %d bytes for 5 = %d, want 400", len(body), resp.StatusCode)
		}
	}
	// A chunked body of the wrong size is read, compared and refused too.
	req, _ := http.NewRequestWithContext(t.Context(), http.MethodPut, r.local(url), strings.NewReader("123456"))
	req.ContentLength = -1
	req.Header.Set("Authorization", "Bearer "+s.String())
	resp, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	_ = resp.Body.Close()
	if resp.StatusCode != http.StatusBadRequest {
		t.Errorf("chunked PUT of 6 bytes for 5 = %d, want 400", resp.StatusCode)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE status = 'stored'"); n != 0 {
		t.Errorf("%d files stored after refusals", n)
	}
	if resp := r.put(url, s, []byte("12345")); resp.StatusCode != http.StatusOK {
		t.Errorf("the address does not work after the refusals: %d", resp.StatusCode)
	}
}

func TestUpload_ParallelPutsStoreOneFile(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	_, url := r.upload(r.agent(s), "a.txt", 5)
	codes := make(chan int, 8)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 8 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp := r.put(url, s, []byte("12345"))
			codes <- resp.StatusCode
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	count := map[int]int{}
	for c := range codes {
		count[c]++
	}
	if count[200] != 1 || count[404] != 7 {
		t.Errorf("answers = %v, want one 200 and seven 404", count)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE status = 'stored'"); n != 1 {
		t.Errorf("%d files stored", n)
	}
}

// rawRequest opens a connection to the test server and writes the head of a request.
func (r *rig) rawRequest(method, address string, session uuid.UUID, contentLength int) net.Conn {
	r.t.Helper()
	u, err := url.Parse(r.local(address))
	if err != nil {
		r.t.Fatal(err)
	}
	conn, err := net.Dial("tcp", u.Host)
	if err != nil {
		r.t.Fatal(err)
	}
	r.t.Cleanup(func() { _ = conn.Close() })
	_ = conn.(*net.TCPConn).SetReadBuffer(4096) // a slow reader: a long body cannot fit in the buffers
	head := fmt.Sprintf("%s %s HTTP/1.1\r\nHost: %s\r\nAuthorization: Bearer %s\r\n", method, u.Path, u.Host, session)
	if contentLength >= 0 {
		head += fmt.Sprintf("Content-Length: %d\r\n", contentLength)
	}
	if _, err := conn.Write([]byte(head + "\r\n")); err != nil {
		r.t.Fatal(err)
	}
	return conn
}

func TestUpload_CutPutStoresNothing(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	_, url := r.upload(r.agent(s), "a.txt", 1000)
	conn := r.rawRequest(http.MethodPut, url, s, 1000)
	if _, err := conn.Write(bytes.Repeat([]byte("a"), 10)); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close() // the connection is cut in the middle of the body
	time.Sleep(200 * time.Millisecond)
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE status = 'open'"); n != 1 {
		t.Fatalf("open uploads = %d, want 1: the cut PUT used the address", n)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE data IS NOT NULL"); n != 0 {
		t.Errorf("%d files stored from a cut PUT", n)
	}
	if resp := r.put(url, s, bytes.Repeat([]byte("b"), 1000)); resp.StatusCode != http.StatusOK {
		t.Errorf("the address cannot be used again: %d", resp.StatusCode)
	}
}

// bigAddressFor makes a download address of a PDF of n bytes.
func (r *rig) bigDownload(s uuid.UUID, n int) (address string, data []byte) {
	r.t.Helper()
	data = pdf(n)
	out := ok(r.t, fetch(r.t, r.agent(s), fmt.Sprintf("m%d", r.mediaRow(data, "file", "application/pdf", "big.pdf"))))
	return out["url"].(string), data
}

func TestDownload_CutTransferKeepsTheFile(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, false)
	address, data := r.bigDownload(s, 5<<20+512<<10)
	conn := r.rawRequest(http.MethodGet, address, s, -1)
	br := bufio.NewReader(conn)
	resp, err := http.ReadResponse(br, nil)
	if err != nil || resp.StatusCode != http.StatusOK {
		t.Fatalf("response = %v %v", resp, err)
	}
	buf := make([]byte, 1024)
	if _, err := br.Read(buf); err != nil {
		t.Fatal(err)
	}
	_ = conn.Close() // cut after the first kilobyte
	deadline := time.Now().Add(5 * time.Second)
	for scalar[string](t, r.db, "SELECT status FROM downloads") != "open" {
		if time.Now().After(deadline) {
			t.Fatal("the address did not become usable again after a cut transfer")
		}
		time.Sleep(50 * time.Millisecond)
	}
	again := r.get(address, s)
	got := readAll(t, again)
	if again.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
		t.Fatalf("second GET = %d with %d bytes, want the whole file", again.StatusCode, len(got))
	}
	// Delivered whole: gone. The handler deletes the row after the client has the body.
	waitFor(t, "the delivered download is deleted", func() bool {
		return scalar[int](t, r.db, "SELECT count(*) FROM downloads") == 0
	})
	if n := scalar[int](t, r.db, "SELECT count(*) FROM downloads"); n != 0 {
		t.Errorf("%d downloads left after a delivery", n)
	}
	if r.get(address, s).StatusCode != http.StatusNotFound {
		t.Error("a delivered file is available again")
	}
}

func TestDownload_ParallelGetsDeliverOnce(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, false)
	address, _ := r.bigDownload(s, 2<<20)
	codes := make(chan int, 6)
	var wg sync.WaitGroup
	start := make(chan struct{})
	for range 6 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			<-start
			resp := r.get(address, s)
			_, _ = readAllQuiet(resp)
			codes <- resp.StatusCode
		}()
	}
	close(start)
	wg.Wait()
	close(codes)
	count := map[int]int{}
	for c := range codes {
		count[c]++
	}
	if count[200] != 1 || count[404] != 5 {
		t.Errorf("answers = %v, want one 200 and five 404", count)
	}
}

func readAllQuiet(resp *http.Response) (int, error) {
	n := 0
	buf := make([]byte, 32<<10)
	for {
		m, err := resp.Body.Read(buf)
		n += m
		if err != nil {
			return n, err
		}
	}
}

// setSlots replaces the process-wide limit for a test.
func setSlots(t *testing.T, n int, wait time.Duration) {
	t.Helper()
	oldSlots, oldWait := slots, slotWait
	slots, slotWait = make(chan struct{}, n), wait
	t.Cleanup(func() { slots, slotWait = oldSlots, oldWait })
}

func TestFiles_ProcessWideLimit(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, true)
	cs := r.agent(s)
	_, putURL := r.upload(cs, "a.txt", 5)
	address, data := r.bigDownload(s, 2000)
	attachment := r.mediaRow(pdf(300), "file", "application/pdf", "d.pdf")

	setSlots(t, 2, 100*time.Millisecond)
	slots <- struct{}{}
	slots <- struct{}{} // every slot is taken
	for name, resp := range map[string]*http.Response{"PUT": r.put(putURL, s, []byte("12345")), "GET": r.get(address, s)} {
		if resp.StatusCode != http.StatusServiceUnavailable || resp.Header.Get("Retry-After") == "" {
			t.Errorf("%s = %d (Retry-After %q), want 503 with Retry-After", name, resp.StatusCode, resp.Header.Get("Retry-After"))
		}
	}
	if code, _ := refusal(t, fetch(t, cs, fmt.Sprintf("m%d", attachment))); code != "rate_limited" {
		t.Errorf("attachment while busy = %s, want rate_limited", code)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE status = 'open'"); n != 1 {
		t.Errorf("a refused PUT used the address: %d open", n)
	}
	<-slots
	<-slots
	if resp := r.put(putURL, s, []byte("12345")); resp.StatusCode != http.StatusOK {
		t.Errorf("PUT with a free slot = %d", resp.StatusCode)
	}
	if resp := r.get(address, s); resp.StatusCode != http.StatusOK || !bytes.Equal(readAll(t, resp), data) {
		t.Errorf("GET with a free slot = %d: the busy refusal must leave the file", resp.StatusCode)
	}
	// The handler gives the slot back after the client has the body.
	waitFor(t, "the slots are free again", func() bool { return len(slots) == 0 })
	if len(slots) != 0 {
		t.Errorf("%d slots still held", len(slots))
	}
}

func TestFiles_LimitHoldsParallelRequests(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	cs := r.agent(s)
	setSlots(t, 2, 5*time.Second)
	var mu sync.Mutex
	running, peak := 0, 0
	r.f.prepare = func(d []byte, l media.Limits) (media.Prepared, error) {
		mu.Lock()
		running++
		peak = max(peak, running)
		mu.Unlock()
		time.Sleep(60 * time.Millisecond)
		mu.Lock()
		running--
		mu.Unlock()
		return media.PrepareInbound(d, l)
	}
	var ids []int64
	for i := range 6 {
		ids = append(ids, r.mediaRow(pdf(100+i), "file", "application/pdf", "d.pdf"))
	}
	r.exec("UPDATE inbound SET media_size = 100")
	var wg sync.WaitGroup
	for _, id := range ids {
		wg.Add(1)
		go func() {
			defer wg.Done()
			_, _ = cs.CallTool(t.Context(), &mcp.CallToolParams{Name: "chat_attachment", Arguments: map[string]any{"id": fmt.Sprintf("m%d", id)}})
		}()
	}
	wg.Wait()
	if peak < 1 || peak > 2 {
		t.Errorf("%d conversions ran at once, want at most 2", peak)
	}
}

// A conversion that outlives its timeout keeps its slot until it really ends.
func TestAttachment_TimedOutConversionKeepsItsSlot(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, false))
	setSlots(t, 2, time.Second)
	old := prepareTimeout
	prepareTimeout = 50 * time.Millisecond
	t.Cleanup(func() { prepareTimeout = old })
	started, release := make(chan struct{}), make(chan struct{})
	r.f.prepare = func(d []byte, l media.Limits) (media.Prepared, error) {
		close(started)
		<-release
		return media.PrepareInbound(d, l)
	}
	res := fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(pdf(100), "file", "application/pdf", "d.pdf")))
	<-started
	if code, d := refusal(t, res); code != "file_unavailable" || d["reason"] != "undecodable" {
		t.Fatalf("answer = %s %v", code, d)
	}
	if len(slots) != 1 {
		t.Fatalf("slots held after the timeout = %d, want 1 (the conversion still runs)", len(slots))
	}
	close(release)
	deadline := time.Now().Add(3 * time.Second)
	for len(slots) != 0 {
		if time.Now().After(deadline) {
			t.Fatal("the slot was never given back")
		}
		time.Sleep(10 * time.Millisecond)
	}
}

func TestAttachment_OldFetchRecordsAreDeleted(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, false))
	for i := range 3 {
		fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(pdf(100+i), "file", "application/pdf", "d.pdf")))
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM attachment_fetches"); n != 3 {
		t.Fatalf("fetches = %d", n)
	}
	r.clock.add(10*time.Minute + time.Second)
	fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(pdf(200), "file", "application/pdf", "d.pdf")))
	if n := scalar[int](t, r.db, "SELECT count(*) FROM attachment_fetches"); n != 1 {
		t.Errorf("fetches after the window = %d, want 1 (the old ones no longer count)", n)
	}
	r.clock.add(10*time.Minute + time.Second)
	if _, err := r.f.Sweep(t.Context()); err != nil {
		t.Fatal(err)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM attachment_fetches"); n != 0 {
		t.Errorf("fetches after a sweep = %d", n)
	}
}

// R42: the gateway swaps the Authorization header only when the request has one.
func TestHeaders_AgentIsToldToSendAuthorization(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, true)
	cs := r.agent(s)
	want := map[string]any{"Authorization": "Bearer x"}
	up := ok(t, call(t, cs, "chat_upload", map[string]any{"name": "a.txt", "size": 1}))
	if h, _ := up["headers"].(map[string]any); len(h) != 1 || h["Authorization"] != want["Authorization"] {
		t.Errorf("chat_upload headers = %v", up["headers"])
	}
	big := ok(t, fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(pdf(500), "file", "application/pdf", "d.pdf"))))
	if h, _ := big["headers"].(map[string]any); len(h) != 1 || h["Authorization"] != want["Authorization"] {
		t.Errorf("chat_attachment headers = %v", big["headers"])
	}
	tools, err := cs.ListTools(t.Context(), nil)
	if err != nil {
		t.Fatal(err)
	}
	needs := map[string][]string{
		"chat_upload":     {"curl -sS -H 'Authorization: Bearer x' -T <file> <url>", "placeholder"},
		"chat_attachment": {"curl -sS -H 'Authorization: Bearer x' -o <file> <url>", "placeholder"},
	}
	for _, tool := range tools.Tools {
		for _, part := range needs[tool.Name] {
			if !strings.Contains(tool.Description, part) {
				t.Errorf("%s description lacks %q: %s", tool.Name, part, tool.Description)
			}
		}
	}
}

func setTransferTimeout(t *testing.T, d time.Duration) {
	t.Helper()
	old := transferTimeout
	transferTimeout = d
	t.Cleanup(func() { transferTimeout = old })
}

func waitFor(t *testing.T, what string, cond func() bool) {
	t.Helper()
	deadline := time.Now().Add(5 * time.Second)
	for !cond() {
		if time.Now().After(deadline) {
			t.Fatalf("timed out: %s", what)
		}
		time.Sleep(20 * time.Millisecond)
	}
}

// A client that stalls cannot hold a place for ever.
func TestUpload_StalledPutFreesItsSlot(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, true)
	_, url := r.upload(r.agent(s), "a.txt", 1000)
	setSlots(t, 1, 100*time.Millisecond)
	setTransferTimeout(t, 300*time.Millisecond)
	conn := r.rawRequest(http.MethodPut, url, s, 1000)
	if _, err := conn.Write(bytes.Repeat([]byte("a"), 10)); err != nil { // and then nothing, the connection stays open
		t.Fatal(err)
	}
	waitFor(t, "the slot is taken", func() bool { return len(slots) == 1 })
	waitFor(t, "the slot is free after the limit", func() bool { return len(slots) == 0 })
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE status = 'open'"); n != 1 {
		t.Errorf("open uploads = %d, want the address still open", n)
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM uploads WHERE data IS NOT NULL"); n != 0 {
		t.Errorf("%d files stored from a stalled PUT", n)
	}
	if resp := r.put(url, s, bytes.Repeat([]byte("b"), 1000)); resp.StatusCode != http.StatusOK {
		t.Errorf("the address cannot be used again: %d", resp.StatusCode)
	}
}

func TestDownload_StalledGetFreesItsSlotAndOpensTheAddress(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, false)
	address, data := r.bigDownload(s, 5<<20+512<<10)
	setSlots(t, 1, 100*time.Millisecond)
	setTransferTimeout(t, 300*time.Millisecond)
	conn := r.rawRequest(http.MethodGet, address, s, -1) // reads nothing
	_ = conn
	waitFor(t, "the slot is taken", func() bool { return len(slots) == 1 })
	waitFor(t, "the slot is free after the limit", func() bool { return len(slots) == 0 })
	waitFor(t, "the address is open again", func() bool { return scalar[string](t, r.db, "SELECT status FROM downloads") == "open" })
	setTransferTimeout(t, time.Minute)
	resp := r.get(address, s)
	if got := readAll(t, resp); resp.StatusCode != http.StatusOK || !bytes.Equal(got, data) {
		t.Errorf("GET after the stall = %d with %d bytes", resp.StatusCode, len(got))
	}
}

// request sends one request through the client and tells whether it used a connection that was
// already open.
func (r *rig) request(c *http.Client, method, address string, session uuid.UUID, body []byte) (status int, reused bool) {
	r.t.Helper()
	trace := &httptrace.ClientTrace{GotConn: func(i httptrace.GotConnInfo) { reused = i.Reused }}
	req, err := http.NewRequestWithContext(httptrace.WithClientTrace(r.t.Context(), trace), method, r.local(address), bytes.NewReader(body))
	if err != nil {
		r.t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+session.String())
	resp, err := c.Do(req)
	if err != nil {
		r.t.Fatalf("%s: %v", method, err)
	}
	_, _ = io.Copy(io.Discard, resp.Body)
	_ = resp.Body.Close()
	return resp.StatusCode, reused
}

// The deadline of a transfer is gone when it ends: a connection that is used again after the
// limit works.
func TestTransfers_KeptAliveConnectionOutlivesTheDeadline(t *testing.T) {
	r := newRig(t, smallInline)
	s := r.session(roomA, true)
	cs := r.agent(s)
	setTransferTimeout(t, 250*time.Millisecond)
	client := &http.Client{Transport: &http.Transport{MaxIdleConns: 1}}
	t.Cleanup(client.CloseIdleConnections)
	missing := public + "/files/" + strings.Repeat("A", 43)

	_, putURL := r.upload(cs, "a.txt", 5)
	if st, _ := r.request(client, http.MethodPut, putURL, s, []byte("12345")); st != http.StatusOK {
		t.Fatalf("PUT = %d", st)
	}
	time.Sleep(400 * time.Millisecond)
	if st, reused := r.request(client, http.MethodGet, missing, s, nil); st != http.StatusNotFound || !reused {
		t.Errorf("request after a PUT and the limit = %d, reused %v, want 404 on the same connection", st, reused)
	}

	address, data := r.bigDownload(s, 3000)
	st, reused := r.request(client, http.MethodGet, address, s, nil)
	if st != http.StatusOK || !reused {
		t.Fatalf("GET = %d, reused %v", st, reused)
	}
	_ = data
	time.Sleep(400 * time.Millisecond)
	if st, reused := r.request(client, http.MethodGet, missing, s, nil); st != http.StatusNotFound || !reused {
		t.Errorf("request after a GET and the limit = %d, reused %v, want 404 on the same connection", st, reused)
	}
}

// Package fakesynapse is an in-memory Matrix homeserver for tests: one bot user with one access
// token and one device, rooms, a sync stream, /messages, /context, media and the calls the
// connector makes. It behaves like Synapse where the connector depends on it:
//
//   - Transaction ids are remembered per device and room, not per event type, until ForgetTxn
//     (Synapse forgets them after 24 hours). Events the bot sent show their transaction id in
//     unsigned.transaction_id, in /sync, /messages and /context, and only there.
//   - Sync tokens are s<n> and pagination tokens t<n>, both meaning "after the n-th event". A
//     timeline with more events than the limit keeps the newest and arrives limited with a
//     prev_batch. /messages pages both ways. Sync events carry no room_id, /messages events do.
//   - A sync without a position carries the bot's read receipt of a room in its ephemeral block.
//   - An upload is read as it arrives; a cut body is no upload, one above the upload size is 413.
//   - Media is only served to a caller with a token (/_matrix/client/v1/media/download); the old
//     unauthenticated /_matrix/media/v3/download answers 404.
//   - Errors are Matrix-shaped (errcode, error); a failure queued with FailNext may carry Retry-After.
package fakesynapse

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"maps"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	baseTS     = 1_700_000_000_000
	uploadPath = "/_matrix/media/v3/upload"
)

// Event is an event of a room. StateKey is nil for an event that is not state.
type Event struct {
	EventID  string         `json:"event_id"`
	Type     string         `json:"type"`
	Sender   string         `json:"sender"`
	StateKey *string        `json:"state_key,omitempty"`
	Content  map[string]any `json:"content"`
	TS       int64          `json:"origin_server_ts"`
	RoomID   string         `json:"room_id,omitempty"`
	Unsigned map[string]any `json:"unsigned,omitempty"`

	pos        int
	txn        string          // set when the bot sent the event
	rawContent json.RawMessage // served as the content when set, byte for byte
}

// State returns an event for the state argument of AddRoom.
func State(eventType, stateKey, sender string, content map[string]any) Event {
	return Event{Type: eventType, StateKey: &stateKey, Sender: sender, Content: content}
}

// Sent is an event the bot sent, once per transaction.
type Sent struct {
	EventID, EventType, TxnID string
	Content                   map[string]any
}

// Request is a request the server saw.
type Request struct {
	Method, Path, Query string
	Body                []byte
}

// Upload is a file the bot uploaded.
type Upload struct {
	Filename, ContentType string
	Data                  []byte
}

// Invite is an invite the bot sent.
type Invite struct{ RoomID, UserID string }

type room struct {
	id       string
	creator  string
	state    map[[2]string]*Event
	timeline []*Event
}

type receipt struct {
	eventID string
	ts      int64
}

type failure struct {
	path       string
	status     int
	retryAfter time.Duration
}

// Server is the fake homeserver. Its exported fields may be set before the first call.
type Server struct {
	URL      string // base URL of the server
	Token    string // the only valid access token
	UserID   string // the bot
	DeviceID string // the bot's device; changing it simulates a login from another device

	mu            sync.Mutex
	srv           *httptest.Server
	pos           int
	changed       chan struct{}
	rooms         map[string]*room
	aliases       map[string]string
	filters       []string
	txns          map[[3]string]string
	sent          map[string][]Sent
	created       []map[string]any
	invites       []Invite
	account       map[string]map[string]any
	typing        map[string]bool
	receipts      map[string][]string
	read          map[string]map[string]receipt // room to receipt type to the bot's latest
	readSeq       int64
	uploadedBytes int64
	media         map[string][]byte
	mediaFail     map[string]int
	downloads     []string
	uploads       []Upload
	requests      []Request
	failures      []failure
	drops         []string
	tokenValid    bool
	timelineLimit int
	emptyPage     bool
	noContext     bool
	uploadSize    int64
	emptyNext     bool
}

// New starts a server that is stopped when the test ends.
func New(t testing.TB) *Server {
	s := &Server{
		Token: "syt_fake_access_token", UserID: "@bot:example.com", DeviceID: "amc-test-device",
		changed: make(chan struct{}), rooms: map[string]*room{}, aliases: map[string]string{},
		txns: map[[3]string]string{}, sent: map[string][]Sent{}, account: map[string]map[string]any{},
		typing: map[string]bool{}, receipts: map[string][]string{}, read: map[string]map[string]receipt{}, media: map[string][]byte{},
		mediaFail: map[string]int{}, tokenValid: true, uploadSize: 52428800,
	}
	s.srv = httptest.NewServer(http.HandlerFunc(s.serve))
	s.URL = s.srv.URL
	t.Cleanup(s.srv.Close)
	return s
}

func (s *Server) serverName() string {
	_, name, _ := strings.Cut(s.UserID, ":")
	return name
}

// Helpers that drive the server from a test.

// AddRoom creates a room with state events and joined members (user id to display name). The
// creator is the first member that is not the bot.
func (s *Server) AddRoom(roomID string, state []Event, members map[string]string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	creator := s.UserID
	for _, u := range slices.Sorted(maps.Keys(members)) {
		if u != s.UserID {
			creator = u
			break
		}
	}
	r := &room{id: roomID, creator: creator, state: map[[2]string]*Event{}}
	s.rooms[roomID] = r
	s.append(r, "m.room.create", creator, map[string]any{"creator": creator}, new(""), 0)
	s.append(r, "m.room.join_rules", creator, map[string]any{"join_rule": "invite"}, new(""), 0)
	for _, u := range slices.Sorted(maps.Keys(members)) {
		s.member(r, u, "join", members[u], u)
	}
	for _, e := range state {
		sender := e.Sender
		if sender == "" {
			sender = creator
		}
		s.append(r, e.Type, sender, e.Content, e.StateKey, 0)
	}
}

// Invite makes the bot invited to the room by inviter.
func (s *Server) Invite(roomID, inviter string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.member(s.room(roomID), s.UserID, "invite", "", inviter)
}

// Post puts a message event into a room and returns its event id.
func (s *Server) Post(roomID, sender string, content map[string]any) string {
	return s.PostType(roomID, sender, "m.room.message", content, 0)
}

// PostType puts an event of any type, with the timestamp ts when it is not 0.
func (s *Server) PostType(roomID, sender, eventType string, content map[string]any, ts int64) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.append(s.room(roomID), eventType, sender, content, nil, ts).EventID
}

// PostID puts a message with this event id, for the ids of other room versions.
func (s *Server) PostID(roomID, sender, eventID string, content map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.append(s.room(roomID), "m.room.message", sender, content, nil, 0).EventID = eventID
}

// SetReceipt sets the bot's public read receipt, as of an earlier life.
func (s *Server) SetReceipt(roomID, eventID string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.setRead(roomID, "m.read", eventID)
}

// UploadedBytes counts the bytes of every upload that have arrived, also of a running or cut one.
func (s *Server) UploadedBytes() int64 {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.uploadedBytes
}

// PostRaw puts a message whose content is served exactly as given, for JSON that a Go map cannot
// hold, like a lone surrogate escape. The content must be valid JSON.
func (s *Server) PostRaw(roomID, sender, contentJSON string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.append(s.room(roomID), "m.room.message", sender, map[string]any{}, nil, 0)
	e.rawContent = json.RawMessage(contentJSON)
	return e.EventID
}

// PostWithTxn puts a message as if the bot's device had sent it with this transaction id.
func (s *Server) PostWithTxn(roomID, sender, txn string, content map[string]any) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	e := s.append(s.room(roomID), "m.room.message", sender, content, nil, 0)
	e.txn = txn
	return e.EventID
}

// Edit posts an m.replace of target with a new text.
func (s *Server) Edit(roomID, sender, target, body string) string {
	return s.Post(roomID, sender, map[string]any{
		"msgtype": "m.text", "body": "* " + body,
		"m.new_content": map[string]any{"msgtype": "m.text", "body": body},
		"m.relates_to":  map[string]any{"rel_type": "m.replace", "event_id": target},
	})
}

// Redact redacts target: it posts an m.room.redaction and blanks the target, as the server does
// when it serves the event afterwards.
func (s *Server) Redact(roomID, target, sender string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.room(roomID)
	red := s.append(r, "m.room.redaction", sender, map[string]any{"redacts": target}, nil, 0)
	for _, e := range r.timeline {
		if e.EventID == target {
			e.Content = map[string]any{}
			e.Unsigned = map[string]any{"redacted_because": clone(*red)}
		}
	}
	return red.EventID
}

// SetState sets a state event sent by the room's creator.
func (s *Server) SetState(roomID, eventType, stateKey string, content map[string]any) {
	s.mu.Lock()
	defer s.mu.Unlock()
	r := s.room(roomID)
	s.append(r, eventType, r.creator, content, &stateKey, 0)
}

// SetMember changes the membership of a user.
func (s *Server) SetMember(roomID, userID, membership, displayName string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.member(s.room(roomID), userID, membership, displayName, userID)
}

// Encrypt turns on encryption in a room.
func (s *Server) Encrypt(roomID string) {
	s.SetState(roomID, "m.room.encryption", "", map[string]any{"algorithm": "m.megolm.v1.aes-sha2"})
}

// LimitTimeline caps every following sync timeline at n events per room, over the filter's
// limit; 0 takes the filter's limit again.
func (s *Server) LimitTimeline(n int) { s.mu.Lock(); s.timelineLimit = n; s.mu.Unlock() }

// EmptyPageNext makes the next /messages answer an empty chunk that still has an end token, as
// Synapse does when a page holds only filtered out events.
func (s *Server) EmptyPageNext() { s.mu.Lock(); s.emptyPage = true; s.mu.Unlock() }

// EmptyNextBatchOnce makes the next /sync answer with an empty next_batch.
func (s *Server) EmptyNextBatchOnce() { s.mu.Lock(); s.emptyNext = true; s.mu.Unlock() }

// OmitContextStart makes /context answer without a start token.
func (s *Server) OmitContextStart(omit bool) { s.mu.Lock(); s.noContext = omit; s.mu.Unlock() }

// AddAlias points an alias at a room in the room directory.
func (s *Server) AddAlias(alias, roomID string) {
	s.mu.Lock()
	s.aliases[alias] = roomID
	s.mu.Unlock()
}

// RevokeToken makes every following call answer 401 M_UNKNOWN_TOKEN.
func (s *Server) RevokeToken() { s.mu.Lock(); s.tokenValid = false; s.mu.Unlock() }

// ForgetTxn forgets every transaction id, as Synapse does after 24 hours.
func (s *Server) ForgetTxn() { s.mu.Lock(); clear(s.txns); s.mu.Unlock() }

// FailNext answers the next call whose path contains path with an error. A retryAfter of a second
// or more is also sent as the Retry-After header. Failures queue.
func (s *Server) FailNext(path string, status int, retryAfter time.Duration) {
	s.mu.Lock()
	s.failures = append(s.failures, failure{path, status, retryAfter})
	s.mu.Unlock()
}

// DropNextResponse does the next call whose path contains path, then closes the connection
// without an answer: the caller cannot know whether it happened.
func (s *Server) DropNextResponse(path string) {
	s.mu.Lock()
	s.drops = append(s.drops, path)
	s.mu.Unlock()
}

// PutMedia stores a file that can be downloaded; it returns its mxc uri.
func (s *Server) PutMedia(server, mediaID string, data []byte) string {
	s.mu.Lock()
	s.media[server+"/"+mediaID] = data
	s.mu.Unlock()
	return "mxc://" + server + "/" + mediaID
}

// FailMedia answers every download of the media id with this status.
func (s *Server) FailMedia(mediaID string, status int) {
	s.mu.Lock()
	s.mediaFail[mediaID] = status
	s.mu.Unlock()
}

// SetUploadSize sets the size /media/config reports and above which an upload is refused; 0
// reports and refuses none.
func (s *Server) SetUploadSize(n int64) { s.mu.Lock(); s.uploadSize = n; s.mu.Unlock() }

// Read back what the bot did.

// Events returns every event of the room in order.
func (s *Server) Events(roomID string) []Event {
	s.mu.Lock()
	defer s.mu.Unlock()
	var out []Event
	for _, e := range s.room(roomID).timeline {
		out = append(out, clone(*e))
	}
	return out
}

// Sent returns what the bot sent into the room, one per transaction, in order.
func (s *Server) Sent(roomID string) []Sent {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.sent[roomID])
}

// Typing says whether the bot shows as typing in the room.
func (s *Server) Typing(roomID string) bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.typing[roomID]
}

// Receipts returns the event ids the bot sent read receipts for.
func (s *Server) Receipts(roomID string) []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.receipts[roomID])
}

// Created returns the body of every createRoom call, with the new room id as room_id.
func (s *Server) Created() []map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.created)
}

// Invites returns every invite the bot sent.
func (s *Server) Invites() []Invite { s.mu.Lock(); defer s.mu.Unlock(); return slices.Clone(s.invites) }

// AccountData returns the bot's account data of a type, nil without any.
func (s *Server) AccountData(eventType string) map[string]any {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.account[eventType]
}

// SetAccountData sets the bot's account data of a type.
func (s *Server) SetAccountData(eventType string, content map[string]any) {
	s.mu.Lock()
	s.account[eventType] = content
	s.mu.Unlock()
}

// Membership returns the membership of a user in a room, empty for none.
func (s *Server) Membership(roomID, userID string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	if e := s.room(roomID).state[[2]string{"m.room.member", userID}]; e != nil {
		m, _ := e.Content["membership"].(string)
		return m
	}
	return ""
}

// MediaDownloads returns the media ids that were asked for with a token.
func (s *Server) MediaDownloads() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.downloads)
}

// Uploads returns every upload.
func (s *Server) Uploads() []Upload { s.mu.Lock(); defer s.mu.Unlock(); return slices.Clone(s.uploads) }

// Filters returns the body of every filter that was created, in order; the id is the index.
func (s *Server) Filters() []string { s.mu.Lock(); defer s.mu.Unlock(); return slices.Clone(s.filters) }

// Requests returns every request that was made.
func (s *Server) Requests() []Request {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.requests)
}

// Internals. The caller holds mu.

func clone(e Event) Event {
	b, _ := json.Marshal(e)
	var c Event
	_ = json.Unmarshal(b, &c)
	c.pos, c.txn = e.pos, e.txn
	return c
}

func (s *Server) setRead(roomID, receiptType, eventID string) {
	if s.read[roomID] == nil {
		s.read[roomID] = map[string]receipt{}
	}
	s.readSeq++
	s.read[roomID][receiptType] = receipt{eventID, baseTS + s.readSeq}
}

func (s *Server) room(id string) *room {
	r := s.rooms[id]
	if r == nil {
		panic(fmt.Sprintf("fakesynapse: unknown room %q, add it with AddRoom", id))
	}
	return r
}

func (s *Server) append(r *room, eventType, sender string, content map[string]any, stateKey *string, ts int64) *Event {
	s.pos++
	if ts == 0 {
		ts = baseTS + int64(s.pos)
	}
	c := map[string]any{}
	if b, err := json.Marshal(content); err == nil {
		_ = json.Unmarshal(b, &c)
	}
	e := &Event{
		EventID: fmt.Sprintf("$%d:%s", s.pos, s.serverName()), Type: eventType, Sender: sender, Content: c,
		TS: ts, RoomID: r.id, StateKey: stateKey, Unsigned: map[string]any{}, pos: s.pos,
	}
	if stateKey != nil {
		key := [2]string{eventType, *stateKey}
		if prev := r.state[key]; prev != nil {
			e.Unsigned["prev_content"] = prev.Content
			e.Unsigned["replaces_state"] = prev.EventID
		}
		r.state[key] = e
	}
	r.timeline = append(r.timeline, e)
	close(s.changed)
	s.changed = make(chan struct{})
	return e
}

func (s *Server) member(r *room, userID, membership, displayName, sender string) {
	c := map[string]any{"membership": membership}
	if displayName != "" {
		c["displayname"] = displayName
	}
	s.append(r, "m.room.member", sender, c, &userID, 0)
}

func (s *Server) membership(r *room) (int, string) {
	if e := r.state[[2]string{"m.room.member", s.UserID}]; e != nil {
		m, _ := e.Content["membership"].(string)
		return e.pos, m
	}
	return 0, ""
}

// client serializes an event as the bot's own device sees it.
func (s *Server) client(e *Event, withRoomID bool) map[string]any {
	b, _ := json.Marshal(e)
	var m map[string]any
	_ = json.Unmarshal(b, &m)
	if !withRoomID {
		delete(m, "room_id")
	}
	if e.rawContent != nil {
		m["content"] = e.rawContent
	}
	if e.txn != "" {
		u, _ := m["unsigned"].(map[string]any)
		if u == nil {
			u = map[string]any{}
		}
		u["transaction_id"] = e.txn
		m["unsigned"] = u
	}
	return m
}

// HTTP.

type recorder struct {
	status int
	header http.Header
	body   bytes.Buffer
}

func (r *recorder) Header() http.Header         { return r.header }
func (r *recorder) WriteHeader(status int)      { r.status = status }
func (r *recorder) Write(b []byte) (int, error) { return r.body.Write(b) }

func (s *Server) serve(w http.ResponseWriter, req *http.Request) {
	var body []byte
	if req.URL.Path != uploadPath { // an upload is read as it arrives
		body, _ = io.ReadAll(req.Body)
		req.Body = io.NopCloser(bytes.NewReader(body))
	}
	segments := strings.Split(req.URL.EscapedPath(), "/")
	for i, seg := range segments {
		if u, err := url.PathUnescape(seg); err == nil {
			segments[i] = u
		}
	}
	s.mu.Lock()
	s.requests = append(s.requests, Request{req.Method, req.URL.Path, req.URL.RawQuery, body})
	var fail *failure
	for i, f := range s.failures {
		if strings.Contains(req.URL.Path, f.path) {
			fail = &f
			s.failures = slices.Delete(s.failures, i, i+1)
			break
		}
	}
	drop := false
	for i, d := range s.drops {
		if strings.Contains(req.URL.Path, d) {
			drop = true
			s.drops = slices.Delete(s.drops, i, i+1)
			break
		}
	}
	s.mu.Unlock()
	rec := &recorder{status: 200, header: http.Header{}}
	if fail != nil {
		s.failed(rec, *fail)
	} else {
		s.dispatch(rec, req, segments, body)
	}
	if drop {
		if conn, _, err := http.NewResponseController(w).Hijack(); err == nil {
			_ = conn.Close()
		}
		return
	}
	maps.Copy(w.Header(), rec.header)
	w.WriteHeader(rec.status)
	_, _ = w.Write(rec.body.Bytes())
}

func (s *Server) failed(w http.ResponseWriter, f failure) {
	code := map[int]string{400: "M_UNKNOWN", 401: "M_UNKNOWN_TOKEN", 403: "M_FORBIDDEN", 404: "M_NOT_FOUND", 429: "M_LIMIT_EXCEEDED"}[f.status]
	if code == "" {
		code = "M_UNKNOWN"
	}
	extra := map[string]any{}
	if f.retryAfter > 0 {
		extra["retry_after_ms"] = f.retryAfter.Milliseconds()
		if f.retryAfter >= time.Second {
			w.Header().Set("Retry-After", strconv.Itoa(int((f.retryAfter+time.Second-1)/time.Second)))
		}
	}
	matrixError(w, f.status, code, fmt.Sprintf("Injected failure %d", f.status), extra)
}

func matrixError(w http.ResponseWriter, status int, code, message string, extra map[string]any) {
	body := map[string]any{"errcode": code, "error": message}
	maps.Copy(body, extra)
	writeJSON(w, status, body)
}

func writeJSON(w http.ResponseWriter, status int, v any) {
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(v)
}

// match reports whether the segments equal the pattern; a "*" matches any one segment and its
// value is returned.
func match(segments []string, pattern ...string) ([]string, bool) {
	if len(segments) != len(pattern) {
		return nil, false
	}
	var args []string
	for i, p := range pattern {
		if p == "*" {
			args = append(args, segments[i])
		} else if p != segments[i] {
			return nil, false
		}
	}
	return args, true
}

func (s *Server) checkToken(w http.ResponseWriter, req *http.Request) bool {
	h := req.Header.Get("Authorization")
	token, ok := strings.CutPrefix(h, "Bearer ")
	if !ok || token == "" {
		matrixError(w, 401, "M_MISSING_TOKEN", "Missing access token", nil)
		return false
	}
	s.mu.Lock()
	valid := s.tokenValid && token == s.Token
	s.mu.Unlock()
	if !valid {
		matrixError(w, 401, "M_UNKNOWN_TOKEN", "Unrecognised access token", map[string]any{"soft_logout": false})
		return false
	}
	return true
}

func (s *Server) dispatch(w http.ResponseWriter, req *http.Request, seg []string, body []byte) {
	// seg[0] is empty: the path starts with a slash.
	if len(seg) < 3 || seg[0] != "" || seg[1] != "_matrix" {
		matrixError(w, 404, "M_UNRECOGNIZED", "Unrecognized request", nil)
		return
	}
	if seg[2] == "media" { // the old, unauthenticated media paths
		if len(seg) >= 5 && seg[3] == "v3" && seg[4] == "upload" && req.Method == http.MethodPost {
			if s.checkToken(w, req) {
				s.upload(w, req)
			}
			return
		}
		matrixError(w, 404, "M_NOT_FOUND", "Not found", nil)
		return
	}
	if seg[2] != "client" || len(seg) < 5 {
		matrixError(w, 404, "M_UNRECOGNIZED", "Unrecognized request", nil)
		return
	}
	version, rest := seg[3], seg[4:]
	if !s.checkToken(w, req) {
		return
	}
	s.mu.Lock()
	locked := true
	unlock := func() {
		if locked {
			s.mu.Unlock()
			locked = false
		}
	}
	defer unlock()
	q := req.URL.Query()
	if version == "v1" {
		if a, ok := match(rest, "media", "download", "*", "*"); ok && req.Method == http.MethodGet {
			s.download(w, a[0], a[1])
			return
		}
		if _, ok := match(rest, "media", "config"); ok && req.Method == http.MethodGet {
			if s.uploadSize == 0 {
				writeJSON(w, 200, map[string]any{})
			} else {
				writeJSON(w, 200, map[string]any{"m.upload.size": s.uploadSize})
			}
			return
		}
	}
	if version != "v3" {
		matrixError(w, 404, "M_UNRECOGNIZED", "Unrecognized request", nil)
		return
	}
	switch {
	case req.Method == http.MethodGet && len(rest) == 2 && rest[0] == "account" && rest[1] == "whoami":
		writeJSON(w, 200, map[string]any{"user_id": s.UserID, "device_id": s.DeviceID})
	case req.Method == http.MethodGet && len(rest) == 1 && rest[0] == "sync":
		unlock()
		s.sync(w, req)
	case req.Method == http.MethodPost && matches(rest, "user", "*", "filter"):
		if rest[1] != s.UserID {
			matrixError(w, 403, "M_FORBIDDEN", "Can only create filters for your own user", nil)
			return
		}
		if !json.Valid(body) {
			matrixError(w, 400, "M_NOT_JSON", "Content not JSON", nil)
			return
		}
		s.filters = append(s.filters, string(body))
		writeJSON(w, 200, map[string]any{"filter_id": strconv.Itoa(len(s.filters) - 1)})
	case req.Method == http.MethodGet && matches(rest, "user", "*", "filter", "*"):
		i, err := strconv.Atoi(rest[3])
		if rest[1] != s.UserID || err != nil || i < 0 || i >= len(s.filters) {
			matrixError(w, 404, "M_NOT_FOUND", "No row found", nil)
			return
		}
		w.Header().Set("Content-Type", "application/json")
		_, _ = w.Write([]byte(s.filters[i]))
	case req.Method == http.MethodPost && matches(rest, "join", "*"):
		s.join(w, rest[1])
	case req.Method == http.MethodGet && matches(rest, "rooms", "*", "state"):
		if r := s.joined(w, rest[1]); r != nil {
			var out []map[string]any
			for _, e := range sortedState(r) {
				out = append(out, s.client(e, true))
			}
			writeJSON(w, 200, out)
		}
	case req.Method == http.MethodGet && matches(rest, "rooms", "*", "joined_members"):
		if r := s.joined(w, rest[1]); r != nil {
			joined := map[string]any{}
			for k, e := range r.state {
				if k[0] == "m.room.member" && e.Content["membership"] == "join" {
					joined[k[1]] = map[string]any{"display_name": e.Content["displayname"], "avatar_url": nil}
				}
			}
			writeJSON(w, 200, map[string]any{"joined": joined})
		}
	case req.Method == http.MethodGet && matches(rest, "rooms", "*", "messages"):
		s.messages(w, rest[1], q)
	case req.Method == http.MethodGet && matches(rest, "rooms", "*", "event", "*"):
		s.event(w, rest[1], rest[3])
	case req.Method == http.MethodGet && matches(rest, "rooms", "*", "context", "*"):
		s.context(w, rest[1], rest[3])
	case req.Method == http.MethodPut && matches(rest, "rooms", "*", "send", "*", "*"):
		s.send(w, rest[1], rest[3], rest[4], body)
	case req.Method == http.MethodPut && matches(rest, "rooms", "*", "typing", "*"):
		r := s.joined(w, rest[1])
		var b struct {
			Typing *bool `json:"typing"`
		}
		if r == nil {
			return
		}
		if rest[3] != s.UserID {
			matrixError(w, 403, "M_FORBIDDEN", "Cannot set another user's typing state", nil)
			return
		}
		if json.Unmarshal(body, &b) != nil || b.Typing == nil {
			matrixError(w, 400, "M_BAD_JSON", "Missing typing key", nil)
			return
		}
		s.typing[rest[1]] = *b.Typing
		writeJSON(w, 200, map[string]any{})
	case req.Method == http.MethodPost && matches(rest, "rooms", "*", "receipt", "*", "*"):
		if s.joined(w, rest[1]) != nil {
			s.receipts[rest[1]] = append(s.receipts[rest[1]], rest[4])
			s.setRead(rest[1], rest[3], rest[4])
			writeJSON(w, 200, map[string]any{})
		}
	case req.Method == http.MethodGet && matches(rest, "directory", "room", "*"):
		if id, ok := s.aliases[rest[2]]; ok {
			writeJSON(w, 200, map[string]any{"room_id": id, "servers": []string{s.serverName()}})
		} else {
			matrixError(w, 404, "M_NOT_FOUND", "Room alias "+rest[2]+" not found", nil)
		}
	case req.Method == http.MethodPost && matches(rest, "createRoom"):
		s.createRoom(w, body)
	case req.Method == http.MethodPost && matches(rest, "rooms", "*", "invite"):
		r := s.joined(w, rest[1])
		var b struct {
			UserID string `json:"user_id"`
		}
		if r == nil {
			return
		}
		if json.Unmarshal(body, &b) != nil || b.UserID == "" {
			matrixError(w, 400, "M_BAD_JSON", "Missing user_id", nil)
			return
		}
		s.member(r, b.UserID, "invite", "", s.UserID)
		s.invites = append(s.invites, Invite{rest[1], b.UserID})
		writeJSON(w, 200, map[string]any{})
	case matches(rest, "user", "*", "account_data", "*") && (req.Method == http.MethodGet || req.Method == http.MethodPut):
		if rest[1] != s.UserID {
			matrixError(w, 403, "M_FORBIDDEN", "Cannot access another user's account data", nil)
			return
		}
		if req.Method == http.MethodGet {
			if c, ok := s.account[rest[3]]; ok {
				writeJSON(w, 200, c)
			} else {
				matrixError(w, 404, "M_NOT_FOUND", "Account data not found", nil)
			}
			return
		}
		var c map[string]any
		if json.Unmarshal(body, &c) != nil {
			matrixError(w, 400, "M_NOT_JSON", "Content not JSON", nil)
			return
		}
		s.account[rest[3]] = c
		writeJSON(w, 200, map[string]any{})
	default:
		matrixError(w, 404, "M_UNRECOGNIZED", "Unrecognized request", nil)
	}
}

func matches(segments []string, pattern ...string) bool {
	_, ok := match(segments, pattern...)
	return ok
}

func sortedState(r *room) []*Event {
	out := slices.Collect(maps.Values(r.state))
	slices.SortFunc(out, func(a, b *Event) int { return a.pos - b.pos })
	return out
}

func (s *Server) joined(w http.ResponseWriter, roomID string) *room {
	r := s.rooms[roomID]
	if r == nil {
		matrixError(w, 404, "M_NOT_FOUND", "Unknown room", nil)
		return nil
	}
	if _, m := s.membership(r); m != "join" {
		matrixError(w, 403, "M_FORBIDDEN", fmt.Sprintf("User %s not in room %s", s.UserID, roomID), nil)
		return nil
	}
	return r
}

func (s *Server) join(w http.ResponseWriter, roomID string) {
	r := s.rooms[roomID]
	if r == nil {
		matrixError(w, 404, "M_NOT_FOUND", "No known servers", nil)
		return
	}
	_, m := s.membership(r)
	switch {
	case m == "join":
	case m == "ban":
		matrixError(w, 403, "M_FORBIDDEN", "You are banned from this room", nil)
		return
	case m != "invite" && r.state[[2]string{"m.room.join_rules", ""}].Content["join_rule"] != "public":
		matrixError(w, 403, "M_FORBIDDEN", "You are not invited to this room.", nil)
		return
	default:
		s.member(r, s.UserID, "join", "", s.UserID)
	}
	writeJSON(w, 200, map[string]any{"room_id": roomID})
}

func (s *Server) send(w http.ResponseWriter, roomID, eventType, txn string, body []byte) {
	r := s.joined(w, roomID)
	if r == nil {
		return
	}
	key := [3]string{s.DeviceID, roomID, txn}
	if id, ok := s.txns[key]; ok {
		writeJSON(w, 200, map[string]any{"event_id": id})
		return
	}
	var content map[string]any
	if json.Unmarshal(body, &content) != nil {
		matrixError(w, 400, "M_NOT_JSON", "Content not JSON", nil)
		return
	}
	e := s.append(r, eventType, s.UserID, content, nil, 0)
	e.txn = txn
	s.txns[key] = e.EventID
	s.sent[roomID] = append(s.sent[roomID], Sent{EventID: e.EventID, EventType: eventType, TxnID: txn, Content: clone(*e).Content})
	writeJSON(w, 200, map[string]any{"event_id": e.EventID})
}

func (s *Server) createRoom(w http.ResponseWriter, body []byte) {
	var b map[string]any
	if json.Unmarshal(body, &b) != nil {
		matrixError(w, 400, "M_NOT_JSON", "Content not JSON", nil)
		return
	}
	id := fmt.Sprintf("!new%d:%s", len(s.created)+1, s.serverName())
	r := &room{id: id, creator: s.UserID, state: map[[2]string]*Event{}}
	s.rooms[id] = r
	s.append(r, "m.room.create", s.UserID, map[string]any{"creator": s.UserID}, new(""), 0)
	s.member(r, s.UserID, "join", "", s.UserID)
	s.append(r, "m.room.join_rules", s.UserID, map[string]any{"join_rule": "invite"}, new(""), 0)
	if invite, ok := b["invite"].([]any); ok {
		for _, u := range invite {
			if user, ok := u.(string); ok {
				s.member(r, user, "invite", "", s.UserID)
			}
		}
	}
	b["room_id"] = id
	s.created = append(s.created, b)
	writeJSON(w, 200, map[string]any{"room_id": id})
}

func position(token string) (int, bool) {
	if len(token) > 1 && (token[0] == 's' || token[0] == 't') {
		n, err := strconv.Atoi(token[1:])
		return n, err == nil && n >= 0
	}
	return 0, false
}

func wanted(e *Event, types []string) bool {
	if types == nil {
		return true
	}
	for _, t := range types {
		if ok, _ := path.Match(t, e.Type); ok {
			return true
		}
	}
	return false
}

func newest(events []*Event, limit int) ([]*Event, bool) {
	if limit <= 0 || len(events) <= limit {
		return events, false
	}
	return events[len(events)-limit:], true
}

func (s *Server) messages(w http.ResponseWriter, roomID string, q url.Values) {
	r := s.joined(w, roomID)
	if r == nil {
		return
	}
	dir := q.Get("dir")
	if dir == "" {
		dir = "b"
	}
	if dir != "b" && dir != "f" {
		matrixError(w, 400, "M_INVALID_PARAM", "Unknown dir", nil)
		return
	}
	limit := 10
	if l := q.Get("limit"); l != "" {
		n, err := strconv.Atoi(l)
		if err != nil || n < 0 {
			matrixError(w, 400, "M_INVALID_PARAM", "Invalid limit", nil)
			return
		}
		limit = n
	}
	back := dir == "b"
	at := s.pos
	if !back {
		at = 0
	}
	from := q.Get("from")
	if from != "" {
		n, ok := position(from)
		if !ok {
			matrixError(w, 400, "M_INVALID_PARAM", "Invalid from token", nil)
			return
		}
		at = n
	}
	var types []string
	if f := q.Get("filter"); f != "" {
		var def struct {
			Types []string `json:"types"`
		}
		if json.Unmarshal([]byte(f), &def) != nil {
			matrixError(w, 400, "M_NOT_JSON", "Filter is not JSON", nil)
			return
		}
		types = def.Types
	}
	var candidates []*Event
	for i := range r.timeline {
		e := r.timeline[i]
		if back {
			e = r.timeline[len(r.timeline)-1-i]
			if e.pos > at {
				continue
			}
		} else if e.pos <= at {
			continue
		}
		if wanted(e, types) {
			candidates = append(candidates, e)
		}
	}
	start := from
	if start == "" {
		start = "t" + strconv.Itoa(at)
	}
	if s.emptyPage {
		s.emptyPage = false
		writeJSON(w, 200, map[string]any{"start": start, "chunk": []any{}, "end": "t" + strconv.Itoa(at)})
		return
	}
	chunk := candidates[:min(limit, len(candidates))]
	out := []map[string]any{}
	for _, e := range chunk {
		out = append(out, s.client(e, true))
	}
	resp := map[string]any{"start": start, "chunk": out}
	if len(candidates) > len(chunk) && len(chunk) > 0 {
		last := chunk[len(chunk)-1].pos
		if back {
			last--
		}
		resp["end"] = "t" + strconv.Itoa(last)
	}
	writeJSON(w, 200, resp)
}

func (s *Server) find(r *room, eventID string) *Event {
	if i := slices.IndexFunc(r.timeline, func(e *Event) bool { return e.EventID == eventID }); i >= 0 {
		return r.timeline[i]
	}
	return nil
}

func (s *Server) event(w http.ResponseWriter, roomID, eventID string) {
	r := s.joined(w, roomID)
	if r == nil {
		return
	}
	if e := s.find(r, eventID); e != nil {
		writeJSON(w, 200, s.client(e, true))
		return
	}
	matrixError(w, 404, "M_NOT_FOUND", "Event not found", nil)
}

func (s *Server) context(w http.ResponseWriter, roomID, eventID string) {
	r := s.joined(w, roomID)
	if r == nil {
		return
	}
	if e := s.find(r, eventID); e != nil {
		resp := map[string]any{"end": "t" + strconv.Itoa(e.pos), "event": s.client(e, true),
			"events_before": []any{}, "events_after": []any{}, "state": []any{}}
		if !s.noContext {
			resp["start"] = "t" + strconv.Itoa(e.pos-1)
		}
		writeJSON(w, 200, resp)
		return
	}
	matrixError(w, 404, "M_NOT_FOUND", "Event not found", nil)
}

func (s *Server) download(w http.ResponseWriter, server, mediaID string) {
	s.downloads = append(s.downloads, mediaID)
	if st, ok := s.mediaFail[mediaID]; ok {
		matrixError(w, st, "M_UNKNOWN", "Injected failure", nil)
		return
	}
	data, ok := s.media[server+"/"+mediaID]
	if !ok {
		matrixError(w, 404, "M_NOT_FOUND", "Not found", nil)
		return
	}
	w.Header().Set("Content-Type", "application/octet-stream")
	w.Header().Set("Content-Length", strconv.Itoa(len(data)))
	_, _ = w.Write(data)
}

func (s *Server) upload(w http.ResponseWriter, req *http.Request) {
	s.mu.Lock()
	limit := s.uploadSize
	s.mu.Unlock()
	if limit > 0 && req.ContentLength > limit {
		_, _ = io.Copy(io.Discard, req.Body)
		matrixError(w, 413, "M_TOO_LARGE", "Upload request body is too large", nil)
		return
	}
	var data []byte
	chunk := make([]byte, 32<<10)
	for {
		n, err := req.Body.Read(chunk)
		data = append(data, chunk[:n]...)
		s.mu.Lock()
		s.uploadedBytes += int64(n)
		s.mu.Unlock()
		if err == io.EOF {
			break
		}
		if err != nil {
			matrixError(w, 400, "M_UNKNOWN", "Upload was cut", nil)
			return
		}
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	s.uploads = append(s.uploads, Upload{req.URL.Query().Get("filename"), req.Header.Get("Content-Type"), data})
	writeJSON(w, 200, map[string]any{"content_uri": fmt.Sprintf("mxc://%s/up%d", s.serverName(), len(s.uploads))})
}

// filterDef is the part of a sync filter the server honours.
type filterDef struct {
	Room struct {
		Timeline struct {
			Types []string `json:"types"`
			Limit int      `json:"limit"`
		} `json:"timeline"`
		State struct {
			Types []string `json:"types"`
		} `json:"state"`
		Ephemeral struct {
			Types []string `json:"types"`
		} `json:"ephemeral"`
	} `json:"room"`
}

func (s *Server) sync(w http.ResponseWriter, req *http.Request) {
	q := req.URL.Query()
	since, hasSince := 0, false
	if t := q.Get("since"); t != "" {
		n, ok := position(t)
		if !ok || t[0] != 's' {
			matrixError(w, 400, "M_INVALID_PARAM", "Invalid since token", nil)
			return
		}
		since, hasSince = n, true
	}
	timeout, err := strconv.Atoi(cmpOr(q.Get("timeout"), "0"))
	if err != nil {
		matrixError(w, 400, "M_INVALID_PARAM", "Invalid timeout", nil)
		return
	}
	fullState := q.Get("full_state") == "true"
	var def filterDef
	if f := q.Get("filter"); f != "" {
		raw := f
		if !strings.HasPrefix(f, "{") {
			s.mu.Lock()
			i, err := strconv.Atoi(f)
			if err != nil || i < 0 || i >= len(s.filters) {
				s.mu.Unlock()
				matrixError(w, 404, "M_NOT_FOUND", "No such filter", nil)
				return
			}
			raw = s.filters[i]
			s.mu.Unlock()
		}
		_ = json.Unmarshal([]byte(raw), &def)
	}
	deadline := time.Now().Add(time.Duration(timeout) * time.Millisecond)
	for {
		s.mu.Lock()
		rooms := s.syncRooms(since, hasSince, fullState, def)
		changed, pos := s.changed, s.pos
		s.mu.Unlock()
		empty := len(rooms["join"].(map[string]any)) == 0 && len(rooms["invite"].(map[string]any)) == 0 && len(rooms["leave"].(map[string]any)) == 0
		if !empty || !hasSince || fullState || time.Now().After(deadline) {
			next := "s" + strconv.Itoa(pos)
			s.mu.Lock()
			if s.emptyNext {
				s.emptyNext, next = false, ""
			}
			s.mu.Unlock()
			writeJSON(w, 200, map[string]any{"next_batch": next, "rooms": rooms})
			return
		}
		select {
		case <-changed:
		case <-time.After(time.Until(deadline)):
		case <-req.Context().Done():
			return
		}
	}
}

func cmpOr(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

func (s *Server) syncRooms(since int, hasSince, fullState bool, def filterDef) map[string]any {
	invite, join, leave := map[string]any{}, map[string]any{}, map[string]any{}
	limit := def.Room.Timeline.Limit
	if s.timelineLimit > 0 {
		limit = s.timelineLimit
	}
	for _, id := range slices.Sorted(maps.Keys(s.rooms)) {
		r := s.rooms[id]
		memberPos, m := s.membership(r)
		if m == "" {
			continue
		}
		changed := !hasSince || memberPos > since
		switch {
		case m == "invite" && changed:
			var stripped []map[string]any
			for _, e := range sortedState(r) {
				if strippedType(e, s.UserID) {
					stripped = append(stripped, map[string]any{"type": e.Type, "state_key": *e.StateKey, "sender": e.Sender, "content": e.Content})
				}
			}
			invite[id] = map[string]any{"invite_state": map[string]any{"events": stripped}}
		case m == "join":
			var tl []*Event
			for _, e := range r.timeline {
				if (!hasSince || e.pos > since) && wanted(e, def.Room.Timeline.Types) {
					tl = append(tl, e)
				}
			}
			tl, limited := newest(tl, limit)
			var state []*Event
			for _, e := range sortedState(r) {
				if !wanted(e, def.Room.State.Types) {
					continue
				}
				switch {
				case fullState || changed:
					state = append(state, e)
				case limited:
					before := s.pos + 1
					if len(tl) > 0 {
						before = tl[0].pos
					}
					if e.pos > since && e.pos < before {
						state = append(state, e)
					}
				}
			}
			if len(tl) > 0 || len(state) > 0 {
				body := s.roomBody(state, tl, limited)
				if !hasSince {
					body["ephemeral"] = map[string]any{"events": s.receiptEvents(id, def.Room.Ephemeral.Types)}
				}
				join[id] = body
			}
		case (m == "leave" || m == "ban") && hasSince && changed:
			var tl []*Event
			for _, e := range r.timeline {
				if e.pos > since && e.pos <= memberPos && wanted(e, def.Room.Timeline.Types) {
					tl = append(tl, e)
				}
			}
			tl, limited := newest(tl, limit)
			leave[id] = s.roomBody(nil, tl, limited)
		}
	}
	return map[string]any{"invite": invite, "join": join, "leave": leave}
}

func (s *Server) receiptEvents(roomID string, types []string) []map[string]any {
	out := []map[string]any{}
	if len(s.read[roomID]) == 0 || !wanted(&Event{Type: "m.receipt"}, types) {
		return out
	}
	content := map[string]map[string]any{}
	for receiptType, r := range s.read[roomID] {
		if content[r.eventID] == nil {
			content[r.eventID] = map[string]any{}
		}
		content[r.eventID][receiptType] = map[string]any{s.UserID: map[string]any{"ts": r.ts}}
	}
	return append(out, map[string]any{"type": "m.receipt", "content": content})
}

func strippedType(e *Event, bot string) bool {
	switch e.Type {
	case "m.room.create", "m.room.name", "m.room.avatar", "m.room.topic", "m.room.join_rules", "m.room.canonical_alias", "m.room.encryption":
		return true
	case "m.room.member":
		return *e.StateKey == bot
	}
	return false
}

func (s *Server) roomBody(state, timeline []*Event, limited bool) map[string]any {
	st, tl := []map[string]any{}, []map[string]any{}
	for _, e := range state {
		st = append(st, s.client(e, false))
	}
	for _, e := range timeline {
		tl = append(tl, s.client(e, false))
	}
	block := map[string]any{"events": tl, "limited": limited}
	if len(timeline) > 0 {
		block["prev_batch"] = "t" + strconv.Itoa(timeline[0].pos-1)
	}
	return map[string]any{"state": map[string]any{"events": st}, "timeline": block}
}

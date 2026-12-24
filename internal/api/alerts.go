package api

import (
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"net/http"
	"net/url"
	"regexp"
	"strconv"
	"strings"
	"time"
	"unicode"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	maxAlertText = 200
	maxAlertLink = 500
)

var keyPattern = regexp.MustCompile(`^[A-Za-z0-9._:-]{8,128}$`)

type alertBodyJSON struct {
	Text string `json:"text"`
	Link string `json:"link"`
}

func badAlert(why string) *apiError { return fail(http.StatusBadRequest, "bad_request", why) }

// plainLine tells whether the text is one line of ordinary characters, with no link in it.
func plainLine(s string) bool {
	if s == "" || utf8.RuneCountInString(s) > maxAlertText || !utf8.ValidString(s) {
		return false
	}
	for _, r := range s {
		if unicode.IsControl(r) || unicode.Is(unicode.Cf, r) || unicode.Is(unicode.Zl, r) || unicode.Is(unicode.Zp, r) || r == '\\' {
			return false
		}
	}
	low := strings.ToLower(s)
	for _, bad := range []string{"://", "www.", "mailto:", "matrix.to", "matrix:"} {
		if strings.Contains(low, bad) {
			return false
		}
	}
	return true
}

func (s *Server) linkOK(link string) bool {
	prefix := s.d.Config.AlertLinkPrefix
	if link == "" || len(link) > maxAlertLink || !strings.HasPrefix(link, prefix) {
		return false
	}
	for _, r := range link {
		if r <= ' ' || r == 0x7f || r == '\\' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return false
		}
	}
	u, err := url.Parse(link)
	p, perr := url.Parse(prefix)
	if err != nil || perr != nil || u.Scheme != p.Scheme || u.Host != p.Host || u.User != nil {
		return false
	}
	// The path must stay under the prefix: no dot segments, also encoded, and no encoded slash.
	for _, seg := range strings.Split(u.EscapedPath(), "/") {
		d, err := url.PathUnescape(seg)
		if err != nil || d == "." || d == ".." || strings.ContainsAny(d, "/\\") || strings.Contains(strings.ToLower(seg), "%2f") {
			return false
		}
	}
	return true
}

func (s *Server) alert(rq *req) error {
	h := rq.r.Header
	if len(h.Values("X-Actor-Token")) > 0 || len(h.Values("X-Actor-Started-By")) > 0 {
		return fail(http.StatusBadRequest, "actor_not_wanted", "Alerts come from the caller; no actor header is sent.")
	}
	keys := h.Values("Idempotency-Key")
	if len(keys) != 1 || !keyPattern.MatchString(keys[0]) {
		return badAlert("Idempotency-Key is 8 to 128 of letters, digits and . _ : -")
	}
	key := keys[0]
	var body alertBodyJSON
	if err := readJSON(rq.r, &body, false); err != nil {
		return err
	}
	if !plainLine(body.Text) {
		return badAlert("text is one plain line of 1 to 200 characters, with no link.")
	}
	if !s.linkOK(body.Link) {
		return badAlert("link must start with the configured prefix and hold no spaces.")
	}
	sum := sha256.Sum256([]byte(store.AlertBody(body.Text, body.Link)))
	digest := hex.EncodeToString(sum[:])

	tx, err := s.d.Pool.Begin(rq.ctx)
	if err != nil {
		return writeFailure(err)
	}
	defer func() { _ = tx.Rollback(rq.ctx) }()
	if err := store.LockRoom(rq.ctx, tx, "api-alerts"); err != nil {
		return writeFailure(err)
	}
	done := func(a store.Alert) error {
		s.log.Info("api action", "action", "alert", "id", a.ID, "state", a.State)
		writeJSON(rq.w, http.StatusOK, map[string]any{"id": a.ID, "state": a.State, "createdAt": a.CreatedAt})
		return nil
	}
	if old, err := store.AlertByKey(rq.ctx, tx, key); err != nil {
		return writeFailure(err)
	} else if old != nil {
		if old.Digest != digest {
			return fail(http.StatusConflict, "key_reused", "That key was used for another alert.")
		}
		return done(*old)
	}
	snap, err := s.d.Settings.Current(rq.ctx)
	if err != nil {
		return writeFailure(err)
	}
	owner := snap.Connector().OwnerRoom
	if owner == "" {
		return fail(http.StatusUnprocessableEntity, "owner_room_unset", "No owner room is set, so there is nobody to alert.")
	}
	room, err := store.RoomByID(rq.ctx, tx, owner)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return writeFailure(err)
	}
	if err != nil || room.Membership != "join" || room.Encrypted {
		return fail(http.StatusUnprocessableEntity, "owner_room_unusable", "The owner room is unknown, not joined, or encrypted.")
	}
	now := time.Now()
	since := now.Add(-time.Hour)
	n, err := store.CountAlertsSince(rq.ctx, tx, since)
	if err != nil {
		return writeFailure(err)
	}
	if n >= s.d.Config.AlertsPerHour {
		e := fail(http.StatusTooManyRequests, "rate_limited", "Too many alerts in the last hour.")
		e.retryAfter = strconv.Itoa(retryAfter(rq, tx, since, now))
		return e
	}
	a, err := store.AddAlert(rq.ctx, tx, store.NewAlert{Key: key, Digest: digest, Link: body.Link, Room: owner, Text: body.Text})
	if err != nil {
		return writeFailure(err)
	}
	if err := tx.Commit(rq.ctx); err != nil {
		return writeFailure(err)
	}
	return done(a)
}

// retryAfter is the seconds until the oldest alert of the hour leaves it.
func retryAfter(rq *req, tx pgx.Tx, since, now time.Time) int {
	var oldest time.Time
	if err := tx.QueryRow(rq.ctx, "SELECT min(created_at) FROM alerts WHERE created_at > $1", since).Scan(&oldest); err != nil {
		return 60
	}
	return max(1, int(oldest.Add(time.Hour).Sub(now).Seconds())+1)
}

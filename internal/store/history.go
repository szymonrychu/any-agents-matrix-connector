package store

import (
	"context"
	"errors"
	"fmt"
	"regexp"
	"strconv"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
)

// The three sources of a room's feed, each with its own letter in an id: inbound rows (m<n>),
// sends of kind message (s<n>), and posts of the connector that belong to no send (o<n>).
const (
	FeedInbound  = "m"
	FeedSend     = "s"
	FeedOutbound = "o"
)

var feedRef = regexp.MustCompile(`\A([mso])([1-9][0-9]*)\z`)

// ParseRef reads a feed id (m<n>, s<n> or o<n>: ASCII digits, no leading zero, n a positive
// int64) into its letter and number.
func ParseRef(ref string) (kind string, id int64, ok bool) {
	m := feedRef.FindStringSubmatch(ref)
	if m == nil {
		return "", 0, false
	}
	n, err := strconv.ParseInt(m[2], 10, 64)
	if err != nil {
		return "", 0, false
	}
	return m[1], n, true
}

// The reasons of an inbound row that agents never see: the text, the attachment and the sender
// are withheld from every read. They are the refusals of the policy, spelled here because store
// cannot import it (a test in history keeps the two equal).
var WithheldReasons = []string{"not_allowed", "room_encrypted", "room_infrastructure", "unsupported_content"}

// Withheld is the kind of withholding for an inbound row with this reason: denied, encrypted,
// infrastructure or unsupported, empty when the row is shown.
func Withheld(reason string) string {
	switch {
	case reason == "not_allowed", strings.HasPrefix(reason, "denied:"):
		return "denied"
	case reason == "room_encrypted":
		return "encrypted"
	case reason == "room_infrastructure":
		return "infrastructure"
	case reason == "unsupported_content":
		return "unsupported"
	}
	return ""
}

// FeedCursor is a position in the feed: ordered by time, then letter, then id.
type FeedCursor struct {
	At   time.Time
	Kind string
	ID   int64
}

// FeedRow is one item of the feed. Sender and SenderName are set for inbound rows only. The
// media address is never read.
type FeedRow struct {
	Kind       string
	ID         int64
	At         time.Time
	Sender     *string
	SenderName *string
	Body       *string
	Status     string
	Reason     *string
	ReplyTo    *string // m<n>, s<n> or o<n>; "unknown" when the target is not stored; nil without one
	Edited     bool
	Redacted   bool
	MediaKind  *string
	MediaMime  *string
	MediaSize  *int64
	MediaName  *string
	Files      int
}

const (
	inboundAt = "COALESCE(i.origin_ts, i.received_at)"

	replyTarget = `CASE WHEN %[1]s IS NULL THEN NULL ELSE COALESCE(
		(SELECT 'm' || ri.id FROM inbound ri WHERE ri.room_id = %[2]s AND ri.event_id = %[1]s),
		(SELECT CASE WHEN ro.send_id IS NULL THEN 'o' || ro.id ELSE 's' || ro.send_id END
		   FROM outbound ro WHERE ro.room_id = %[2]s AND ro.event_id = %[1]s ORDER BY ro.id LIMIT 1),
		'unknown') END`
)

var (
	feedInbound = `
		SELECT 'm'::text AS kind, i.id, ` + inboundAt + ` AS at, i.sender, i.sender_name, i.body, i.status, i.reason,
		       ` + fmt.Sprintf(replyTarget, "i.reply_to_event_id", "i.room_id") + ` AS reply_to,
		       i.edited_at IS NOT NULL AS edited, i.redacted, i.media_kind, i.media_mime, i.media_size, i.media_name, 0 AS files
		FROM inbound i WHERE i.room_id = $1`
	feedSend = `
		SELECT 's'::text, s.id, s.created_at, NULL::text, NULL::text, s.text, s.status, s.reason, s.reply_to,
		       false, false, NULL::text, NULL::text, NULL::bigint, NULL::text,
		       (SELECT count(*) FROM send_files f WHERE f.send_id = s.id)::int
		FROM sends s WHERE s.room_id = $1 AND s.kind = 'message'`
	// An alert of any-agents shows only its fixed words and its link: its text is for the owner and
	// is not read by agents, in this feed or in any other place (the row's own body is never read here).
	feedOutbound = `
		SELECT 'o'::text, o.id, o.created_at, NULL::text, NULL::text,
		       CASE WHEN al.id IS NULL THEN o.body ELSE '` + AlertWords + `' || E'\n' || al.link END, o.status, o.reason,
		       ` + fmt.Sprintf(replyTarget, "(o.relates_to->'m.in_reply_to'->>'event_id')", "o.room_id") + `,
		       false, false, NULL::text, NULL::text, NULL::bigint, NULL::text, 0
		FROM outbound o LEFT JOIN alerts al ON al.outbound_id = o.id
		WHERE o.room_id = $1 AND o.send_id IS NULL AND o.kind IN ('question', 'error', 'notice') AND o.event_type = 'm.room.message'`
)

var feedPosition = map[string]string{
	FeedInbound:  "SELECT " + inboundAt + " FROM inbound i WHERE i.id = $1 AND i.room_id = $2",
	FeedSend:     "SELECT created_at FROM sends WHERE id = $1 AND room_id = $2 AND kind = 'message'",
	FeedOutbound: "SELECT created_at FROM outbound WHERE id = $1 AND room_id = $2 AND send_id IS NULL AND kind IN ('question', 'error', 'notice') AND event_type = 'm.room.message'",
}

// FeedPosition returns the position of a feed id in the room. Nil for a malformed id, an unknown
// one, one of another room, and one that is not in the feed (a reaction, a file row, a post of
// kind agent or reaction).
func FeedPosition(ctx context.Context, db DB, roomID, ref string) (*FeedCursor, error) {
	kind, id, ok := ParseRef(ref)
	if !ok {
		return nil, nil
	}
	var at time.Time
	err := db.QueryRow(ctx, feedPosition[kind], id, roomID).Scan(&at)
	if errors.Is(err, pgx.ErrNoRows) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	return &FeedCursor{At: at, Kind: kind, ID: id}, nil
}

// FeedQuery asks for a page: up to Limit items older than Before, newer than After, or the
// newest. SenderName (case-insensitive) or SenderDigest (the 12 hex characters of the sha256 of
// the sender's id) limits the page to the inbound rows of that sender that are not withheld, so a
// filter cannot confirm who sent a withheld row.
type FeedQuery struct {
	Before, After *FeedCursor
	SenderName    string
	SenderDigest  string
	Limit         int
}

// FeedPage reads a page, oldest first, and says whether more exist in the direction it paged
// (older than Before, newer than After, else older than the newest page).
func FeedPage(ctx context.Context, db DB, roomID string, q FeedQuery) ([]FeedRow, bool, error) {
	if q.Before != nil && q.After != nil {
		return nil, false, errors.New("history: give at most one of before and after")
	}
	args := []any{roomID, q.Limit + 1}
	arg := func(v any) string {
		args = append(args, v)
		return "$" + strconv.Itoa(len(args))
	}
	cursor, op := q.Before, "<"
	if q.After != nil {
		cursor, op = q.After, ">"
	}
	after := func(at, kind, id string) string {
		if cursor == nil {
			return ""
		}
		return fmt.Sprintf(" AND (%s, '%s'::text, %s) %s (%s::timestamptz, %s::text, %s::bigint)", at, kind, id, op,
			arg(cursor.At), arg(cursor.Kind), arg(cursor.ID))
	}
	m := feedInbound + after(inboundAt, "m", "i.id")
	filtered := q.SenderName != "" || q.SenderDigest != ""
	if q.SenderName != "" {
		m += " AND lower(i.sender_name) = lower(" + arg(q.SenderName) + "::text)"
	}
	if q.SenderDigest != "" {
		m += " AND left(encode(sha256(convert_to(i.sender, 'UTF8')), 'hex'), 12) = " + arg(q.SenderDigest) + "::text"
	}
	if filtered {
		m += " AND NOT (COALESCE(i.reason, '') = ANY(" + arg(WithheldReasons) + "::text[]) OR COALESCE(i.reason, '') LIKE 'denied:%')"
	}
	branches := []string{m}
	if !filtered {
		branches = append(branches,
			feedSend+after("s.created_at", "s", "s.id"),
			feedOutbound+after("o.created_at", "o", "o.id"))
	}
	dir := "DESC"
	if q.After != nil {
		dir = "ASC"
	}
	sql := "SELECT * FROM (" + strings.Join(branches, " UNION ALL ") + ") feed ORDER BY at " + dir + ", kind " + dir + ", id " + dir + " LIMIT $2"
	rows, err := db.Query(ctx, sql, args...)
	if err != nil {
		return nil, false, err
	}
	list, err := pgx.CollectRows(rows, pgx.RowToStructByPos[FeedRow])
	if err != nil {
		return nil, false, err
	}
	more := len(list) > q.Limit
	if more {
		list = list[:q.Limit]
	}
	if q.After == nil {
		for i, j := 0, len(list)-1; i < j; i, j = i+1, j-1 {
			list[i], list[j] = list[j], list[i]
		}
	}
	return list, more, nil
}

package matrix

import (
	"context"
	"encoding/json"
	"log/slog"
	"slices"
	"time"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
)

const (
	catchUpPage = 100
	catchUpMax  = 500
)

var catchUpTypes = []string{typeMessage, typeSticker, typeMember}

// catchUp reads the room back from now to what the bot read last, its own join or the age of the
// room object, at most 500 events. It returns the events in the order of the room and the age
// below which a message is not for the agent. fresh says that there is no saved position: then
// the read receipt alone says where to go on, however old the message.
func (l *Loop) catchUp(ctx context.Context, room contract.Room, fresh bool) ([]json.RawMessage, time.Time, error) {
	receipt, err := l.c.Receipt(ctx, room.RoomID)
	if err != nil {
		return nil, time.Time{}, err
	}
	cutoff := room.Created
	if fresh && receipt != "" {
		cutoff = time.Time{}
	}
	var kept []json.RawMessage
	from := ""
	for read := 0; read < catchUpMax; {
		page, err := l.c.Messages(ctx, room.RoomID, from, min(catchUpPage, catchUpMax-read), catchUpTypes)
		if err != nil {
			return nil, time.Time{}, err
		}
		read += max(len(page.Events), 1) // an empty page counts too, so the loop ends
		for _, raw := range page.Events {
			e, ok := decodeEvent(raw)
			if ok && (e.EventID == receipt || isOwnJoin(e, l.con.UserID) || !e.at().IsZero() && e.at().Before(cutoff)) {
				slices.Reverse(kept)
				return kept, cutoff, nil
			}
			kept = append(kept, raw)
		}
		if page.End == "" {
			slices.Reverse(kept)
			return kept, cutoff, nil
		}
		from = page.End
	}
	l.log.Warn("catch-up stopped at its limit, older messages are left out", slog.String("room", room.Name), slog.Int("events", catchUpMax))
	slices.Reverse(kept)
	return kept, cutoff, nil
}

// isOwnJoin is the user joining the room, as against changing the profile while joined.
func isOwnJoin(e rawEvent, userID string) bool {
	return e.Type == typeMember && e.StateKey != nil && *e.StateKey == userID && e.membership() == membershipJoin &&
		str2(sub(e.Unsigned, "prev_content"), "membership") != membershipJoin
}

// afterOwnJoin leaves out what was said before the bot joined.
func afterOwnJoin(timeline []json.RawMessage, userID string) []json.RawMessage {
	for i := len(timeline) - 1; i >= 0; i-- {
		if e, ok := decodeEvent(timeline[i]); ok && isOwnJoin(e, userID) {
			return timeline[i+1:]
		}
	}
	return timeline
}

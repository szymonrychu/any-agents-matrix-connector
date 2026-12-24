package matrix

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"fmt"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/media"
)

// The event contents, exactly as they were proven through the bridge.

// TextContent is a text message, a reply when replyTo is not empty.
func TextContent(body, replyTo string) json.RawMessage {
	return reply(map[string]any{"msgtype": "m.text", "body": body}, replyTo)
}

// FileContent is the message of an uploaded file.
func FileContent(mxc, name, mime, replyTo string, size int64) json.RawMessage {
	return reply(map[string]any{
		"msgtype": media.MsgType(mime), "body": name, "filename": name, "url": mxc,
		"info": map[string]any{"mimetype": mime, "size": size},
	}, replyTo)
}

// ReactionContent is the content of an m.reaction on the event.
func ReactionContent(eventID, key string) json.RawMessage {
	return marshal(map[string]any{"m.relates_to": map[string]any{"rel_type": "m.annotation", "event_id": eventID, "key": key}})
}

// TxnID is the transaction id of what the parts name: the same parts give the same event.
func TxnID(parts ...string) string {
	h := sha256.New()
	for _, p := range parts {
		_, _ = fmt.Fprintf(h, "%d:%s", len(p), p)
	}
	return "amc-" + hex.EncodeToString(h.Sum(nil))
}

func reply(content map[string]any, replyTo string) json.RawMessage {
	if replyTo != "" {
		content["m.relates_to"] = map[string]any{"m.in_reply_to": map[string]any{"event_id": replyTo}}
	}
	return marshal(content)
}

func marshal(content map[string]any) json.RawMessage {
	raw, _ := json.Marshal(content) // strings, numbers and maps of them cannot fail
	return raw
}

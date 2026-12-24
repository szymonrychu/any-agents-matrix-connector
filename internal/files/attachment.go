package files

import (
	"context"
	"errors"
	"fmt"
	"log/slog"
	"strings"
	"time"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/media"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// prepareTimeout is how long a conversion may take before the request gives up on it.
var prepareTimeout = 30 * time.Second

const (
	fetchWindow     = 10 * time.Minute
	downloadTries   = 2
	reasonForeign   = "foreign_media"
	reasonDownload  = "download_failed"
	noAttachmentMsg = "id: the message has no attachment that can be fetched"
)

type attachmentArgs struct {
	ID string `json:"id" jsonschema:"the id (m<n>) of a message of this room that has an attachment"`
}

type addressAnswer struct {
	URL       string            `json:"url"`
	Method    string            `json:"method"`
	ExpiresAt time.Time         `json:"expires_at"`
	Size      int64             `json:"size"`
	SHA256    string            `json:"sha256"`
	Mime      string            `json:"mime"`
	Headers   map[string]string `json:"headers"`
}

func badReference() error {
	return refused("bad_reference", "id: not a message id (m<n>) of this room's history", nil)
}

func noAttachment(reason string) error {
	var details map[string]any
	if reason != "" {
		details = map[string]any{"reason": reason}
	}
	return refused("no_attachment", noAttachmentMsg, details)
}

func unavailable(reason string) error {
	return refused("file_unavailable", "the attachment cannot be delivered: "+reason, map[string]any{"reason": reason})
}

func (f *Files) attachment(ctx context.Context, _ *mcp.CallToolRequest, in attachmentArgs) (*mcp.CallToolResult, any, error) {
	c, roomID, err := contract.OwnRoom(ctx, f.p)
	if err != nil {
		return nil, nil, err
	}
	snap, err := f.src.Current(ctx)
	if err != nil {
		return nil, nil, err
	}
	limits := media.LimitsFrom(snap.Limits())
	row, err := f.attachmentRow(ctx, roomID, in.ID)
	if err != nil {
		return nil, nil, err
	}
	// What OLD does before it downloads: the address, then the declared size, then the kind.
	if _, _, ok := media.ParseMXC(*row.MediaURL, f.server); !ok {
		return nil, nil, noAttachment(reasonForeign)
	}
	if row.MediaSize != nil && *row.MediaSize > limits.InboundMaxBytes {
		return nil, nil, unavailable(media.ReasonTooLarge)
	}
	if *row.MediaKind == "video" || *row.MediaKind == "audio" {
		return nil, nil, noAttachment(media.ReasonUnsupportedType)
	}
	if err := f.countFetch(ctx, c, roomID, row.ID, snap.Limits().Agent.AttachmentRequestsPer10Minutes); err != nil {
		return nil, nil, err
	}
	release, err := acquire(ctx)
	if err != nil {
		return nil, nil, refused("rate_limited", "the server is busy with other files; try again in a few seconds", map[string]any{"retry_after_seconds": 5})
	}
	defer release.Release()
	prepared, err := f.fetch(ctx, row, release, limits)
	if err != nil {
		f.log.Info("attachment not delivered", slog.String("room", roomID), slog.Int64("message", row.ID), slog.String("code", codeOf(err)))
		return nil, nil, err
	}
	name := fmt.Sprintf("m%d.%s", row.ID, prepared.Ext)
	if int64(len(prepared.Data)) <= f.cfg.InlineMaxBytes {
		if content := inline(name, prepared); content != nil {
			f.log.Info("attachment delivered inline", slog.String("room", roomID), slog.Int64("message", row.ID), slog.Int("bytes", len(prepared.Data)))
			return &mcp.CallToolResult{Content: []mcp.Content{content}}, nil, nil
		}
	}
	token, hash, err := newToken()
	if err != nil {
		return nil, nil, err
	}
	now := f.now()
	d := store.NewDownload{TokenSHA256: hash, SessionID: c.SessionID, RoomID: roomID, Name: name, Mime: prepared.Mime,
		Size: int64(len(prepared.Data)), SHA256: hexSum(prepared.Data), Data: prepared.Data, ExpiresAt: now.Add(addressTTL)}
	if _, err := store.DeleteExpiredDownloads(ctx, f.p, now); err != nil {
		return nil, nil, err
	}
	if err := store.InsertDownload(ctx, f.p, d); err != nil {
		return nil, nil, err
	}
	f.log.Info("attachment delivered by address", slog.String("room", roomID), slog.Int64("message", row.ID), slog.Int64("bytes", d.Size))
	return answer(addressAnswer{URL: f.address(token), Method: "GET", ExpiresAt: d.ExpiresAt.UTC(), Size: d.Size, SHA256: d.SHA256, Mime: d.Mime, Headers: placeholderHeaders})
}

// codeOf is the code of a refusal, for the log.
func codeOf(err error) string {
	var te *contract.ToolError
	if errors.As(err, &te) {
		return te.Code
	}
	return "error"
}

// attachmentRow returns the message of the room that has a fetchable attachment. Another room's
// message, an unknown one and a malformed id are the same refusal; a withheld message looks like
// one without an attachment.
func (f *Files) attachmentRow(ctx context.Context, roomID, ref string) (store.Inbound, error) {
	kind, id, ok := store.ParseRef(ref)
	if !ok || kind != store.FeedInbound {
		return store.Inbound{}, badReference()
	}
	row, err := store.InboundByID(ctx, f.p, id)
	if errors.Is(err, pgx.ErrNoRows) || (err == nil && row.RoomID != roomID) {
		return store.Inbound{}, badReference()
	}
	if err != nil {
		return store.Inbound{}, err
	}
	reason := ""
	if row.Reason != nil {
		reason = *row.Reason
	}
	if row.Redacted || row.MediaURL == nil || row.MediaKind == nil || store.Withheld(reason) != "" {
		return store.Inbound{}, noAttachment("")
	}
	return row, nil
}

// countFetch records a fetch, or refuses when the room had its share in the last 10 minutes.
func (f *Files) countFetch(ctx context.Context, c contract.Caller, roomID string, messageID int64, perWindow int) error {
	now := f.now()
	return store.InTx(ctx, f.p, func(tx pgx.Tx) error {
		if err := store.LockRoom(ctx, tx, roomID); err != nil {
			return err
		}
		if _, err := store.DeleteAttachmentFetchesBefore(ctx, tx, now.Add(-fetchWindow)); err != nil {
			return err
		}
		n, err := store.CountAttachmentFetches(ctx, tx, roomID, now.Add(-fetchWindow))
		if err != nil {
			return err
		}
		if n >= perWindow {
			return refused("rate_limited", fmt.Sprintf("at most %d attachment fetches per room in %d s", perWindow, int(fetchWindow.Seconds())), nil)
		}
		return store.InsertAttachmentFetch(ctx, tx, roomID, messageID, c.SessionID, now)
	})
}

// fetch downloads the media of the row and converts it for an agent. A download is tried twice.
// release is the slot of the request: when the conversion outlives its timeout it keeps the slot
// until it really ends.
func (f *Files) fetch(ctx context.Context, row store.Inbound, release *slot, limits media.Limits) (media.Prepared, error) {
	var data []byte
	var err error
	for try := 1; try <= downloadTries; try++ {
		data, err = f.m.Download(ctx, *row.MediaURL, limits.InboundMaxBytes)
		switch {
		case err == nil:
		case errors.Is(err, matrix.ErrForeignMedia):
			return media.Prepared{}, noAttachment(reasonForeign)
		case errors.Is(err, contract.ErrTooLarge):
			return media.Prepared{}, unavailable(media.ReasonTooLarge)
		case errors.Is(err, contract.ErrMatrixAuth):
			return media.Prepared{}, errors.New("the homeserver refused the connector's token")
		case ctx.Err() != nil:
			return media.Prepared{}, ctx.Err()
		default:
			f.log.Warn("attachment download failed", slog.Int64("message", row.ID), slog.Int("try", try))
			continue
		}
		break
	}
	if err != nil {
		return media.Prepared{}, unavailable(reasonDownload)
	}
	type result struct {
		p   media.Prepared
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := f.prepare(data, limits)
		done <- result{p, err}
	}()
	select {
	case r := <-done:
		var rej *media.Refused
		switch {
		case errors.As(r.err, &rej) && rej.Reason == media.ReasonUnsupportedType:
			return media.Prepared{}, noAttachment(rej.Reason)
		case errors.As(r.err, &rej):
			return media.Prepared{}, unavailable(rej.Reason)
		case r.err != nil:
			return media.Prepared{}, r.err
		}
		return r.p, nil
	case <-time.After(prepareTimeout):
		release.KeepUntil(func() { <-done })
		return media.Prepared{}, unavailable(media.ReasonUndecodable)
	case <-ctx.Done():
		return media.Prepared{}, ctx.Err()
	}
}

// inline is the content that carries a converted file in the answer: a picture, a PDF as an
// embedded resource, text and JSON as text. Nil for anything else.
func inline(name string, p media.Prepared) mcp.Content {
	switch {
	case strings.HasPrefix(p.Mime, "image/"):
		return &mcp.ImageContent{Data: p.Data, MIMEType: p.Mime}
	case p.Mime == "application/pdf":
		return &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "attachment:" + name, MIMEType: p.Mime, Blob: p.Data}}
	case p.Mime == "text/plain" || p.Mime == "application/json":
		return &mcp.TextContent{Text: string(p.Data)}
	}
	return nil
}

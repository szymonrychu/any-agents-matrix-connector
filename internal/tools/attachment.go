package tools

import (
	"context"
	"errors"
	"log/slog"
	"strings"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/matrix"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/media"
)

const (
	fetchSpan      = 10 * time.Minute
	prepareTimeout = 30 * time.Second
)

type attachmentIn struct {
	EventID string `json:"eventId" jsonschema:"the event id of a message with an attachment"`
}

func noAttachment() *contract.ToolError {
	return refusal("no_attachment", "the event has no attachment that can be fetched")
}

func fileUnavailable() *contract.ToolError {
	return refusal("file_unavailable", "the attachment cannot be delivered")
}

// attachmentRefusal is the refusal for a reason of package media.
func attachmentRefusal(reason string) *contract.ToolError {
	switch reason {
	case media.ReasonTooLarge:
		return refusal("too_large", "the attachment is too large")
	case media.ReasonUnsupportedType:
		return refusal("unsupported_type", "only pictures, PDF and text can be fetched")
	}
	return fileUnavailable()
}

func (c *chat) attachment(ctx context.Context, _ *mcp.CallToolRequest, in attachmentIn) (*mcp.CallToolResult, any, error) {
	t, err := target(ctx)
	if err != nil {
		return nil, nil, err
	}
	raw, err := RoomEvent(ctx, t, in.EventID)
	if err != nil {
		return nil, nil, err
	}
	m, err := matrix.ParseMessage(raw)
	if err != nil || m.Media == nil || !visible(t, m.Sender) {
		return nil, nil, noAttachment()
	}
	_, server, _ := strings.Cut(t.Connector.UserID, ":")
	if _, _, ok := media.ParseMXC(m.Media.URL, server); !ok {
		return nil, nil, noAttachment()
	}
	limits := media.DefaultLimits()
	if m.Media.Kind == "video" || m.Media.Kind == "audio" {
		return nil, nil, attachmentRefusal(media.ReasonUnsupportedType)
	}
	if reason := media.InboundReason(m.Media.Mime, m.Media.Size, limits); reason != "" {
		return nil, nil, attachmentRefusal(reason)
	}
	if !c.countFetch(t.Room.RoomID) {
		return nil, nil, refusal("rate_limited", "at most 10 attachments of a room in 10 minutes")
	}
	prepared, err := fetch(ctx, t, m.Media.URL, limits)
	if err != nil {
		return nil, nil, err
	}
	slog.Info("attachment delivered", slog.String("namespace", t.Namespace), slog.String("room", t.Room.Name), slog.Int("bytes", len(prepared.Data)))
	return &mcp.CallToolResult{Content: []mcp.Content{inline(prepared)}}, nil, nil
}

func (c *chat) countFetch(roomID string) bool {
	state := c.rooms.of(roomID)
	state.fetchMu.Lock()
	defer state.fetchMu.Unlock()
	now := c.now()
	if !state.fetches.fits(now, fetchSpan, fetchesPer10, 1) {
		return false
	}
	state.fetches.add(now, 1)
	return true
}

// fetch downloads the file and converts it into what an agent receives.
func fetch(ctx context.Context, t contract.Target, mxc string, limits media.Limits) (media.Prepared, error) {
	data, err := t.Matrix.Download(ctx, mxc, limits.InboundMaxBytes)
	switch {
	case errors.Is(err, contract.ErrTooLarge):
		return media.Prepared{}, attachmentRefusal(media.ReasonTooLarge)
	case ctx.Err() != nil:
		return media.Prepared{}, ctx.Err()
	case err != nil:
		slog.Warn("attachment download failed", slog.String("namespace", t.Namespace), slog.String("room", t.Room.Name), slog.String("error_kind", failure(err)))
		return media.Prepared{}, fileUnavailable()
	}
	type result struct {
		p   media.Prepared
		err error
	}
	done := make(chan result, 1)
	go func() {
		p, err := media.PrepareInbound(data, limits)
		done <- result{p, err}
	}()
	select {
	case r := <-done:
		var rejected *media.Refused
		if errors.As(r.err, &rejected) {
			return media.Prepared{}, attachmentRefusal(rejected.Reason)
		}
		return r.p, r.err
	case <-time.After(prepareTimeout):
		return media.Prepared{}, fileUnavailable()
	case <-ctx.Done():
		return media.Prepared{}, ctx.Err()
	}
}

// inline carries a file of one of the types of media.PrepareInbound in the answer.
func inline(p media.Prepared) mcp.Content {
	switch {
	case strings.HasPrefix(p.Mime, "image/"):
		return &mcp.ImageContent{Data: p.Data, MIMEType: p.Mime}
	case p.Mime == "application/pdf":
		return &mcp.EmbeddedResource{Resource: &mcp.ResourceContents{URI: "attachment:file." + p.Ext, MIMEType: p.Mime, Blob: p.Data}}
	}
	return &mcp.TextContent{Text: string(p.Data)}
}

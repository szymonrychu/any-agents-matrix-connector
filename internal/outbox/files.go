package outbox

import (
	"context"
	"encoding/json"
	"errors"
	"log/slog"

	"github.com/jackc/pgx/v5"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

type fileRow struct {
	Name, Mime, Msgtype string
	Size                int64
	W, H                *int
	Data                []byte
	ContentURI          *string
}

// fileContent builds the content of a file row. The bytes go to the media repository first,
// unless an earlier pass did that (the address is stored, so a retry never uploads twice).
func (o *Outbox) fileContent(ctx context.Context, row store.Outbound) (json.RawMessage, string, error) {
	var f fileRow
	var found bool
	if row.SendID != nil {
		err := o.p.QueryRow(ctx, "SELECT name, mime, msgtype, size, w, h, data, content_uri FROM send_files WHERE send_id = $1 AND position = $2",
			*row.SendID, *row.FilePosition).Scan(&f.Name, &f.Mime, &f.Msgtype, &f.Size, &f.W, &f.H, &f.Data, &f.ContentURI)
		switch {
		case err == nil:
			found = true
		case !errors.Is(err, pgx.ErrNoRows):
			return nil, "", err
		}
	}
	if !found {
		return nil, reasonFileGone, nil
	}
	uri := ""
	if f.ContentURI != nil {
		uri = *f.ContentURI
	} else {
		if f.Data == nil {
			return nil, reasonFileGone, nil
		}
		var err error
		uri, err = o.m.Upload(ctx, f.Data, f.Mime, f.Name)
		var unavailable *contract.Unavailable
		switch {
		case errors.Is(err, contract.ErrMatrixAuth) || ctx.Err() != nil:
			return nil, "", err
		case errors.As(err, &unavailable):
			o.log.Warn("matrix unavailable uploading, the row stays pending", slog.Int64("outbound", row.ID))
			return nil, retryLater, nil
		case errors.Is(err, contract.ErrTooLarge):
			return nil, reasonTooLarge, nil
		case errors.Is(err, contract.ErrForbidden):
			return nil, reasonForbidden, nil
		case err != nil:
			return nil, reasonUpload, nil
		}
		if _, err := o.p.Exec(ctx, "UPDATE send_files SET content_uri = $3 WHERE send_id = $1 AND position = $2", *row.SendID, *row.FilePosition, uri); err != nil {
			return nil, "", err
		}
	}
	info := map[string]any{"mimetype": f.Mime, "size": f.Size}
	if f.Msgtype == "m.image" && f.W != nil && f.H != nil {
		info["w"], info["h"] = *f.W, *f.H
	}
	body := map[string]any{"msgtype": f.Msgtype, "body": f.Name, "filename": f.Name, "url": uri, "info": info}
	if row.RelatesTo != nil {
		body["m.relates_to"] = json.RawMessage(row.RelatesTo)
	}
	out, err := json.Marshal(body)
	return out, "", err
}

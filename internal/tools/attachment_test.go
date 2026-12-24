package tools

import (
	"bytes"
	"image"
	"image/png"
	"testing"

	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestAttachment(t *testing.T) {
	var picture bytes.Buffer
	if err := png.Encode(&picture, image.NewRGBA(image.Rect(0, 0, 4, 4))); err != nil {
		t.Fatal(err)
	}
	w := newWorld(t)
	a := w.as("a")
	post := func(sender, msgtype, id string, data []byte) string {
		return w.hs.Post(roomA, sender, map[string]any{"msgtype": msgtype, "body": "a caption", "filename": id,
			"url": w.hs.PutMedia("example.com", id, data)})
	}
	fetch := func(t *testing.T, eventID string) mcp.Content {
		t.Helper()
		res := ok(t, a, "matrix_attachment", map[string]any{"eventId": eventID}, nil)
		if len(res.Content) != 1 {
			t.Fatalf("%d contents", len(res.Content))
		}
		return res.Content[0]
	}

	t.Run("picture", func(t *testing.T) {
		c, isImage := fetch(t, post(alice, "m.image", "png", picture.Bytes())).(*mcp.ImageContent)
		if !isImage || c.MIMEType != "image/png" || len(c.Data) == 0 {
			t.Fatalf("%#v", c)
		}
	})
	t.Run("pdf", func(t *testing.T) {
		pdf := []byte("%PDF-1.4\n%%EOF\n")
		c, isResource := fetch(t, post(alice, "m.file", "pdf", pdf)).(*mcp.EmbeddedResource)
		if !isResource || c.Resource.MIMEType != "application/pdf" || !bytes.Equal(c.Resource.Blob, pdf) {
			t.Fatalf("%#v", c)
		}
	})
	t.Run("text", func(t *testing.T) {
		c, isText := fetch(t, post(alice, "m.file", "txt", []byte("plain words"))).(*mcp.TextContent)
		if !isText || c.Text != "plain words" {
			t.Fatalf("%#v", c)
		}
	})
	t.Run("of a sender who is not allowed", func(t *testing.T) {
		room, _ := w.dir.Room(ns, "a")
		room.AllowedSenders = []string{alice}
		w.dir.Put(room)
		refused(t, a, "matrix_attachment", map[string]any{"eventId": post(mallory, "m.file", "hidden", []byte("x"))}, "no_attachment")
	})
}

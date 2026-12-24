package files

import (
	"bytes"
	"fmt"
	"image/jpeg"
	"net/http"
	"strings"
	"testing"
	"time"

	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
)

func fetch(t *testing.T, cs *mcp.ClientSession, id any) *mcp.CallToolResult {
	t.Helper()
	return call(t, cs, "chat_attachment", map[string]any{"id": id})
}

func TestAttachment_SmallStaysInline(t *testing.T) {
	r := newRig(t)
	s := r.session(roomA, false)
	cs := r.agent(s)

	jpg := gradientJPEG(40, 30)
	res := fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(jpg, "image", "image/jpeg", "IMG.jpg")))
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("picture = %+v", res)
	}
	img, isImage := res.Content[0].(*mcp.ImageContent)
	if !isImage || img.MIMEType != "image/jpeg" {
		t.Fatalf("content = %T, want image content of image/jpeg", res.Content[0])
	}
	if cfg, err := jpeg.DecodeConfig(bytes.NewReader(img.Data)); err != nil || cfg.Width != 40 || cfg.Height != 30 {
		t.Errorf("returned picture = %+v %v", cfg, err)
	}

	doc := pdf(2048)
	res = fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(doc, "file", "x/y", "doc.pdf")))
	if res.IsError || len(res.Content) != 1 {
		t.Fatalf("pdf = %+v", res)
	}
	emb, isRes := res.Content[0].(*mcp.EmbeddedResource)
	if !isRes || emb.Resource.MIMEType != "application/pdf" || !bytes.Equal(emb.Resource.Blob, doc) {
		t.Errorf("pdf content = %+v", res.Content[0])
	}

	for name, body := range map[string]string{"note.txt": "just words\nin lines", "data.json": `{"a": [1, 2]}`} {
		res = fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow([]byte(body), "file", "x/y", name)))
		if res.IsError || len(res.Content) != 1 || text(res) != body {
			t.Errorf("%s = %+v, want the text itself", name, res.Content)
		}
	}
}

// The converter writes a picture again at a lower size than it came in (a noise picture of 10 MB
// comes out near 4 MB), so under the default limit a PDF is what crosses 5 MiB after conversion;
// a picture crosses a limit that is set lower.
func TestAttachment_LargeReturnsAddress(t *testing.T) {
	photo := noiseJPEG(2000, 1600, 100, 1)
	for _, c := range []struct {
		name, kind, mime string
		data             []byte
		inline           int64
	}{
		{"pdf of 5.5 MiB at the default limit", "file", "application/pdf", pdf(5<<20 + 512<<10), 5242880},
		{"photo at a lower limit", "image", "image/jpeg", photo, 1 << 20},
	} {
		t.Run(c.name, func(t *testing.T) {
			r := newRig(t, func(f *config.Files, _ *settings.Values) { f.InlineMaxBytes = c.inline })
			s := r.session(roomA, false)
			cs := r.agent(s)
			res := fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(c.data, c.kind, c.mime, "big")))
			for _, content := range res.Content {
				switch content.(type) {
				case *mcp.ImageContent, *mcp.EmbeddedResource:
					t.Fatal("a file over the inline limit came back inline")
				}
			}
			out := ok(t, res)
			url, _ := out["url"].(string)
			if out["method"] != "GET" || !strings.HasPrefix(url, public+"/files/") || out["mime"] != c.mime {
				t.Fatalf("answer = %v", out)
			}
			exp, err := time.Parse(time.RFC3339, out["expires_at"].(string))
			if err != nil || !exp.Equal(t0.Add(10*time.Minute)) {
				t.Errorf("expires_at = %v %v", out["expires_at"], err)
			}
			resp := r.get(url, s)
			body := readAll(t, resp)
			if resp.StatusCode != http.StatusOK || resp.Header.Get("Content-Type") != c.mime {
				t.Fatalf("GET = %d %s", resp.StatusCode, resp.Header.Get("Content-Type"))
			}
			if int64(len(body)) != int64(out["size"].(float64)) || sum(body) != out["sha256"] || int64(len(body)) <= c.inline {
				t.Errorf("the bytes (%d, %s) do not match the answer %v", len(body), sum(body), out)
			}
			if c.kind == "image" {
				if cfg, err := jpeg.DecodeConfig(bytes.NewReader(body)); err != nil || cfg.Width < 1 {
					t.Errorf("downloaded file is no picture: %v", err)
				}
			}
			if strings.Contains(r.logs.String(), strings.TrimPrefix(url, public+"/files/")) {
				t.Error("the address is in the log")
			}
		})
	}
}

func TestAttachment_InlineLimitIsSetting(t *testing.T) {
	doc := pdf(3000)
	for _, c := range []struct {
		limit  int64
		inline bool
	}{{2000, false}, {4000, true}} {
		r := newRig(t, func(f *config.Files, _ *settings.Values) { f.InlineMaxBytes = c.limit })
		s := r.session(roomA, false)
		res := fetch(t, r.agent(s), fmt.Sprintf("m%d", r.mediaRow(doc, "file", "x/y", "d.pdf")))
		_, embedded := res.Content[0].(*mcp.EmbeddedResource)
		if embedded != c.inline {
			t.Errorf("limit %d: inline = %v, want %v (%s)", c.limit, embedded, c.inline, text(res))
		}
		if !c.inline {
			if out := ok(t, res); out["method"] != "GET" || out["size"].(float64) != float64(len(doc)) || out["sha256"] != sum(doc) {
				t.Errorf("answer = %v", out)
			}
		}
	}
}

func TestAttachment_OtherRoom(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, false))
	r.session(roomB, false)
	foreign := r.mediaRowIn(roomB, pdf(100))
	var answers []string
	for _, ref := range []any{fmt.Sprintf("m%d", foreign), "m999999", "s1", "o1", "x", "m0", "a1", "", "m01"} {
		res := fetch(t, cs, ref)
		code, _ := refusal(t, res)
		if code != "bad_reference" {
			t.Errorf("%v: code = %s, want bad_reference", ref, code)
		}
		answers = append(answers, text(res))
	}
	for _, a := range answers {
		if a != answers[0] || strings.Contains(a, fmt.Sprint(foreign)) {
			t.Errorf("a reference of another room tells more than an unknown one: %q vs %q", a, answers[0])
		}
	}
	if len(r.hs.MediaDownloads()) != 0 {
		t.Error("a file of another room was downloaded")
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM attachment_fetches"); n != 0 {
		t.Errorf("%d fetches recorded for refused references", n)
	}
}

func (r *rig) mediaRowIn(roomID string, data []byte) int64 {
	r.t.Helper()
	mxc := r.hs.PutMedia("example.com", "m"+fmt.Sprint(len(r.hs.MediaDownloads()))+fmt.Sprint(time.Now().UnixNano()), data)
	return r.message(row{room: roomID, kind: "file", mime: "application/pdf", name: "d.pdf", url: &mxc})
}

func TestAttachment_Unbound(t *testing.T) {
	r := newRig(t)
	m := r.mediaRow(pdf(10), "file", "x/y", "d.pdf")
	cs := r.agent(uuidNew())
	if code, _ := refusal(t, fetch(t, cs, fmt.Sprintf("m%d", m))); code != "room_unbound" {
		t.Errorf("code = %s, want room_unbound", code)
	}
}

func TestAttachment_Limit(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, false))
	other := r.agent(r.session(roomB, false))
	ids := make([]int64, 11)
	for i := range ids {
		ids[i] = r.mediaRow(pdf(100+i), "file", "x/y", "d.pdf")
	}
	otherID := r.mediaRowIn(roomB, pdf(50))
	for i := range 10 {
		if res := fetch(t, cs, fmt.Sprintf("m%d", ids[i])); res.IsError {
			t.Fatalf("fetch %d refused: %s", i+1, text(res))
		}
	}
	if code, _ := refusal(t, fetch(t, cs, fmt.Sprintf("m%d", ids[10]))); code != "rate_limited" {
		t.Errorf("the 11th fetch = %s, want rate_limited", code)
	}
	if res := fetch(t, other, fmt.Sprintf("m%d", otherID)); res.IsError {
		t.Errorf("another room is limited by this one: %s", text(res))
	}
	r.clock.add(10*time.Minute + time.Second)
	if res := fetch(t, cs, fmt.Sprintf("m%d", ids[10])); res.IsError {
		t.Errorf("after the window = %s", text(res))
	}
}

func TestAttachment_LimitIsSetting(t *testing.T) {
	r := newRig(t, func(_ *config.Files, v *settings.Values) { v.Limits.Agent.AttachmentRequestsPer10Minutes = 2 })
	cs := r.agent(r.session(roomA, false))
	for i := range 2 {
		fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(pdf(100+i), "file", "x/y", "d.pdf")))
	}
	if code, _ := refusal(t, fetch(t, cs, fmt.Sprintf("m%d", r.mediaRow(pdf(300), "file", "x/y", "d.pdf")))); code != "rate_limited" {
		t.Errorf("code = %s", code)
	}
}

func TestAttachment_Video(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, false))
	for _, kind := range []string{"video", "audio"} {
		id := r.mediaRow([]byte("\x00\x00\x00\x18ftypmp42"), kind, kind+"/x", "f")
		code, details := refusal(t, fetch(t, cs, fmt.Sprintf("m%d", id)))
		if code != "no_attachment" || details["reason"] != "unsupported_type" {
			t.Errorf("%s: %s %v, want no_attachment with the reason unsupported_type", kind, code, details)
		}
	}
	if len(r.hs.MediaDownloads()) != 0 {
		t.Errorf("video was downloaded: %v", r.hs.MediaDownloads())
	}
}

func TestAttachment_NoAttachment(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, false))
	plain := r.message(row{})
	redacted := r.mediaRow(pdf(10), "file", "x/y", "d.pdf")
	r.exec("UPDATE inbound SET redacted = true WHERE id = $1", redacted)
	nourl := r.mediaRow(pdf(10), "file", "x/y", "d.pdf")
	r.exec("UPDATE inbound SET media_url = NULL WHERE id = $1", nourl)
	cases := map[string]int64{"text only": plain, "redacted": redacted, "no address": nourl}
	for _, reason := range []string{"not_allowed", "denied: user", "denied: facebook", "room_encrypted", "room_infrastructure", "unsupported_content"} {
		id := r.mediaRow(pdf(10), "file", "x/y", "d.pdf")
		r.exec("UPDATE inbound SET status = 'ignored', reason = $2 WHERE id = $1", id, reason)
		cases["withheld "+reason] = id
	}
	var first string
	for name, id := range cases {
		res := fetch(t, cs, fmt.Sprintf("m%d", id))
		code, _ := refusal(t, res)
		if code != "no_attachment" {
			t.Errorf("%s: code = %s, want no_attachment", name, code)
		}
		// A withheld row looks like a message without an attachment.
		if first == "" {
			first = text(res)
		} else if strings.HasPrefix(name, "withheld") && text(res) != first {
			t.Errorf("%s answers differently from the rest: %s vs %s", name, text(res), first)
		}
	}
	if len(r.hs.MediaDownloads()) != 0 {
		t.Errorf("downloads: %v", r.hs.MediaDownloads())
	}
	if n := scalar[int](t, r.db, "SELECT count(*) FROM attachment_fetches"); n != 0 {
		t.Errorf("%d fetches recorded", n)
	}
}

func TestAttachment_Failures(t *testing.T) {
	r := newRig(t, func(_ *config.Files, v *settings.Values) { v.Limits.InboundMedia.MaxBytes = 1000 })
	cs := r.agent(r.session(roomA, false))
	check := func(name string, id int64, code, reason string, downloads int) {
		t.Helper()
		before := len(r.hs.MediaDownloads())
		got, details := refusal(t, fetch(t, cs, fmt.Sprintf("m%d", id)))
		if got != code || details["reason"] != reason {
			t.Errorf("%s: %s %v, want %s with the reason %s", name, got, details, code, reason)
		}
		if n := len(r.hs.MediaDownloads()) - before; n != downloads {
			t.Errorf("%s: %d downloads, want %d", name, n, downloads)
		}
	}
	for name, url := range map[string]string{"another server": "mxc://evil.example/abc", "not mxc": "https://example.com/abc", "path": "mxc://example.com/../x"} {
		u := url
		check(name, r.message(row{kind: "file", mime: "application/pdf", name: "d.pdf", url: &u}), "no_attachment", "foreign_media", 0)
	}
	declared := r.mediaRow(pdf(100), "file", "application/pdf", "d.pdf")
	r.exec("UPDATE inbound SET media_size = 1001 WHERE id = $1", declared)
	check("declared too large", declared, "file_unavailable", "too_large", 0)
	check("actually too large", r.mediaRow(pdf(5000), "file", "application/pdf", "d.pdf"), "file_unavailable", "too_large", 1)
	check("undecodable", r.mediaRow(append([]byte{0xff, 0xd8, 0xff}, bytes.Repeat([]byte("garbage"), 10)...), "image", "image/jpeg", "a.jpg"), "file_unavailable", "undecodable", 1)
	zipped := append([]byte("PK\x03\x04\x00\xff\xfe"), bytes.Repeat([]byte{0x90}, 100)...)
	check("unsupported bytes", r.mediaRow(zipped, "file", "application/zip", "a.zip"), "no_attachment", "unsupported_type", 1)
	flaky := r.message(row{kind: "file", mime: "application/pdf", name: "d.pdf", url: new(r.hs.PutMedia("example.com", "flaky", pdf(100)))})
	r.hs.FailMedia("flaky", 500)
	check("download failed", flaky, "file_unavailable", "download_failed", 2)
}

func TestAttachment_DownloadRetriedOnce(t *testing.T) {
	r := newRig(t)
	cs := r.agent(r.session(roomA, false))
	mxc := r.hs.PutMedia("example.com", "okmedia", pdf(100))
	id := r.message(row{kind: "file", mime: "application/pdf", name: "d.pdf", url: &mxc})
	r.hs.FailNext("/media/download/", 500, 0)
	res := fetch(t, cs, fmt.Sprintf("m%d", id))
	if res.IsError {
		t.Fatalf("a download that fails once = %s", text(res))
	}
	if _, isRes := res.Content[0].(*mcp.EmbeddedResource); !isRes {
		t.Errorf("the second try did not deliver the file: %T", res.Content[0])
	}
}

func TestAttachment_NothingLeaksIntoLogs(t *testing.T) {
	r := newRig(t)
	const canary = "CANARY-attachment-7f3a"
	cs := r.agent(r.session(roomA, false))
	good := r.mediaRow(gradientJPEG(30, 30), "image", "image/jpeg", canary+".jpg")
	r.exec("UPDATE inbound SET body = $2 WHERE id = $1", good, "caption "+canary)
	bad := fmt.Sprintf("mxc://evil.example/%s", canary)
	foreign := r.message(row{kind: "file", mime: "application/pdf", name: canary, url: &bad})
	fetch(t, cs, fmt.Sprintf("m%d", good))
	fetch(t, cs, fmt.Sprintf("m%d", foreign))
	fetch(t, cs, canary)
	if strings.Contains(r.logs.String(), canary) {
		t.Errorf("the log has the canary: %s", r.logs.String())
	}
	if !strings.Contains(r.logs.String(), "attachment") {
		t.Error("nothing was logged at all")
	}
}

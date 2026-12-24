package tools

import (
	"context"
	"errors"
	"log/slog"
	"slices"
	"strings"
	"time"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
	"github.com/modelcontextprotocol/go-sdk/mcp"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/prompt"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const (
	notesGetDescription = `Read the notes of the room of this session: five sections, each with a version, the size caps and the ` +
		`room memory rule. section narrows the answer to one section.`
	notesUpdateDescription = `Replace one section of the room notes with body, guarded by expected_version (the version you read; 0 ` +
		`creates the section). An empty body forgets the section. The answer is the notes after the change.`
)

type notesGetIn struct {
	Section string `json:"section,omitempty" jsonschema:"one section key"`
}

type notesUpdateIn struct {
	Section         string `json:"section" jsonschema:"the section key"`
	Body            string `json:"body" jsonschema:"the whole new body of the section"`
	ExpectedVersion int    `json:"expected_version" jsonschema:"the version of the section you read, 0 when it was never written"`
}

type sectionOut struct {
	Key       string     `json:"key"`
	Title     string     `json:"title"`
	Body      string     `json:"body"`
	Version   int        `json:"version"`
	Chars     int        `json:"chars"`
	Inject    bool       `json:"inject"`
	UpdatedAt *time.Time `json:"updated_at"`
}

type notesOut struct {
	RoomID          string       `json:"room_id"`
	Body            string       `json:"body"`
	Chars           int          `json:"chars"`
	MaxChars        int          `json:"max_chars"`
	SectionMaxChars int          `json:"section_max_chars"`
	Sections        []sectionOut `json:"sections"`
	Rule            string       `json:"rule"`
}

func validSection(key string) bool {
	return slices.ContainsFunc(prompt.NoteSections, func(s prompt.NoteSection) bool { return s.Key == key })
}

func (c *Chat) notesGet(ctx context.Context, _ *mcp.CallToolRequest, in notesGetIn) (*mcp.CallToolResult, notesOut, error) {
	if in.Section != "" && !validSection(in.Section) {
		return nil, notesOut{}, refusal(codeInvalidRequest, "section: not one of the sections of the room notes")
	}
	caller, room, err := contract.OwnRoom(ctx, c.p)
	if err != nil {
		return nil, notesOut{}, err
	}
	snap, err := c.src.Current(ctx)
	if err != nil {
		return nil, notesOut{}, err
	}
	rows, err := store.NoteSections(ctx, c.p, room)
	if err != nil {
		return nil, notesOut{}, err
	}
	c.log.Info("notes read", slog.String("session", caller.SessionID.String()), slog.String("section", in.Section))
	return nil, c.notes(snap.Limits(), room, rows, in.Section), nil
}

func (c *Chat) notesUpdate(ctx context.Context, _ *mcp.CallToolRequest, in notesUpdateIn) (*mcp.CallToolResult, notesOut, error) {
	if !validSection(in.Section) {
		return nil, notesOut{}, refusal(codeInvalidRequest, "section: not one of the sections of the room notes")
	}
	if in.ExpectedVersion < 0 {
		return nil, notesOut{}, refusal(codeInvalidRequest, "expected_version: at least 0")
	}
	var out notesOut
	var written store.RoomNoteSection
	var caller contract.Caller
	err := store.InTx(ctx, c.p, func(tx pgx.Tx) error {
		var room string
		var err error
		if caller, room, err = contract.OwnRoom(ctx, tx); err != nil {
			return err
		}
		snap, err := c.src.Current(ctx)
		if err != nil {
			return err
		}
		if err = c.mayAct(ctx, tx, snap, caller, room); err != nil {
			return err
		}
		limits := snap.Limits()
		written, err = store.PutNoteSection(ctx, tx, room, in.Section, in.Body, in.ExpectedVersion, caller.Agent.String(),
			limits.Notes.SectionMaxChars, limits.Notes.MaxChars)
		if err != nil {
			return err
		}
		rows, err := store.NoteSections(ctx, tx, room)
		out = c.notes(limits, room, rows, "")
		return err
	})
	var tooBig *store.SectionTooLargeError
	var allTooBig *store.NotesTooLargeError
	var conflict *store.VersionConflictError
	switch {
	case errors.As(err, &tooBig):
		return nil, notesOut{}, refusal(codeSectionTooLarge, tooBig.Error())
	case errors.As(err, &allTooBig):
		return nil, notesOut{}, refusal(codeNotesTooLarge, allTooBig.Error())
	case errors.As(err, &conflict):
		e := refusal(codeVersionConflict, conflict.Error()+": re-read and merge")
		e.Details = map[string]any{"expected_version": conflict.Expected, "current_version": conflict.Current}
		return nil, notesOut{}, e
	case err != nil:
		return nil, notesOut{}, err
	}
	c.log.Info("notes written", slog.String("session", caller.SessionID.String()), slog.String("section", in.Section),
		slog.Int("version", written.Version), slog.Int("chars", utf8.RuneCountInString(written.Body)))
	return nil, out, nil
}

// notes renders the sections of a room. A section that was never written is empty with version 0.
// only narrows the sections and the body to one section; the totals stay those of the room.
func (c *Chat) notes(limits settings.Limits, room string, rows []store.RoomNoteSection, only string) notesOut {
	stored := map[string]store.RoomNoteSection{}
	total := 0
	for _, r := range rows {
		stored[r.Section] = r
		total += utf8.RuneCountInString(r.Body)
	}
	rule := limits.Turns.MemoryRule
	if rule == "" {
		rule = prompt.MemoryRule
	}
	out := notesOut{RoomID: room, Chars: total, MaxChars: limits.Notes.MaxChars, SectionMaxChars: limits.Notes.SectionMaxChars,
		Sections: []sectionOut{}, Rule: rule}
	var parts []string
	for _, spec := range prompt.NoteSections {
		if only != "" && spec.Key != only {
			continue
		}
		s := sectionOut{Key: spec.Key, Title: spec.Title, Inject: spec.Inject}
		if r, ok := stored[spec.Key]; ok {
			s.Body, s.Version, s.UpdatedAt = r.Body, r.Version, &r.UpdatedAt
			s.Chars = utf8.RuneCountInString(r.Body)
			if r.Body != "" {
				parts = append(parts, "## "+spec.Title+"\n"+r.Body)
			}
		}
		out.Sections = append(out.Sections, s)
	}
	out.Body = strings.Join(parts, "\n\n")
	return out
}

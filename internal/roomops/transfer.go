package roomops

import (
	"context"
	"errors"
	"fmt"
	"slices"

	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/policy"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/settings"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

// Sections are the note sections a room may have.
var Sections = []string{"preferences", "requests", "work-in-progress", "provided-information", "repeatable-workflows"}

// Transfer is what room import reads and room export writes: the settings and notes of a room,
// in the shape the old connector exports.
type Transfer struct {
	Settings Settings `json:"settings"`
	Notes    []Note   `json:"notes"`
}

// Settings are the settings of a room that move with it. The agent does not: import takes it
// from the command line.
type Settings struct {
	Trigger            *string  `json:"trigger"`
	AgentAliases       []string `json:"agent_aliases"`
	AnonymizeNames     bool     `json:"anonymize_names"`
	AgentsMayInitiate  bool     `json:"agents_may_initiate"`
	AgentsMaySendFiles bool     `json:"agents_may_send_files"`
}

// Note is one section of the notes of a room.
type Note struct {
	Section string `json:"section"`
	Body    string `json:"body"`
	Version int    `json:"version"`
}

// ErrInvalidTransfer is the error of a transfer that Check refuses.
var ErrInvalidTransfer = errors.New("invalid transfer")

// Check refuses a transfer that the database would not take whole. The error is an
// ErrInvalidTransfer.
func (t *Transfer) Check() error {
	if err := t.check(); err != nil {
		return fmt.Errorf("%w: %w", ErrInvalidTransfer, err)
	}
	return nil
}

func (t *Transfer) check() error {
	if t.Settings.Trigger != nil && *t.Settings.Trigger != "all" && *t.Settings.Trigger != "mention" {
		return fmt.Errorf("settings.trigger is %q, want all, mention or null", *t.Settings.Trigger)
	}
	aliases, err := policy.NormalizeAliases(t.Settings.AgentAliases)
	if err != nil {
		return fmt.Errorf("settings.agent_aliases: %w", err)
	}
	t.Settings.AgentAliases = aliases
	seen := map[string]bool{}
	for i, n := range t.Notes {
		switch {
		case !slices.Contains(Sections, n.Section):
			return fmt.Errorf("notes[%d].section is %q, want one of %v", i, n.Section, Sections)
		case seen[n.Section]:
			return fmt.Errorf("notes[%d]: section %s twice", i, n.Section)
		case n.Version < 1:
			return fmt.Errorf("notes[%d].version is %d, want at least 1", i, n.Version)
		}
		seen[n.Section] = true
	}
	return nil
}

// Import replaces the settings and notes of the room with t, and sets its agent. The room's pause
// stays as it is. The settings are written first and the notes in one transaction afterwards; each
// step sets what it replaces, so running the command again after a crash finishes it.
func Import(ctx context.Context, p *pgxpool.Pool, w settings.Writer, roomID, agent string, t Transfer) error {
	if _, err := contract.ParseAgentRef(agent); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	if err := t.Check(); err != nil {
		return err
	}
	trigger := store.Put("")
	if t.Settings.Trigger != nil {
		trigger = store.Put(*t.Settings.Trigger)
	}
	aliases := t.Settings.AgentAliases
	if aliases == nil {
		aliases = []string{}
	}
	if _, err := roomOf(ctx, p, roomID); err != nil {
		return err
	}
	if err := w.PatchRoom(ctx, roomID, store.RoomSettingsPatch{
		Agent: store.Put(agent), Trigger: trigger, AgentAliases: store.Put(aliases),
		AnonymizeNames: store.Put(t.Settings.AnonymizeNames), AgentsMayInitiate: store.Put(t.Settings.AgentsMayInitiate),
		AgentsMaySendFiles: store.Put(t.Settings.AgentsMaySendFiles),
	}, nil); err != nil {
		return fmt.Errorf("import: %w", err)
	}
	return store.InTx(ctx, p, func(tx pgx.Tx) error {
		if _, err := tx.Exec(ctx, "DELETE FROM room_note_sections WHERE room_id = $1", roomID); err != nil {
			return fmt.Errorf("import: %w", err)
		}
		for _, n := range t.Notes {
			if _, err := tx.Exec(ctx, "INSERT INTO room_note_sections (room_id, section, body, version, updated_by) VALUES ($1, $2, $3, $4, 'import')",
				roomID, n.Section, n.Body, n.Version); err != nil {
				return fmt.Errorf("import: %w", err)
			}
		}
		return nil
	})
}

// Export reads the settings and notes of the room.
func Export(ctx context.Context, db store.DB, src settings.Source, roomID string) (Transfer, error) {
	if _, err := roomOf(ctx, db, roomID); err != nil {
		return Transfer{}, err
	}
	snap, err := src.Current(ctx)
	if err != nil {
		return Transfer{}, fmt.Errorf("export: %w", err)
	}
	s := snap.Room(roomID)
	notes, err := store.NoteSections(ctx, db, roomID)
	if err != nil {
		return Transfer{}, fmt.Errorf("export: %w", err)
	}
	t := Transfer{
		Settings: Settings{Trigger: s.Trigger, AgentAliases: s.AgentAliases, AnonymizeNames: s.AnonymizeNames,
			AgentsMayInitiate: s.AgentsMayInitiate, AgentsMaySendFiles: s.AgentsMaySendFiles},
		Notes: []Note{},
	}
	if t.Settings.AgentAliases == nil {
		t.Settings.AgentAliases = []string{}
	}
	for _, sec := range Sections { // in the order of the sections, as the old export
		for _, n := range notes {
			if n.Section == sec {
				t.Notes = append(t.Notes, Note{Section: n.Section, Body: n.Body, Version: n.Version})
			}
		}
	}
	return t, nil
}

// RoomLine is one room of room list.
type RoomLine struct {
	RoomID, Kind, Name, Membership, Agent string
	Paused                                bool
	Session                               string // the active binding, empty without one
}

// List returns every room the connector knows, with its agent, pause and active session.
func List(ctx context.Context, db store.DB, src settings.Source) ([]RoomLine, error) {
	snap, err := src.Current(ctx)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	rows, err := db.Query(ctx, `SELECT r.room_id, COALESCE(r.kind, ''), COALESCE(r.name, ''), r.membership,
			COALESCE(b.session_id::text, '')
		FROM rooms r
		LEFT JOIN bindings b ON b.room_id = r.room_id AND b.released_at IS NULL
		ORDER BY r.room_id`)
	if err != nil {
		return nil, fmt.Errorf("list: %w", err)
	}
	return pgx.CollectRows(rows, func(r pgx.CollectableRow) (RoomLine, error) {
		var l RoomLine
		if err := r.Scan(&l.RoomID, &l.Kind, &l.Name, &l.Membership, &l.Session); err != nil {
			return l, err
		}
		room := snap.Room(l.RoomID)
		if room.Agent != nil {
			l.Agent = *room.Agent
		}
		l.Paused = room.Paused
		return l, nil
	})
}

// IsInput says whether err is a mistake of the command line or of the input rather than a
// failure: an unknown room or marker, or a transfer that Check refuses.
func IsInput(err error) bool {
	return errors.Is(err, ErrUnknownMarker) || errors.Is(err, ErrUnknownRoom) || errors.Is(err, ErrInvalidTransfer)
}

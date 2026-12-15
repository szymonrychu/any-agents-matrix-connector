package store

import (
	"context"
	"errors"
	"fmt"
	"unicode/utf8"

	"github.com/jackc/pgx/v5"
)

// SectionTooLargeError says that a section would be over its cap, NotesTooLargeError that all
// sections of the room together would be, VersionConflictError that the section changed since
// the version the writer read.
type (
	SectionTooLargeError struct {
		Section  string
		Cap, Got int
	}
	NotesTooLargeError   struct{ Cap, Got int }
	VersionConflictError struct{ Expected, Current int }
)

func (e *SectionTooLargeError) Error() string {
	return fmt.Sprintf("section %s: at most %d characters, got %d", e.Section, e.Cap, e.Got)
}

func (e *NotesTooLargeError) Error() string {
	return fmt.Sprintf("all sections: at most %d characters, got %d", e.Cap, e.Got)
}

func (e *VersionConflictError) Error() string {
	return fmt.Sprintf("changed since version %d; current version is %d", e.Expected, e.Current)
}

// NoteSections returns the sections of the room that were ever written.
func NoteSections(ctx context.Context, db DB, roomID string) ([]RoomNoteSection, error) {
	rows, err := db.Query(ctx, "SELECT * FROM room_note_sections WHERE room_id = $1", roomID)
	if err != nil {
		return nil, err
	}
	return pgx.CollectRows(rows, pgx.RowToStructByName[RoomNoteSection])
}

// PutNoteSection replaces the body of one section. Version 0 creates it, any other version has to
// be the current one. Sizes count characters. The caller runs it in a transaction: the lock of
// the room serialises writers, so two writes to different sections cannot pass the total cap
// together. The error is a *SectionTooLargeError, *NotesTooLargeError or *VersionConflictError.
func PutNoteSection(ctx context.Context, tx pgx.Tx, roomID, section, body string, expected int, agent string, sectionCap, totalCap int) (RoomNoteSection, error) {
	size := utf8.RuneCountInString(body)
	if size > sectionCap {
		return RoomNoteSection{}, &SectionTooLargeError{section, sectionCap, size}
	}
	if err := LockRoom(ctx, tx, roomID); err != nil {
		return RoomNoteSection{}, err
	}
	var others int
	if err := tx.QueryRow(ctx, "SELECT COALESCE(sum(char_length(body)), 0)::int FROM room_note_sections WHERE room_id = $1 AND section <> $2",
		roomID, section).Scan(&others); err != nil {
		return RoomNoteSection{}, err
	}
	if others+size > totalCap {
		return RoomNoteSection{}, &NotesTooLargeError{totalCap, others + size}
	}
	query := `
		UPDATE room_note_sections SET body = $3, version = version + 1, updated_at = now(), updated_by = $4
		WHERE room_id = $1 AND section = $2 AND version = $5 RETURNING *`
	if expected == 0 {
		query = `
			INSERT INTO room_note_sections (room_id, section, body, version, updated_by) VALUES ($1, $2, $3, 1, $4)
			ON CONFLICT (room_id, section) DO NOTHING RETURNING *`
	}
	args := []any{roomID, section, body, agent}
	if expected != 0 {
		args = append(args, expected)
	}
	row, err := one[RoomNoteSection](ctx, tx, query, args...)
	if err == nil {
		return row, nil
	}
	if !errors.Is(err, pgx.ErrNoRows) {
		return RoomNoteSection{}, err
	}
	var current int
	err = tx.QueryRow(ctx, "SELECT version FROM room_note_sections WHERE room_id = $1 AND section = $2", roomID, section).Scan(&current)
	if err != nil && !errors.Is(err, pgx.ErrNoRows) {
		return RoomNoteSection{}, err
	}
	return RoomNoteSection{}, &VersionConflictError{expected, current}
}

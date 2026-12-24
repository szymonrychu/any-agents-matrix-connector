package tools

import "github.com/szymonrychu/any-agents-matrix-connector/internal/contract"

// The refusal codes of the chat tools. An agent sees one as the code of an error result; every
// refusal is silent in the chat.
const (
	codeRoomNotAllowed    = "room_not_allowed"
	codeRoomBound         = "room_bound"
	codeRoomNotAuthorised = "room_not_authorised"
	codeSessionBound      = "session_bound"
	codeRoomUnbound       = "room_unbound"
	codeRoomPaused        = "room_paused"
	codeTurnEnded         = "turn_ended"
	codeRateLimited       = "rate_limited"
	codeRoomChunkLimit    = "room_chunk_limit"
	codeBadReference      = "bad_reference"
	codeInvalidKey        = "invalid_key"
	codeInvalidText       = "invalid_text"
	codeInvalidRequest    = "invalid_request"
	codePseudonym         = "pseudonym_disclosed"
	codeSectionTooLarge   = "section_too_large"
	codeNotesTooLarge     = "notes_too_large"
	codeVersionConflict   = "version_conflict"
)

func refusal(code, message string) *contract.ToolError {
	return &contract.ToolError{Code: code, Message: message}
}

// unusableReference answers every reference that is unknown, of another session, of another room
// or of a kind that cannot be answered, with the same words: no probing of other rooms.
func unusableReference(field string) *contract.ToolError {
	return refusal(codeBadReference, field+": not a message id (m<n> or s<n>) this session can reference")
}

// fromPolicy turns the reason of the send policy into a refusal code.
func fromPolicy(reason string) *contract.ToolError {
	switch reason {
	case codeRoomPaused:
		return refusal(codeRoomPaused, "room: paused, agents may not post until it is resumed")
	default:
		return refusal(codeRoomNotAllowed, "room: not allowed for agent sends")
	}
}

package config

import (
	"os"
	"slices"
)

// removed are the variables that the MatrixConnector object replaced (the list of
// any-agents-matrix-connector.movedSettings in the chart).
var removed = []string{
	"MATRIX_DEFAULT_POLICY", "MATRIX_GROUP_TRIGGER", "MATRIX_OWNER_ROOM", "MATRIX_RUN_TIMEOUT_SECONDS",
	"MATRIX_MAX_NEW_SESSIONS", "MATRIX_MAX_QUEUED_PER_ROOM", "MATRIX_MAX_INBOUND_CHARS", "MATRIX_REPLY_CHUNK_CHARS",
	"MATRIX_MEDIA_MENTION_WINDOW_SECONDS", "MATRIX_ROOM_MEMORY_RULE", "MATRIX_AGENT_RATE_PER_MINUTE",
	"MATRIX_AGENT_ROOM_CHUNKS_PER_HOUR", "MATRIX_ROOM_REQUESTS_PER_HOUR", "MATRIX_AGENT_ATTACHMENT_REQUESTS_PER_10MIN",
	"MATRIX_AGENT_FILES_PER_SEND", "MATRIX_AGENT_IMAGE_MAX_BYTES", "MATRIX_AGENT_FILE_MAX_BYTES",
	"MATRIX_AGENT_ROOM_FILE_BYTES_PER_HOUR", "MATRIX_INBOUND_MEDIA_MAX_BYTES", "MATRIX_INBOUND_ATTACH_MAX_BYTES",
	"MATRIX_INBOUND_IMAGE_MAX_EDGE", "MATRIX_INBOUND_IMAGE_MAX_PIXELS", "MATRIX_ROOM_NOTES_MAX_CHARS",
	"MATRIX_ROOM_NOTES_SECTION_MAX_CHARS", "MATRIX_HISTORY_CRAWL_MAX_EVENTS", "MATRIX_RETENTION_DAYS",
}

// RemovedSet returns the names of the removed variables that are still set, sorted. They have no
// effect any more.
func RemovedSet() []string {
	var out []string
	for _, name := range removed {
		if _, ok := os.LookupEnv(name); ok {
			out = append(out, name)
		}
	}
	slices.Sort(out)
	return out
}

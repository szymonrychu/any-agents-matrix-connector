package v1alpha1

import (
	"crypto/sha256"
	"encoding/hex"
	"strings"
)

// RoomName is the object name of the MatrixRoom of a room id: room-<h>. A second create of the same
// room then fails with AlreadyExists instead of making a duplicate.
func RoomName(roomID string) string { return "room-" + hash(roomID) }

// RuleName is the object name of a MatrixAccessRule: <allow|deny>-<kind in lower case>-<h>.
func RuleName(list Policy, kind RuleKind, value string) string {
	return strings.ToLower(string(list)) + "-" + strings.ToLower(string(kind)) + "-" + hash(value)
}

// hash is the first 12 hex digits of the SHA-256 of s.
func hash(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:])[:12]
}

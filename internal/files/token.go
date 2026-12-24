package files

import (
	"crypto/hmac"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"strings"
	"time"
)

// Strict: without it a change of the unused bits of the last character would still decode.
var encoding = base64.RawURLEncoding.Strict()

var errBadAddress = errors.New("files: bad address")

// address is all that is known of an upload: nothing is stored before the file arrives.
type address struct {
	ID        string    `json:"i"`
	Namespace string    `json:"n"`
	Room      string    `json:"r"` // the room object
	RoomID    string    `json:"m"` // its Matrix room when the address was made
	Name      string    `json:"f"`
	Text      string    `json:"t,omitempty"`
	ReplyTo   string    `json:"p,omitempty"`
	Ends      time.Time `json:"e"`
}

func (f *Files) sign(a address) string {
	payload, _ := json.Marshal(a) // strings and a time of this century cannot fail
	return encoding.EncodeToString(payload) + "." + encoding.EncodeToString(f.mac(payload))
}

func (f *Files) open(token string) (address, error) {
	head, tail, _ := strings.Cut(token, ".")
	payload, err := encoding.DecodeString(head)
	if err != nil {
		return address{}, errBadAddress
	}
	sum, err := encoding.DecodeString(tail)
	if err != nil || !hmac.Equal(sum, f.mac(payload)) {
		return address{}, errBadAddress
	}
	var a address
	if err := json.Unmarshal(payload, &a); err != nil {
		return address{}, errBadAddress
	}
	return a, nil
}

func (f *Files) mac(payload []byte) []byte {
	h := hmac.New(sha256.New, f.key)
	_, _ = h.Write(payload)
	return h.Sum(nil)
}

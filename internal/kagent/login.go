package kagent

import (
	"encoding/base64"
	"encoding/json"
	"strconv"
	"time"
)

// ownerHeader is the fixed header of the unsigned login token (D14, owner's decision).
const ownerHeader = `{"alg":"none","typ":"JWT"}`

// OwnerToken returns the login the connector sends to kagent: an unsigned JWT for the owner,
// valid for one hour. kagent reads its claims without checking a signature, so a new one is made
// for each call.
func OwnerToken(issuer, subject string, now time.Time) string {
	claims, err := json.Marshal(map[string]any{
		"iss": issuer,
		"sub": subject,
		"iat": now.Unix(),
		"exp": now.Add(time.Hour).Unix(),
	})
	if err != nil { // a map of strings and integers always marshals
		panic("kagent: owner claims: " + strconv.Quote(err.Error()))
	}
	enc := base64.RawURLEncoding
	return enc.EncodeToString([]byte(ownerHeader)) + "." + enc.EncodeToString(claims) + "."
}

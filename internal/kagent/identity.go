package kagent

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"strings"

	"github.com/google/uuid"
	"google.golang.org/grpc/metadata"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/contract"
	apiv1 "github.com/szymonrychu/any-agents-matrix-connector/internal/kagent/gen/kagent/api/v1"
)

// ResolveIdentity asks kagent who is behind a tool call. authorization is the header value as the
// tool call carried it; the connector sends no login of its own on this call.
func (c *Client) ResolveIdentity(ctx context.Context, authorization string) (contract.Caller, error) {
	ctx, done := c.withTimeout(metadata.AppendToOutgoingContext(ctx, "authorization", authorization), callTimeout)
	defer done()
	res, err := c.identity.ResolveAgentIdentity(ctx, &apiv1.ResolveAgentIdentityRequest{})
	if err != nil {
		// Only two answers are possible: kagent does not know the token, or it could not say.
		err = c.grpcErr(ctx, err, true)
		if !errors.Is(err, contract.ErrUnauthenticated) {
			err = fmt.Errorf("%w: %v", contract.ErrUnavailable, err)
		}
		return contract.Caller{}, err
	}
	session, err := uuid.Parse(res.GetSessionId())
	ref := contract.AgentRef{Namespace: res.GetAgent().GetNamespace(), Name: res.GetAgent().GetName()}
	if err != nil || ref.Namespace == "" || ref.Name == "" {
		return contract.Caller{}, fmt.Errorf("%w: incomplete identity", contract.ErrUnauthenticated)
	}
	return contract.Caller{Agent: ref, SessionID: session}, nil
}

type authenticator struct {
	k        contract.Kagent
	audience string
}

// NewAuthenticator returns the Authenticator of the tool port: kagent says which agent and session
// own the token, the token must also be meant for audience (kagent does not check that).
//
// It panics on an empty audience: a check against nothing would let every token through.
func NewAuthenticator(k contract.Kagent, audience string) contract.Authenticator {
	if audience == "" {
		panic("kagent: NewAuthenticator needs an audience")
	}
	return &authenticator{k: k, audience: audience}
}

func (a *authenticator) Authenticate(r *http.Request) (contract.Caller, error) {
	header := r.Header.Get("Authorization")
	token, ok := strings.CutPrefix(header, "Bearer ")
	if !ok || strings.Count(token, ".") != 2 {
		return contract.Caller{}, contract.ErrUnauthenticated
	}
	caller, err := a.k.ResolveIdentity(r.Context(), header)
	if err != nil {
		return contract.Caller{}, err
	}
	if !hasAudience(token, a.audience) {
		return contract.Caller{}, fmt.Errorf("%w: token is not meant for this service", contract.ErrUnauthenticated)
	}
	return caller, nil
}

// hasAudience reads aud from a token kagent has already verified.
func hasAudience(token, audience string) bool {
	payload, err := base64.RawURLEncoding.DecodeString(strings.Split(token, ".")[1])
	if err != nil {
		return false
	}
	var claims struct {
		Aud json.RawMessage `json:"aud"`
	}
	if json.Unmarshal(payload, &claims) != nil {
		return false
	}
	var one string
	if json.Unmarshal(claims.Aud, &one) == nil {
		return one == audience
	}
	var many []string
	if json.Unmarshal(claims.Aud, &many) != nil {
		return false
	}
	for _, a := range many {
		if a == audience {
			return true
		}
	}
	return false
}

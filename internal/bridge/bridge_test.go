package bridge_test

import (
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/bridge/fakebridge"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

const (
	botID = "@bot:example.com"
	token = "syt_bridge_secret_token"
)

func rig(t *testing.T) (*bridge.Client, *fakebridge.Bridge) {
	t.Helper()
	f := fakebridge.New(t, botID, token)
	return bridge.New(config.Bridge{ProvisioningURL: f.URL, UserID: botID, AccessToken: config.Secret(token)}), f
}

func TestWhoami_PassesUserIDAndBearer(t *testing.T) {
	c, f := rig(t)
	f.Whoami = map[string]any{"management_room": "!mgmt:example.com", "logins": []any{}}
	who, err := c.Whoami(t.Context())
	if err != nil || who.ManagementRoom != "!mgmt:example.com" {
		t.Fatal(who, err)
	}
	r := f.Requests()
	if len(r) != 1 || r[0].Method != "GET" || r[0].Path != "/v3/whoami" || r[0].UserID != botID || r[0].Authorization != "Bearer "+token {
		t.Errorf("requests = %+v", r)
	}
}

func TestSearchUsers_ParsesResults(t *testing.T) {
	c, f := rig(t)
	f.Search["Jane"] = []map[string]any{
		{"id": "100", "name": "Jane Doe", "mxid": "@facebook_100:example.com", "dm_room_mxid": "!dm:example.com"},
		{"id": "200", "name": "Jane D"},
	}
	found, err := c.SearchUsers(t.Context(), "Jane")
	want := []bridge.User{
		{ID: "100", Name: "Jane Doe", MXID: "@facebook_100:example.com", DMRoom: "!dm:example.com"},
		{ID: "200", Name: "Jane D"},
	}
	if err != nil || len(found) != 2 || found[0] != want[0] || found[1] != want[1] {
		t.Fatalf("found = %+v %v", found, err)
	}
	r := f.Requests()[0]
	if r.Method != "POST" || r.Path != "/v3/search_users" || r.UserID != botID || r.Body != `{"query":"Jane"}` {
		t.Errorf("request = %+v", r)
	}
	if none, err := c.SearchUsers(t.Context(), "x"); err != nil || len(none) != 0 {
		t.Errorf("no results = %v %v", none, err)
	}
}

func TestCreateDM_ReturnsRoom(t *testing.T) {
	c, f := rig(t)
	f.DMs["100"] = map[string]any{"id": "100", "name": "Jane", "mxid": "@facebook_100:example.com", "dm_room_mxid": "!new:example.com"}
	f.DMStatus = http.StatusCreated
	u, err := c.CreateDM(t.Context(), "100")
	if err != nil || u != (bridge.User{ID: "100", Name: "Jane", MXID: "@facebook_100:example.com", DMRoom: "!new:example.com"}) {
		t.Fatal(u, err)
	}
	r := f.Requests()[0]
	if r.Method != "POST" || r.Path != "/v3/create_dm/100" || r.UserID != botID {
		t.Errorf("request = %+v", r)
	}
	f.DMs["101"] = map[string]any{"id": "101", "dm_room_mxid": "!old:example.com"}
	f.DMStatus = http.StatusOK
	if u, err := c.CreateDM(t.Context(), "101"); err != nil || u.DMRoom != "!old:example.com" {
		t.Errorf("existing = %+v %v", u, err)
	}
}

func TestCreateDM_EscapesTheID(t *testing.T) {
	c, f := rig(t)
	_, _ = c.CreateDM(t.Context(), "1/../2")
	if p := f.Requests()[0].RawPath; p != "/v3/create_dm/1%2F..%2F2" {
		t.Errorf("path = %q", p)
	}
}

func TestNotFound_IsBridgeError(t *testing.T) {
	c, _ := rig(t)
	_, err := c.CreateDM(t.Context(), "1")
	var be *bridge.Error
	if !errors.As(err, &be) || be.Status != 404 || be.Code != "M_NOT_FOUND" || bridge.IsUnavailable(err) {
		t.Errorf("err = %v", err)
	}
}

func TestServerError_IsUnavailable(t *testing.T) {
	c, f := rig(t)
	f.Down = true
	_, err := c.SearchUsers(t.Context(), "x")
	var be *bridge.Error
	if !errors.As(err, &be) || be.Status != 502 || !bridge.IsUnavailable(err) {
		t.Errorf("err = %v", err)
	}
}

func TestTransportError_IsUnavailableAndHidesSecret(t *testing.T) {
	srv := httptest.NewServer(http.NotFoundHandler())
	srv.Close()
	c := bridge.New(config.Bridge{ProvisioningURL: srv.URL + "/" + token, UserID: botID, AccessToken: config.Secret(token)})
	_, err := c.Whoami(t.Context())
	if !bridge.IsUnavailable(err) {
		t.Fatalf("err = %v", err)
	}
	if strings.Contains(fmt.Sprintf("%v %+v %#v", err, err, err), token) {
		t.Errorf("the secret is in the error: %v", err)
	}
}

func TestSecret_NotInErrorsOrPrints(t *testing.T) {
	c, f := rig(t)
	f.Fail = &fakebridge.Failure{Status: 400, Code: "M_BAD_JSON", Message: "bad token " + token}
	_, err := c.SearchUsers(t.Context(), "x")
	if err == nil {
		t.Fatal("no error")
	}
	for _, text := range []string{err.Error(), fmt.Sprintf("%+v %#v", err, err), fmt.Sprintf("%v %+v %#v", c, c, c)} {
		if strings.Contains(text, token) {
			t.Errorf("the secret is in %q", text)
		}
	}
}

func TestRedirect_NotFollowedWithTheSecret(t *testing.T) {
	var followed int
	other := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		followed++
		if r.Header.Get("Authorization") != "" {
			t.Error("the secret went to the redirect target")
		}
	}))
	t.Cleanup(other.Close)
	f := fakebridge.New(t, botID, token)
	f.RedirectTo = other.URL
	c := bridge.New(config.Bridge{ProvisioningURL: f.URL, UserID: botID, AccessToken: config.Secret(token)})
	_, err := c.Whoami(t.Context())
	var be *bridge.Error
	if !errors.As(err, &be) || be.Status != http.StatusTemporaryRedirect {
		t.Errorf("err = %v", err)
	}
	if followed != 0 {
		t.Errorf("the redirect was followed %d times", followed)
	}
}

func TestNotConfigured(t *testing.T) {
	c := bridge.New(config.Bridge{UserID: botID, AccessToken: config.Secret(token)})
	if c.Configured() {
		t.Error("a client without an address is configured")
	}
	if _, err := c.SearchUsers(t.Context(), "x"); !errors.Is(err, bridge.ErrNotConfigured) {
		t.Errorf("err = %v", err)
	}
}

func TestWrongToken_Refused(t *testing.T) {
	f := fakebridge.New(t, botID, token)
	c := bridge.New(config.Bridge{ProvisioningURL: f.URL, UserID: botID, AccessToken: "other"})
	_, err := c.Whoami(t.Context())
	var be *bridge.Error
	if !errors.As(err, &be) || be.Status != 401 {
		t.Errorf("err = %v", err)
	}
}

func TestBridgeText_IsLimited(t *testing.T) {
	c, f := rig(t)
	long := strings.Repeat("x", 5000)
	f.Search["Jane"] = []map[string]any{{"id": "100", "name": long, "mxid": long, "dm_room_mxid": long}, {"id": long, "name": "Too long id"}}
	if _, err := c.SearchUsers(t.Context(), "Jane"); err == nil {
		t.Error("an id of 5000 characters was accepted")
	}
	f.Search["Jane"] = f.Search["Jane"][:1]
	found, err := c.SearchUsers(t.Context(), "Jane")
	if err != nil || len([]rune(found[0].Name)) != bridge.MaxName || len(found[0].MXID) > 255 || len(found[0].DMRoom) > 255 {
		t.Fatalf("found = %d %v", len(found[0].Name), err)
	}
	f.Fail = &fakebridge.Failure{Status: 400, Code: long, Message: long}
	_, err = c.SearchUsers(t.Context(), "Jane")
	var be *bridge.Error
	if !errors.As(err, &be) || len(be.Code) > 64 || len(be.Message) > 200 {
		t.Errorf("err = %v", err)
	}
}

func TestBridgeText_ClipKeepsMultibyteCharacters(t *testing.T) {
	c, f := rig(t)
	name := strings.Repeat("\u00e9", 300) // 600 bytes
	f.Search["x"] = []map[string]any{{"id": "1", "name": name}}
	found, err := c.SearchUsers(t.Context(), "x")
	if err != nil || found[0].Name != strings.Repeat("\u00e9", bridge.MaxName) {
		t.Errorf("name = %d runes %v", len([]rune(found[0].Name)), err)
	}
}

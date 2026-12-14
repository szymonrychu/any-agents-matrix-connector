package config_test

import (
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
)

const (
	token    = "syt_super_secret_token_value"
	password = "super-secret-db-password"
)

// required holds a value for every setting without a default.
var required = map[string]string{
	"DATABASE_URL":          "postgres://connector:" + password + "@db.example.com/connector",
	"MATRIX_HOMESERVER_URL": "https://matrix.example.com/",
	"MATRIX_USER_ID":        "@bot:example.com",
	"MATRIX_ACCESS_TOKEN":   token,
	"KAGENT_URL":            "http://kagent.example.com:8083",
	"KAGENT_OWNER_ISSUER":   "https://login.example.com/realms/main",
	"KAGENT_OWNER_SUBJECT":  "owner-subject",
	"TOOLS_PUBLIC_URL":      "http://connector.example.com:8080",
	"PAGE_PUBLIC_URL":       "https://kagent.example.com/matrix",
	"PAGE_OIDC_ISSUER":      "https://login.example.com/realms/main",
}

// setenv gives the process exactly the required settings plus the changes; an empty value unsets.
func setenv(t *testing.T, changes map[string]string) {
	t.Helper()
	for _, kv := range os.Environ() {
		name, _, _ := strings.Cut(kv, "=")
		for _, prefix := range []string{"MATRIX_", "KAGENT_", "TOOLS_", "PAGE_", "METRICS_", "DATABASE_"} {
			if strings.HasPrefix(name, prefix) {
				t.Setenv(name, "") // restores the value after the test
				_ = os.Unsetenv(name)
			}
		}
	}
	for _, m := range []map[string]string{required, changes} {
		for name, value := range m {
			t.Setenv(name, value)
			if value == "" {
				_ = os.Unsetenv(name)
			}
		}
	}
}

func load(t *testing.T, changes map[string]string) config.Config {
	t.Helper()
	setenv(t, changes)
	cfg, err := config.Load()
	if err != nil {
		t.Fatal(err)
	}
	return cfg
}

func TestConfig_Defaults(t *testing.T) {
	cfg := load(t, nil)
	pattern := cfg.Matrix.PuppetPattern
	if pattern == nil || pattern.String() != `^@facebook_(?P<id>[0-9]+):` {
		t.Fatalf("PuppetPattern = %v", pattern)
	}
	identity := config.Identity{UserID: "@bot:example.com", PuppetPattern: pattern}
	policy := config.RoomPolicy{DefaultPolicy: "deny", GroupTrigger: "mention"}
	limits := config.InboundLimits{
		InboundMaxBytes:       26214400,
		InboundImageMaxEdge:   2576,
		InboundImageMaxPixels: 16000000,
		InboundAttachMaxBytes: 6291456,
	}
	want := config.Config{
		Service: config.Service{
			DatabaseURL:   config.Secret(required["DATABASE_URL"]),
			LogLevel:      slog.LevelInfo,
			ShutdownGrace: 20 * time.Second,
		},
		Matrix: config.Matrix{
			Identity:          identity,
			HomeserverURL:     "https://matrix.example.com",
			AccessToken:       token,
			DeviceID:          "agents-matrix-connector",
			SyncTimeout:       30 * time.Second,
			MaxInboundChars:   8000,
			BackfillMaxEvents: 500,
		},
		Policy: config.Policy{
			Identity:           identity,
			RoomPolicy:         policy,
			MaxQueuedPerRoom:   20,
			MediaMentionWindow: 120 * time.Second,
		},
		Kagent: config.Kagent{
			URL:          "http://kagent.example.com:8083",
			OwnerIssuer:  "https://login.example.com/realms/main",
			OwnerSubject: "owner-subject",
			SendTimeout:  90 * time.Second,
		},
		Turns: config.Turns{Identity: identity, InboundLimits: limits, MaxNewSessions: 3, RunTimeout: 1800 * time.Second, ReplyChunkChars: 4000},
		Tools: config.Tools{
			Identity:             identity,
			RoomPolicy:           policy,
			Addr:                 ":8080",
			Audience:             "kagent-matrix-connector",
			ReplyChunkChars:      4000,
			RatePerMinute:        20,
			RoomChunksPerHour:    60,
			NotesMaxChars:        20000,
			NotesSectionMaxChars: 4000,
		},
		Files: config.Files{
			Identity:                    identity,
			InboundLimits:               limits,
			PublicURL:                   "http://connector.example.com:8080",
			InlineMaxBytes:              5242880,
			FilesPerSend:                4,
			ImageMaxBytes:               8000000,
			FileMaxBytes:                25000000,
			RoomFileBytesPerHour:        209715200,
			AttachmentRequestsPer10Mins: 10,
		},
		History: config.History{
			Identity:        identity,
			RoomPolicy:      policy,
			CrawlMaxEvents:  2000,
			MaxInboundChars: 8000,
			RetentionDays:   30,
		},
		Bridge: config.Bridge{UserID: "@bot:example.com", AccessToken: token},
		RoomRequests: config.RoomRequests{
			Identity:      identity,
			PerHour:       10,
			PagePublicURL: "https://kagent.example.com/matrix/",
		},
		Page: config.Page{
			Identity:      identity,
			RoomPolicy:    policy,
			Addr:          ":8081",
			PublicURL:     "https://kagent.example.com/matrix/",
			OIDCIssuer:    "https://login.example.com/realms/main",
			OIDCClient:    "kagent",
			OIDCGroup:     "kagent",
			HomeserverURL: "https://matrix.example.com",
			SyncTimeout:   30 * time.Second,
		},
		Metrics: config.Metrics{Addr: ":9090"},
	}
	// Every part has compiled its own copy of the pattern.
	for _, id := range []*config.Identity{&cfg.Matrix.Identity, &cfg.Policy.Identity, &cfg.Turns.Identity,
		&cfg.Tools.Identity, &cfg.Files.Identity, &cfg.History.Identity, &cfg.RoomRequests.Identity, &cfg.Page.Identity} {
		if id.PuppetPattern.String() != pattern.String() {
			t.Fatalf("pattern %q differs from %q", id.PuppetPattern, pattern)
		}
		id.PuppetPattern = pattern
	}
	if !reflect.DeepEqual(cfg, want) {
		t.Fatalf("defaults:\n got %+v\nwant %+v", cfg, want)
	}
}

func TestConfig_FirstStepDefaults(t *testing.T) {
	cfg := load(t, nil)
	if cfg.Kagent.SendTimeout != 90*time.Second || cfg.Files.InlineMaxBytes != 5242880 {
		t.Fatalf("send timeout %s, inline limit %d; want 90s and 5242880", cfg.Kagent.SendTimeout, cfg.Files.InlineMaxBytes)
	}
}

func TestConfig_ValuesFromEnvironment(t *testing.T) {
	cfg := load(t, map[string]string{
		"MATRIX_SELF_IDENTITIES":          " @ghost:example.com , ,@second:example.com",
		"MATRIX_BRIDGE_BOTS":              "@bridge:example.com",
		"MATRIX_ANONYMIZE_ADMINS":         "@admin:example.com,1000001",
		"MATRIX_RUN_TIMEOUT_SECONDS":      "600",
		"MATRIX_SYNC_TIMEOUT_SECONDS":     "5",
		"MATRIX_SHUTDOWN_GRACE_SECONDS":   "2.5",
		"MATRIX_OWNER_ROOM":               "!owner:example.com",
		"MATRIX_BRIDGE_PROVISIONING_URL":  "http://bridge.example.com/_matrix/provision/",
		"MATRIX_LOG_LEVEL":                "warning",
		"MATRIX_ROOM_MEMORY_RULE":         "Remember, always.",
		"KAGENT_SEND_TIMEOUT":             "2m",
		"MATRIX_HISTORY_CRAWL_MAX_EVENTS": "0",
	})
	if got := cfg.Turns.SelfIDs(); !slices.Equal(got, []string{"@bot:example.com", "@ghost:example.com", "@second:example.com"}) {
		t.Errorf("SelfIDs = %v", got)
	}
	if got := cfg.Policy.AnonymizeAdmins; !slices.Equal(got, []string{"@admin:example.com", "1000001"}) {
		t.Errorf("AnonymizeAdmins = %v", got)
	}
	if got := cfg.Matrix.BridgeBots; !slices.Equal(got, []string{"@bridge:example.com"}) {
		t.Errorf("BridgeBots = %v", got)
	}
	got := []any{cfg.Turns.RunTimeout, cfg.Matrix.SyncTimeout, cfg.ShutdownGrace, cfg.RoomRequests.OwnerRoom,
		cfg.Bridge.ProvisioningURL, cfg.LogLevel, cfg.Turns.MemoryRule, cfg.Tools.MemoryRule, cfg.Kagent.SendTimeout, cfg.History.CrawlMaxEvents}
	want := []any{10 * time.Minute, 5 * time.Second, 2500 * time.Millisecond, "!owner:example.com",
		"http://bridge.example.com/_matrix/provision", slog.LevelWarn, "Remember, always.", "Remember, always.", 2 * time.Minute, 0}
	if !reflect.DeepEqual(got, want) {
		t.Errorf("got  %v\nwant %v", got, want)
	}
}

func TestIdentity_FacebookID(t *testing.T) {
	const pattern = `^@facebook_(?P<id>[0-9]+):`
	for _, tc := range []struct{ name, pattern, userID, want string }{
		{"bridged person", pattern, "@facebook_1000001:example.com", "1000001"},
		{"other person", pattern, "@alice:example.com", ""},
		{"bridge bot", pattern, "@facebookbot:example.com", ""},
		{"no server", pattern, "@facebook_1", ""},
		{"another server", pattern, "@facebook_1000001:evil.example.com", ""},
		{"server that only starts like the own one", pattern, "@facebook_1:example.com.evil.example.com", ""},
		// The pattern must cover the whole "@localpart:"; a prefix match is not enough.
		{"loose pattern", `@facebook_(?P<id>[0-9]+)`, "@facebook_1x:example.com", ""},
		{"only a later alternative covers it", `@facebook_[0-9]|@facebook_(?P<id>[0-9]+):`, "@facebook_1000001:example.com", "1000001"},
		{"loose pattern in the middle", `facebook_(?P<id>[0-9]+):`, "@xfacebook_1:example.com", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			cfg := load(t, map[string]string{"MATRIX_PUPPET_PATTERN": tc.pattern})
			if got := cfg.Policy.FacebookID(tc.userID); got != tc.want {
				t.Errorf("FacebookID(%q) = %q, want %q", tc.userID, got, tc.want)
			}
		})
	}
}

func TestConfig_AccessTokenFileWins(t *testing.T) {
	path := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(path, []byte("from-file\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	cfg := load(t, map[string]string{"MATRIX_ACCESS_TOKEN_FILE": path})
	if cfg.Matrix.AccessToken.Value() != "from-file" || cfg.Bridge.AccessToken.Value() != "from-file" {
		t.Fatal("the token of the file was not used")
	}
}

func TestConfig_BadValuesNameTheVariable(t *testing.T) {
	for name, bad := range map[string][]string{
		"MATRIX_HOMESERVER_URL":                      {"matrix.example.com", "ftp://matrix.example.com"},
		"MATRIX_USER_ID":                             {"bot", "@bot"},
		"MATRIX_SELF_IDENTITIES":                     {"@ok:example.com,nope"},
		"MATRIX_BRIDGE_BOTS":                         {"nope"},
		"MATRIX_ANONYMIZE_ADMINS":                    {"nope", "12a"},
		"MATRIX_PUPPET_PATTERN":                      {"^@x_([0-9]+):", "^@x_(?P<id>"},
		"MATRIX_OWNER_ROOM":                          {"@alice:example.com"},
		"MATRIX_DEFAULT_POLICY":                      {"maybe"},
		"MATRIX_GROUP_TRIGGER":                       {"sometimes"},
		"MATRIX_LOG_LEVEL":                           {"loud"},
		"MATRIX_BRIDGE_PROVISIONING_URL":             {"nope"},
		"MATRIX_ACCESS_TOKEN_FILE":                   {"/does/not/exist"},
		"MATRIX_MAX_NEW_SESSIONS":                    {"0", "many"},
		"MATRIX_MAX_QUEUED_PER_ROOM":                 {"0"},
		"MATRIX_MAX_INBOUND_CHARS":                   {"99"},
		"MATRIX_REPLY_CHUNK_CHARS":                   {"99", "20001"},
		"MATRIX_RUN_TIMEOUT_SECONDS":                 {"59"},
		"MATRIX_SYNC_TIMEOUT_SECONDS":                {"0", "121", "soon"},
		"MATRIX_RETENTION_DAYS":                      {"0"},
		"MATRIX_BACKFILL_MAX_EVENTS":                 {"0"},
		"MATRIX_HISTORY_CRAWL_MAX_EVENTS":            {"-1"},
		"MATRIX_AGENT_RATE_PER_MINUTE":               {"0"},
		"MATRIX_AGENT_ROOM_CHUNKS_PER_HOUR":          {"0"},
		"MATRIX_ROOM_REQUESTS_PER_HOUR":              {"0"},
		"MATRIX_ROOM_NOTES_MAX_CHARS":                {"99", "32001"},
		"MATRIX_ROOM_NOTES_SECTION_MAX_CHARS":        {"99", "20001"}, // at most MATRIX_ROOM_NOTES_MAX_CHARS
		"MATRIX_INBOUND_MEDIA_MAX_BYTES":             {"0"},
		"MATRIX_INBOUND_IMAGE_MAX_EDGE":              {"0"},
		"MATRIX_INBOUND_IMAGE_MAX_PIXELS":            {"0"},
		"MATRIX_INBOUND_ATTACH_MAX_BYTES":            {"0"},
		"MATRIX_MEDIA_MENTION_WINDOW_SECONDS":        {"0"},
		"MATRIX_AGENT_FILES_PER_SEND":                {"0"},
		"MATRIX_AGENT_IMAGE_MAX_BYTES":               {"0"},
		"MATRIX_AGENT_FILE_MAX_BYTES":                {"0"},
		"MATRIX_AGENT_ROOM_FILE_BYTES_PER_HOUR":      {"0"},
		"MATRIX_AGENT_ATTACHMENT_REQUESTS_PER_10MIN": {"0"},
		"KAGENT_URL":                                 {"nope"},
		"KAGENT_SEND_TIMEOUT":                        {"0s", "90"},
		"TOOLS_PUBLIC_URL":                           {"nope"},
		"TOOLS_INLINE_MAX_BYTES":                     {"0"},
		"PAGE_PUBLIC_URL":                            {"nope"},
		"PAGE_OIDC_ISSUER":                           {"nope"},
	} {
		for _, value := range bad {
			t.Run(name+"="+value, func(t *testing.T) {
				setenv(t, map[string]string{name: value})
				_, err := config.Load()
				var ce *config.Error
				if !errors.As(err, &ce) {
					t.Fatalf("err = %v, want *config.Error", err)
				}
				if len(ce.Problems) != 1 || ce.Problems[name] == "" {
					t.Fatalf("problems = %v, want only %s", ce.Problems, name)
				}
			})
		}
	}
}

func TestConfig_MissingVariablesAreAllNamed(t *testing.T) {
	setenv(t, nil)
	for name := range required {
		_ = os.Unsetenv(name)
	}
	t.Setenv("KAGENT_URL", "") // set but empty counts as missing
	_, err := config.Load()
	var ce *config.Error
	if !errors.As(err, &ce) {
		t.Fatalf("err = %v, want *config.Error", err)
	}
	for name := range required {
		if ce.Problems[name] != "required" || !strings.Contains(err.Error(), name+": required") {
			t.Errorf("%s: problem %q in %q, want required", name, ce.Problems[name], err)
		}
	}
	if len(ce.Problems) != len(required) {
		t.Errorf("problems = %v, want exactly the required variables", ce.Problems)
	}
}

func TestConfig_SecretsNeverPrinted(t *testing.T) {
	cfg := load(t, nil)
	asJSON, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal(err)
	}
	var log strings.Builder
	slog.New(slog.NewJSONHandler(&log, nil)).Info("x", "cfg", cfg, "token", cfg.Matrix.AccessToken)
	slog.New(slog.NewTextHandler(&log, nil)).Info("x", "cfg", cfg, "token", cfg.Matrix.AccessToken)
	texts := []string{string(asJSON), log.String(), fmt.Sprint(cfg), fmt.Sprint(cfg.DatabaseURL)}
	for _, verb := range []string{"%+v", "%#v", "%v", "%s", "%q", "%x", "%d"} {
		texts = append(texts, fmt.Sprintf(verb, cfg), fmt.Sprintf(verb, cfg.Matrix.AccessToken))
	}
	// Errors name the variable, never the value.
	setenv(t, map[string]string{"MATRIX_DEFAULT_POLICY": "maybe"})
	_, err = config.Load()
	if err == nil {
		t.Fatal("a bad policy was accepted")
	}
	texts = append(texts, err.Error(), fmt.Sprintf("%+v %#v", err, err))
	for _, text := range texts {
		for _, secret := range []string{token, password, fmt.Sprintf("%x", token), fmt.Sprintf("%x", password)} {
			if strings.Contains(text, secret) {
				t.Fatalf("a secret is printed in %q", text)
			}
		}
	}
	if cfg.Matrix.AccessToken.Value() != token || !strings.Contains(cfg.DatabaseURL.Value(), password) {
		t.Fatal("Value does not return the secret")
	}
}

func TestLoadDatabaseURL_NeedsNothingElse(t *testing.T) {
	setenv(t, nil)
	for name := range required {
		if name != "DATABASE_URL" {
			_ = os.Unsetenv(name)
		}
	}
	got, err := config.LoadDatabaseURL()
	if err != nil || got.Value() != required["DATABASE_URL"] {
		t.Fatalf("err = %v, or not the value of DATABASE_URL", err)
	}
	_ = os.Unsetenv("DATABASE_URL")
	_, err = config.LoadDatabaseURL()
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Problems["DATABASE_URL"] != "required" {
		t.Fatalf("err = %v, want DATABASE_URL: required", err)
	}
}

// The same variable may feed several parts of Config; they must agree on default and limits.
func TestConfig_OneDefinitionPerVariable(t *testing.T) {
	seen := map[string]string{}
	var walk func(reflect.Type)
	walk = func(typ reflect.Type) {
		for f := range typ.Fields() {
			name, _, _ := strings.Cut(f.Tag.Get("env"), ",")
			if name == "" {
				if f.Type.Kind() == reflect.Struct {
					walk(f.Type)
				}
				continue
			}
			if tag, ok := seen[name]; ok && tag != string(f.Tag) {
				t.Errorf("%s is defined twice: `%s` and `%s`", name, tag, f.Tag)
			}
			seen[name] = string(f.Tag)
		}
	}
	walk(reflect.TypeFor[config.Config]())
	if len(seen) < 50 {
		t.Fatalf("only %d variables found", len(seen))
	}
}

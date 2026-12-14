// Package config reads the settings from environment variables.
package config

import (
	"errors"
	"fmt"
	"io"
	"log/slog"
	"maps"
	"os"
	"reflect"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
)

// Config holds one part per component, so a component only sees what it needs. A variable that
// several parts need has a field with the same tags in each.
type Config struct {
	Service
	Matrix       Matrix
	Policy       Policy
	Kagent       Kagent
	Turns        Turns
	Tools        Tools
	Files        Files
	History      History
	Bridge       Bridge
	RoomRequests RoomRequests
	Page         Page
	Metrics      Metrics
}

// Service holds the settings of the process itself.
type Service struct {
	DatabaseURL   Secret        `env:"DATABASE_URL,required,notEmpty"`
	LogLevel      slog.Level    `env:"MATRIX_LOG_LEVEL" envDefault:"INFO"`
	ShutdownGrace time.Duration `env:"MATRIX_SHUTDOWN_GRACE_SECONDS" envDefault:"20s" min:"0s"`
}

// Identity tells the own accounts and the bridge's accounts from people.
type Identity struct {
	UserID         string   `env:"MATRIX_USER_ID,required,notEmpty"`
	SelfIdentities []string `env:"MATRIX_SELF_IDENTITIES"` // other accounts that post for the bot, like its bridge ghost
	BridgeBots     []string `env:"MATRIX_BRIDGE_BOTS"`
	// PuppetPattern matches the Matrix ids of bridged people; its group "id" is their Facebook id.
	PuppetPattern *regexp.Regexp `env:"MATRIX_PUPPET_PATTERN" envDefault:"^@facebook_(?P<id>[0-9]+):"`
	// AnonymizeAdmins are the user ids or Facebook ids shown as admin-<sha> in anonymized rooms.
	AnonymizeAdmins []string `env:"MATRIX_ANONYMIZE_ADMINS"`
}

// SelfIDs returns every user id that is the bot itself.
func (i Identity) SelfIDs() []string { return append([]string{i.UserID}, i.SelfIdentities...) }

// FacebookID returns the Facebook id of a bridged person, empty for everybody else. Bridged
// people live on the bot's own server: the same name on another server is a stranger, so a
// facebook rule never matches it. PuppetPattern has to cover the whole "@name:" part.
func (i Identity) FacebookID(userID string) string {
	_, own, _ := strings.Cut(i.UserID, ":")
	name, server, ok := strings.Cut(userID, ":")
	if !ok || server != own || i.PuppetPattern == nil {
		return ""
	}
	name += ":"
	match := i.PuppetPattern.FindStringSubmatch(name)
	if match == nil || match[0] != name {
		return ""
	}
	return match[i.PuppetPattern.SubexpIndex("id")]
}

// RoomPolicy applies where neither a rule nor the settings of the room decide.
type RoomPolicy struct {
	DefaultPolicy string `env:"MATRIX_DEFAULT_POLICY" envDefault:"deny"`   // deny or allow
	GroupTrigger  string `env:"MATRIX_GROUP_TRIGGER" envDefault:"mention"` // mention or all
}

// InboundLimits are the limits for media that people send; larger media is refused.
type InboundLimits struct {
	InboundMaxBytes       int64 `env:"MATRIX_INBOUND_MEDIA_MAX_BYTES" envDefault:"26214400" min:"1"`
	InboundImageMaxEdge   int   `env:"MATRIX_INBOUND_IMAGE_MAX_EDGE" envDefault:"2576" min:"1"` // images are scaled down to it
	InboundImageMaxPixels int   `env:"MATRIX_INBOUND_IMAGE_MAX_PIXELS" envDefault:"16000000" min:"1"`
	InboundAttachMaxBytes int64 `env:"MATRIX_INBOUND_ATTACH_MAX_BYTES" envDefault:"6291456" min:"1"` // after conversion
}

// Matrix is the homeserver connection.
type Matrix struct {
	Identity
	HomeserverURL     string        `env:"MATRIX_HOMESERVER_URL,required,notEmpty"`
	AccessToken       Secret        `env:"MATRIX_ACCESS_TOKEN,required,notEmpty"` // or the content of MATRIX_ACCESS_TOKEN_FILE
	DeviceID          string        `env:"MATRIX_DEVICE_ID" envDefault:"agents-matrix-connector"`
	SyncTimeout       time.Duration `env:"MATRIX_SYNC_TIMEOUT_SECONDS" envDefault:"30s" min:"1s" max:"120s"`
	MaxInboundChars   int           `env:"MATRIX_MAX_INBOUND_CHARS" envDefault:"8000" min:"100"`
	BackfillMaxEvents int           `env:"MATRIX_BACKFILL_MAX_EVENTS" envDefault:"500" min:"1"`
}

// Policy decides about incoming messages.
type Policy struct {
	Identity
	RoomPolicy
	MaxQueuedPerRoom int `env:"MATRIX_MAX_QUEUED_PER_ROOM" envDefault:"20" min:"1"`
	// MediaMentionWindow is how close to a mention media of the same sender joins it.
	MediaMentionWindow time.Duration `env:"MATRIX_MEDIA_MENTION_WINDOW_SECONDS" envDefault:"120s" min:"1s"`
}

// Kagent is the connection to the kagent controller, as its owner.
type Kagent struct {
	URL          string        `env:"KAGENT_URL,required,notEmpty"`
	OwnerIssuer  string        `env:"KAGENT_OWNER_ISSUER,required,notEmpty"`
	OwnerSubject string        `env:"KAGENT_OWNER_SUBJECT,required,notEmpty"`
	SendTimeout  time.Duration `env:"KAGENT_SEND_TIMEOUT" envDefault:"90s" min:"1s"`
}

// Turns runs the agents.
type Turns struct {
	Identity
	InboundLimits
	ReplyChunkChars int           `env:"MATRIX_REPLY_CHUNK_CHARS" envDefault:"4000" min:"100" max:"20000"`
	MaxNewSessions  int           `env:"MATRIX_MAX_NEW_SESSIONS" envDefault:"3" min:"1"`
	RunTimeout      time.Duration `env:"MATRIX_RUN_TIMEOUT_SECONDS" envDefault:"1800s" min:"60s"`
	MemoryRule      string        `env:"MATRIX_ROOM_MEMORY_RULE"` // replaces the built-in rule unless empty
}

// Tools is the MCP server for the agents.
type Tools struct {
	Identity
	RoomPolicy
	Addr              string `env:"TOOLS_ADDR" envDefault:":8080"`
	Audience          string `env:"TOOLS_AUDIENCE" envDefault:"kagent-matrix-connector"`
	ReplyChunkChars   int    `env:"MATRIX_REPLY_CHUNK_CHARS" envDefault:"4000" min:"100" max:"20000"`
	RatePerMinute     int    `env:"MATRIX_AGENT_RATE_PER_MINUTE" envDefault:"20" min:"1"`
	RoomChunksPerHour int    `env:"MATRIX_AGENT_ROOM_CHUNKS_PER_HOUR" envDefault:"60" min:"1"`
	NotesMaxChars     int    `env:"MATRIX_ROOM_NOTES_MAX_CHARS" envDefault:"20000" min:"100" max:"32000"` // all sections of a room together
	// NotesSectionMaxChars is at most NotesMaxChars.
	NotesSectionMaxChars int    `env:"MATRIX_ROOM_NOTES_SECTION_MAX_CHARS" envDefault:"4000" min:"100" max:"32000"`
	MemoryRule           string `env:"MATRIX_ROOM_MEMORY_RULE"` // replaces the built-in rule unless empty
}

// Files moves files between rooms and agents.
type Files struct {
	Identity
	InboundLimits
	PublicURL                   string `env:"TOOLS_PUBLIC_URL,required,notEmpty"` // base of upload and download addresses
	InlineMaxBytes              int64  `env:"TOOLS_INLINE_MAX_BYTES" envDefault:"5242880" min:"1"`
	FilesPerSend                int    `env:"MATRIX_AGENT_FILES_PER_SEND" envDefault:"4" min:"1"`
	ImageMaxBytes               int64  `env:"MATRIX_AGENT_IMAGE_MAX_BYTES" envDefault:"8000000" min:"1"` // under the 8 MB of the bridge
	FileMaxBytes                int64  `env:"MATRIX_AGENT_FILE_MAX_BYTES" envDefault:"25000000" min:"1"` // under the 25 MB of the bridge
	RoomFileBytesPerHour        int64  `env:"MATRIX_AGENT_ROOM_FILE_BYTES_PER_HOUR" envDefault:"209715200" min:"1"`
	AttachmentRequestsPer10Mins int    `env:"MATRIX_AGENT_ATTACHMENT_REQUESTS_PER_10MIN" envDefault:"10" min:"1"`
}

// History reads old messages of bound rooms and deletes old rows.
type History struct {
	Identity
	RoomPolicy
	CrawlMaxEvents  int `env:"MATRIX_HISTORY_CRAWL_MAX_EVENTS" envDefault:"2000" min:"0"` // per room, 0 turns the crawler off
	MaxInboundChars int `env:"MATRIX_MAX_INBOUND_CHARS" envDefault:"8000" min:"100"`
	RetentionDays   int `env:"MATRIX_RETENTION_DAYS" envDefault:"30" min:"1"`
}

// Bridge is the provisioning API of the Facebook bridge. An empty ProvisioningURL turns it off.
type Bridge struct {
	ProvisioningURL string `env:"MATRIX_BRIDGE_PROVISIONING_URL"`
	UserID          string `env:"MATRIX_USER_ID,required,notEmpty"`
	AccessToken     Secret `env:"MATRIX_ACCESS_TOKEN,required,notEmpty"`
}

// RoomRequests lets agents ask for new rooms.
type RoomRequests struct {
	Identity
	PerHour       int    `env:"MATRIX_ROOM_REQUESTS_PER_HOUR" envDefault:"10" min:"1"`
	OwnerRoom     string `env:"MATRIX_OWNER_ROOM"`
	PagePublicURL string `env:"PAGE_PUBLIC_URL,required,notEmpty"` // ends with a slash
}

// Page is the admin page.
type Page struct {
	Identity
	RoomPolicy
	Addr          string        `env:"PAGE_ADDR" envDefault:":8081"`
	PublicURL     string        `env:"PAGE_PUBLIC_URL,required,notEmpty"` // ends with a slash
	OIDCIssuer    string        `env:"PAGE_OIDC_ISSUER,required,notEmpty"`
	OIDCClient    string        `env:"PAGE_OIDC_CLIENT" envDefault:"kagent"`
	OIDCGroup     string        `env:"PAGE_OIDC_GROUP" envDefault:"kagent"`
	HomeserverURL string        `env:"MATRIX_HOMESERVER_URL,required,notEmpty"`
	SyncTimeout   time.Duration `env:"MATRIX_SYNC_TIMEOUT_SECONDS" envDefault:"30s" min:"1s" max:"120s"`
}

// Metrics is the listener of /metrics, /healthz and /readyz.
type Metrics struct {
	Addr string `env:"METRICS_ADDR" envDefault:":9090"`
}

// Secret is a text that never shows in logs, errors or JSON. Only Value returns it.
type Secret string

const redacted = "[redacted]"

// Value returns the text itself.
func (s Secret) Value() string { return string(s) }

func (Secret) String() string { return redacted }

// Format hides the text from every verb.
func (Secret) Format(f fmt.State, _ rune) { _, _ = io.WriteString(f, redacted) }

// MarshalText hides the text from JSON and from slog.
func (Secret) MarshalText() ([]byte, error) { return []byte(redacted), nil }

// Error lists the settings that are missing or wrong. It never holds their values.
type Error struct {
	Problems map[string]string // by variable name
}

func (e *Error) Error() string {
	var b strings.Builder
	b.WriteString("bad settings")
	for i, name := range slices.Sorted(maps.Keys(e.Problems)) {
		sep := "; "
		if i == 0 {
			sep = ": "
		}
		b.WriteString(sep + name + ": " + e.Problems[name])
	}
	return b.String()
}

const missing = "required"

// Load reads and checks all settings. Its error is an *Error that names every bad variable.
func Load() (Config, error) {
	vars := env.ToMap(os.Environ())
	problems := map[string]string{}
	if path := vars["MATRIX_ACCESS_TOKEN_FILE"]; path != "" {
		text, err := os.ReadFile(path)
		if err != nil {
			problems["MATRIX_ACCESS_TOKEN_FILE"] = "cannot be read"
		} else {
			vars["MATRIX_ACCESS_TOKEN"] = strings.TrimSpace(string(text))
		}
	}
	for name, value := range vars {
		check := checks[name]
		if strings.HasPrefix(name, "MATRIX_") && strings.HasSuffix(name, "_SECONDS") {
			check = seconds
		}
		if check == nil || value == "" {
			continue
		}
		clean, problem := check(value)
		if problem != "" {
			problems[name] = problem
		}
		vars[name] = clean
	}

	var cfg Config
	parts := reflect.ValueOf(&cfg).Elem()
	for i := range parts.NumField() {
		if err := parse(parts.Field(i), vars, problems); err != nil {
			return Config{}, err
		}
	}
	const total, section = "MATRIX_ROOM_NOTES_MAX_CHARS", "MATRIX_ROOM_NOTES_SECTION_MAX_CHARS"
	if problems[total] == "" && problems[section] == "" && cfg.Tools.NotesSectionMaxChars > cfg.Tools.NotesMaxChars {
		problems[section] = "must not exceed " + total
	}
	if len(problems) > 0 {
		return Config{}, &Error{Problems: problems}
	}
	return cfg, nil
}

// LoadDatabaseURL reads DATABASE_URL only: the migration needs no other setting.
func LoadDatabaseURL() (Secret, error) {
	if url := os.Getenv("DATABASE_URL"); url != "" {
		return Secret(url), nil
	}
	return "", &Error{Problems: map[string]string{"DATABASE_URL": missing}}
}

// parse fills one part of Config and adds what is wrong to problems, unless the variable has one.
func parse(part reflect.Value, vars, problems map[string]string) error {
	add := func(name, problem string) {
		if problems[name] == "" {
			problems[name] = problem
		}
	}
	err := env.ParseWithOptions(part.Addr().Interface(), env.Options{Environment: vars})
	var all env.AggregateError
	if err != nil && !errors.As(err, &all) {
		return fmt.Errorf("config: %T", err) // the text could hold a value
	}
	for _, err := range all.Errors {
		var unset env.VarIsNotSetError
		var empty env.EmptyVarError
		var bad env.ParseError
		switch {
		case errors.As(err, &unset):
			add(unset.Key, missing)
		case errors.As(err, &empty):
			add(empty.Key, missing)
		case errors.As(err, &bad): // its text holds the value
			field, _ := part.Type().FieldByName(bad.Name)
			add(envName(field), "not a valid value")
		default:
			return fmt.Errorf("config: %T", err)
		}
	}
	for _, field := range reflect.VisibleFields(part.Type()) {
		if name := envName(field); name != "" && problems[name] == "" {
			if problem := outOfRange(field, part.FieldByIndex(field.Index)); problem != "" {
				add(name, problem)
			}
		}
	}
	return nil
}

func envName(f reflect.StructField) string {
	name, _, _ := strings.Cut(f.Tag.Get("env"), ",")
	return name
}

// outOfRange checks a number or duration against the tags min and max.
func outOfRange(f reflect.StructField, v reflect.Value) string {
	limit := func(tag string) (int64, bool) {
		text, ok := f.Tag.Lookup(tag)
		if !ok {
			return 0, false
		}
		if v.Type() == reflect.TypeFor[time.Duration]() {
			d, err := time.ParseDuration(text)
			return int64(d), err == nil
		}
		n, err := strconv.ParseInt(text, 10, 64)
		return n, err == nil
	}
	if low, ok := limit("min"); ok && v.Int() < low {
		return "must be at least " + f.Tag.Get("min")
	}
	if high, ok := limit("max"); ok && v.Int() > high {
		return "must be at most " + f.Tag.Get("max")
	}
	return ""
}

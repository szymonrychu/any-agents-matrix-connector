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
	API          API
	Metrics      Metrics
}

// Service holds the settings of the process itself.
type Service struct {
	DatabaseURL   Secret        `env:"DATABASE_URL,required,notEmpty"`
	LogLevel      slog.Level    `env:"MATRIX_LOG_LEVEL" envDefault:"INFO"`
	ShutdownGrace time.Duration `env:"MATRIX_SHUTDOWN_GRACE_SECONDS" envDefault:"20s" min:"0s"`
	// ConnectorName is the name of the one MatrixConnector object that counts: the release name.
	ConnectorName string `env:"CONNECTOR_NAME" envDefault:"any-agents-matrix-connector"`
	// Namespace is the only namespace whose objects are read; the pod's own.
	Namespace string `env:"POD_NAMESPACE,required,notEmpty"`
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

// Matrix is the homeserver connection.
type Matrix struct {
	Identity
	HomeserverURL     string        `env:"MATRIX_HOMESERVER_URL,required,notEmpty"`
	AccessToken       Secret        `env:"MATRIX_ACCESS_TOKEN,required,notEmpty"` // or the content of MATRIX_ACCESS_TOKEN_FILE
	DeviceID          string        `env:"MATRIX_DEVICE_ID" envDefault:"agents-matrix-connector"`
	SyncTimeout       time.Duration `env:"MATRIX_SYNC_TIMEOUT_SECONDS" envDefault:"30s" min:"1s" max:"120s"`
	BackfillMaxEvents int           `env:"MATRIX_BACKFILL_MAX_EVENTS" envDefault:"500" min:"1"`
}

// Policy decides about incoming messages.
type Policy struct {
	Identity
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
}

// Tools is the MCP server for the agents.
type Tools struct {
	Identity
	Addr     string `env:"TOOLS_ADDR" envDefault:":8080"`
	Audience string `env:"TOOLS_AUDIENCE" envDefault:"any-agents-matrix-connector"`
}

// Files moves files between rooms and agents.
type Files struct {
	Identity
	PublicURL      string `env:"TOOLS_PUBLIC_URL,required,notEmpty"` // base of upload and download addresses
	InlineMaxBytes int64  `env:"TOOLS_INLINE_MAX_BYTES" envDefault:"5242880" min:"1"`
}

// History reads old messages of bound rooms and deletes old rows.
type History struct {
	Identity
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
	PagePublicURL string `env:"PAGE_PUBLIC_URL,required,notEmpty"` // ends with a slash
}

// Page is the admin page.
type Page struct {
	Identity
	Addr          string        `env:"PAGE_ADDR" envDefault:":8081"`
	PublicURL     string        `env:"PAGE_PUBLIC_URL,required,notEmpty"` // ends with a slash
	OIDCIssuer    string        `env:"PAGE_OIDC_ISSUER,required,notEmpty"`
	OIDCClient    string        `env:"PAGE_OIDC_CLIENT" envDefault:"kagent"`
	OIDCGroup     string        `env:"PAGE_OIDC_GROUP" envDefault:"kagent"`
	HomeserverURL string        `env:"MATRIX_HOMESERVER_URL,required,notEmpty"`
	SyncTimeout   time.Duration `env:"MATRIX_SYNC_TIMEOUT_SECONDS" envDefault:"30s" min:"1s" max:"120s"`
}

// API is the JSON API for any-agents. It is off without Callers.
type API struct {
	Addr     string   `env:"API_ADDR" envDefault:":8082"`
	Callers  []string `env:"API_CALLERS"`
	Audience string   `env:"API_AUDIENCE" envDefault:"any-agents-matrix-connector-api"`
	// The cluster that signs the ServiceAccount tokens of the callers.
	CallerIssuer  string `env:"API_CALLER_ISSUER" envDefault:"https://kubernetes.default.svc.cluster.local"`
	JWKSURL       string `env:"API_JWKS_URL" envDefault:"https://kubernetes.default.svc.cluster.local/openid/v1/jwks"`
	JWKSCAFile    string `env:"API_JWKS_CA_FILE" envDefault:"/var/run/secrets/kubernetes.io/serviceaccount/ca.crt"`
	JWKSTokenFile string `env:"API_JWKS_TOKEN_FILE" envDefault:"/var/run/secrets/kubernetes.io/serviceaccount/token"`
	// Persons are proven with the login server of the page: its issuer and group, and these clients (azp).
	PersonClients   []string `env:"API_PERSON_CLIENTS"`
	OIDCIssuer      string   `env:"PAGE_OIDC_ISSUER,required,notEmpty"`
	OIDCGroup       string   `env:"PAGE_OIDC_GROUP" envDefault:"kagent"`
	AlertLinkPrefix string   `env:"API_ALERT_LINK_PREFIX"`
	AlertsPerHour   int      `env:"API_ALERTS_PER_HOUR" envDefault:"30" min:"1"`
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
	if len(cfg.API.Callers) > 0 {
		for name, empty := range map[string]bool{"API_ALERT_LINK_PREFIX": cfg.API.AlertLinkPrefix == "", "API_PERSON_CLIENTS": len(cfg.API.PersonClients) == 0} {
			if empty && problems[name] == "" {
				problems[name] = "required when API_CALLERS is set"
			}
		}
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

// LoadService reads the settings of the process itself only: the commands that use the cluster
// objects need no other setting.
func LoadService() (Service, error) {
	vars := env.ToMap(os.Environ())
	delete(vars, "MATRIX_SHUTDOWN_GRACE_SECONDS")
	problems := map[string]string{}
	var svc Service
	if err := parse(reflect.ValueOf(&svc).Elem(), vars, problems); err != nil {
		return Service{}, err
	}
	if len(problems) > 0 {
		return Service{}, &Error{Problems: problems}
	}
	return svc, nil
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

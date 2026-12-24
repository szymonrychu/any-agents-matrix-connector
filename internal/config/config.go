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
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/caarlos0/env/v11"
)

// Config is the settings of the process.
type Config struct {
	LogLevel      slog.Level    `env:"LOG_LEVEL" envDefault:"INFO"`
	ShutdownGrace time.Duration `env:"SHUTDOWN_GRACE" envDefault:"20s" min:"0s"`
	OperatorURL   string        `env:"OPERATOR_URL,required,notEmpty"`
	Namespaces    []string      `env:"NAMESPACES,required,notEmpty"` // where the objects live
	ToolsToken    Secret        `env:"TOOLS_TOKEN,required,notEmpty"`
	FilesURL      string        `env:"FILES_URL,required,notEmpty"` // base of upload addresses
	ToolsAddr     string        `env:"TOOLS_ADDR" envDefault:":8080"`
	FilesAddr     string        `env:"FILES_ADDR" envDefault:":8081"`
	MetricsAddr   string        `env:"METRICS_ADDR" envDefault:":9090"`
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
	for name, check := range checks {
		if value := vars[name]; value != "" {
			clean, problem := check(value)
			if problem != "" {
				problems[name] = problem
			}
			vars[name] = clean
		}
	}
	var cfg Config
	if err := parse(reflect.ValueOf(&cfg).Elem(), vars, problems); err != nil {
		return Config{}, err
	}
	if len(problems) > 0 {
		return Config{}, &Error{Problems: problems}
	}
	return cfg, nil
}

// parse fills cfg and adds what is wrong to problems, unless the variable has one.
func parse(cfg reflect.Value, vars, problems map[string]string) error {
	add := func(name, problem string) {
		if problems[name] == "" {
			problems[name] = problem
		}
	}
	err := env.ParseWithOptions(cfg.Addr().Interface(), env.Options{Environment: vars})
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
			field, _ := cfg.Type().FieldByName(bad.Name)
			add(envName(field), "not a valid value")
		default:
			return fmt.Errorf("config: %T", err)
		}
	}
	for _, field := range reflect.VisibleFields(cfg.Type()) {
		if name := envName(field); name != "" && problems[name] == "" {
			if problem := outOfRange(field, cfg.FieldByIndex(field.Index)); problem != "" {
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

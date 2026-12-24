package config_test

import (
	"errors"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

func TestAPI_CallersNeedTheAlertPrefix(t *testing.T) {
	for _, v := range []string{"API_CALLERS", "API_PERSON_CLIENTS", "API_ALERT_LINK_PREFIX"} {
		t.Setenv(v, "")
	}
	setenv(t, map[string]string{"API_CALLERS": "system:serviceaccount:ns:console", "API_PERSON_CLIENTS": "console"})
	_, err := config.Load()
	var ce *config.Error
	if !errors.As(err, &ce) || ce.Problems["API_ALERT_LINK_PREFIX"] == "" {
		t.Fatalf("err = %v, want a problem with API_ALERT_LINK_PREFIX", err)
	}
	setenv(t, map[string]string{"API_CALLERS": "system:serviceaccount:ns:console", "API_PERSON_CLIENTS": "console", "API_ALERT_LINK_PREFIX": "https://agents.example.com/"})
	if cfg, err := config.Load(); err != nil || cfg.API.Callers[0] != "system:serviceaccount:ns:console" {
		t.Fatalf("%+v %v", cfg.API, err)
	}
	setenv(t, map[string]string{"API_CALLERS": "console", "API_PERSON_CLIENTS": "console", "API_ALERT_LINK_PREFIX": "https://agents.example.com/"})
	if _, err := config.Load(); err == nil {
		t.Fatal("a caller that is no ServiceAccount subject was accepted")
	}
}

func TestAPI_OffWithoutCallers(t *testing.T) {
	t.Setenv("API_CALLERS", "")
	setenv(t, nil)
	cfg, err := config.Load()
	if err != nil || len(cfg.API.Callers) != 0 {
		t.Fatalf("%+v %v", cfg.API, err)
	}
}

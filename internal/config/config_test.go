package config_test

import (
	"errors"
	"os"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
)

func TestLoadReportsEveryProblemAtOnce(t *testing.T) {
	for name, value := range map[string]string{
		"OPERATOR_URL": "ftp://secret-host", "NAMESPACES": " , ", "TOOLS_TOKEN": "", "FILES_URL": "",
		"LOG_LEVEL": "loud", "SHUTDOWN_GRACE": "-1s",
	} {
		t.Setenv(name, value)
		if value == "" {
			_ = os.Unsetenv(name)
		}
	}
	_, err := config.Load()
	var bad *config.Error
	if !errors.As(err, &bad) {
		t.Fatalf("err = %v, want *config.Error", err)
	}
	for _, name := range []string{"OPERATOR_URL", "NAMESPACES", "TOOLS_TOKEN", "FILES_URL", "LOG_LEVEL", "SHUTDOWN_GRACE"} {
		if bad.Problems[name] == "" {
			t.Errorf("%s is not reported: %v", name, err)
		}
	}
	if strings.Contains(err.Error(), "secret-host") {
		t.Errorf("the error repeats a value: %v", err)
	}
}

package main

import (
	"errors"
	"os"
	"os/exec"
	"strings"
	"testing"
)

const runMain = "KMC_TEST_RUN_MAIN"

// TestMain lets a test start this test binary as the real command.
func TestMain(m *testing.M) {
	if os.Getenv(runMain) != "" {
		main()
		return
	}
	os.Exit(m.Run())
}

func TestMissingSetting_NamesVariableAndExits78(t *testing.T) {
	cmd := exec.Command(os.Args[0], "migrate")
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "DATABASE_URL=") {
			cmd.Env = append(cmd.Env, kv)
		}
	}
	cmd.Env = append(cmd.Env, runMain+"=1")
	out, err := cmd.CombinedOutput()
	var exit *exec.ExitError
	if !errors.As(err, &exit) || exit.ExitCode() != 78 {
		t.Fatalf("err = %v, want exit status 78; output:\n%s", err, out)
	}
	if !strings.Contains(string(out), "DATABASE_URL") {
		t.Fatalf("output does not name DATABASE_URL:\n%s", out)
	}
}

//go:build crashtest

package crash_test

import (
	"errors"
	"os"
	"os/exec"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/crash"
)

const childEnv = "KMC_TEST_CRASH_CHILD"

// child runs this test binary again up to a Point call and returns its exit code.
func child(t *testing.T, test, crashAt string) int {
	t.Helper()
	cmd := exec.Command(os.Args[0], "-test.run=^"+test+"$")
	cmd.Env = append(os.Environ(), childEnv+"=1", "KMC_CRASH_AT="+crashAt)
	err := cmd.Run()
	var exit *exec.ExitError
	if errors.As(err, &exit) {
		return exit.ExitCode()
	}
	if err != nil {
		t.Fatal(err)
	}
	return 0
}

func TestPoint_ExitsOnlyAtTheNamedPoint(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		crash.Point("after-put")
		return
	}
	if code := child(t, t.Name(), "after-put"); code != 137 {
		t.Errorf("at the named point: exit code %d, want 137", code)
	}
	if code := child(t, t.Name(), "after-send-tx"); code != 0 {
		t.Errorf("at another point: exit code %d, want 0", code)
	}
	if code := child(t, t.Name(), ""); code != 0 {
		t.Errorf("without KMC_CRASH_AT: exit code %d, want 0", code)
	}
}

func TestCrashSet(t *testing.T) {
	if os.Getenv(childEnv) != "" {
		crash.Set(func(string) {})() // set and restore: the default exits again
		crash.Point("after-put")
		return
	}
	t.Setenv("KMC_CRASH_AT", "after-run-open")
	var outer, inner []string
	restoreOuter := crash.Set(func(name string) { outer = append(outer, name) })
	crash.Point("after-run-open")
	restoreInner := crash.Set(func(name string) { inner = append(inner, name) })
	crash.Point("after-put")
	restoreInner()
	crash.Point("after-send-tx")
	restoreOuter()
	crash.Point("not-the-named-one")
	if len(outer) != 2 || outer[0] != "after-run-open" || outer[1] != "after-send-tx" {
		t.Errorf("outer function saw %v", outer)
	}
	if len(inner) != 1 || inner[0] != "after-put" {
		t.Errorf("inner function saw %v", inner)
	}
	if code := child(t, t.Name(), "after-put"); code != 137 {
		t.Errorf("after restore: exit code %d, want 137", code)
	}
}

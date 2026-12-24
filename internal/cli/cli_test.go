package cli_test

import (
	"bytes"
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/cli"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/version"
)

// run executes the command tree as main does and returns stdout, stderr and the exit code.
func run(args ...string) (stdout, stderr string, code int) {
	root := cli.Root()
	var o, e bytes.Buffer
	root.SetOut(&o)
	root.SetErr(&e)
	root.SetArgs(args)
	err := root.ExecuteContext(context.Background())
	if err != nil {
		e.WriteString("error: " + err.Error() + "\n")
	}
	return o.String(), e.String(), cli.ExitCode(err)
}

func TestVersion(t *testing.T) {
	out, _, code := run("version")
	if code != 0 || !strings.HasPrefix(out, "any-agents-matrix-connector "+version.Version+"\n") {
		t.Errorf("version = %d %q", code, out)
	}
}

func TestUsageErrorsExit2(t *testing.T) {
	_, errOut, code := run("bogus")
	if code != 2 || !strings.Contains(errOut, "Usage:") {
		t.Errorf("unknown command = %d, stderr %q", code, errOut)
	}
	out, _, code := run()
	if code != 2 || !strings.Contains(out, "Usage:") {
		t.Errorf("no command = %d, stdout %q", code, out)
	}
	_, errOut, code = run("serve", "--no-such-flag")
	if code != 2 || !strings.Contains(errOut, "Usage:") {
		t.Errorf("unknown flag = %d, stderr %q", code, errOut)
	}
	if got := cli.ExitCode(&cli.UsageError{Err: errors.New("x")}); got != 2 {
		t.Errorf("ExitCode(UsageError) = %d", got)
	}
}

// serve names a wrong and a missing setting and exits 78.
func TestServe_BadSettingsExit78(t *testing.T) {
	for k, v := range map[string]string{
		"OPERATOR_URL": "ftp://operator", "NAMESPACES": "sessions", "TOOLS_TOKEN": "", "FILES_URL": "http://connector.example.com:8081",
	} {
		t.Setenv(k, v)
	}
	_, errOut, code := run("serve")
	if code != 78 || !strings.Contains(errOut, "OPERATOR_URL") || !strings.Contains(errOut, "TOOLS_TOKEN") {
		t.Errorf("serve with bad settings = %d, %q", code, errOut)
	}
}

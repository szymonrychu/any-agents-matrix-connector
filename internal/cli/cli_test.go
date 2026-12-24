package cli_test

import (
	"bytes"
	"context"
	"errors"
	"slices"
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

// test_version.
func TestVersion(t *testing.T) {
	out, _, code := run("version")
	if code != 0 || !strings.HasPrefix(out, "any-agents-matrix-connector "+version.Version+"\n") {
		t.Errorf("version = %d %q", code, out)
	}
}

// test_help_exits_0 and test_constants: the commands of the binary.
func TestHelp(t *testing.T) {
	out, _, code := run("--help")
	if code != 0 || !strings.Contains(out, "Usage:") {
		t.Fatalf("--help = %d %q", code, out)
	}
	var names []string
	for _, c := range cli.Root().Commands() {
		names = append(names, c.Name())
	}
	for _, want := range []string{"serve", "migrate", "version", "room"} {
		if !slices.Contains(names, want) || !strings.Contains(out, want) {
			t.Errorf("command %s missing: %v", want, names)
		}
	}
}

// test_unknown_subcommand_exits_2 and test_no_subcommand_prints_usage_and_exits_2.
func TestUsageErrorsExit2(t *testing.T) {
	_, errOut, code := run("bogus")
	if code != 2 || !strings.Contains(errOut, "Usage:") {
		t.Errorf("unknown command = %d, stderr %q", code, errOut)
	}
	out, _, code := run()
	if code != 2 || !strings.Contains(out, "Usage:") {
		t.Errorf("no command = %d, stdout %q", code, out)
	}
	_, errOut, code = run("room", "pause", "--no-such-flag")
	if code != 2 || !strings.Contains(errOut, "Usage:") {
		t.Errorf("unknown flag = %d, stderr %q", code, errOut)
	}
	if got := cli.ExitCode(&cli.UsageError{Err: errors.New("x")}); got != 2 {
		t.Errorf("ExitCode(UsageError) = %d", got)
	}
}

// test_subcommands_and_bad_settings: serve names a wrong and a missing setting and exits 78.
func TestServe_BadSettingsExit78(t *testing.T) {
	for k, v := range map[string]string{
		"DATABASE_URL": "postgres://user:pass@db.example.com/x", "MATRIX_USER_ID": "@bot:example.com",
		"KAGENT_URL": "http://kagent.example.com", "KAGENT_OWNER_ISSUER": "https://sso.example.com/realms/test",
		"KAGENT_OWNER_SUBJECT": "owner", "TOOLS_PUBLIC_URL": "http://connector.example.com:8080",
		"PAGE_PUBLIC_URL": "https://kagent.example.com/matrix/", "PAGE_OIDC_ISSUER": "https://sso.example.com/realms/test",
		"MATRIX_HOMESERVER_URL": "ftp://hs", "MATRIX_ACCESS_TOKEN": "",
	} {
		t.Setenv(k, v)
	}
	_, errOut, code := run("serve")
	if code != 78 || !strings.Contains(errOut, "MATRIX_HOMESERVER_URL") || strings.Contains(errOut, "pass@") {
		t.Errorf("serve with a bad homeserver = %d, %q", code, errOut)
	}
	t.Setenv("MATRIX_HOMESERVER_URL", "https://matrix.example.com")
	_, errOut, code = run("serve")
	if code != 78 || !strings.Contains(errOut, "MATRIX_ACCESS_TOKEN") {
		t.Errorf("serve without a token = %d, %q", code, errOut)
	}
}

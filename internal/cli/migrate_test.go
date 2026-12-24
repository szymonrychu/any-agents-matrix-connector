package cli_test

import (
	"errors"
	"testing"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/cli"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/config"
	"github.com/szymonrychu/any-agents-matrix-connector/internal/store/storetest"
)

func TestMigrateCommand(t *testing.T) {
	url := storetest.EmptyURL(t)
	t.Setenv("DATABASE_URL", url)
	root := cli.Root()
	root.SetArgs([]string{"migrate"})
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
}

func TestExitCode(t *testing.T) {
	for _, tc := range []struct {
		err  error
		want int
	}{
		{nil, 0},
		{errors.New("boom"), 1},
		{&config.Error{Problems: map[string]string{"X": "required"}}, 78},
	} {
		if got := cli.ExitCode(tc.err); got != tc.want {
			t.Errorf("ExitCode(%v) = %d, want %d", tc.err, got, tc.want)
		}
	}
}

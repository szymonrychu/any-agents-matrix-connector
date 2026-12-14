package cli_test

import (
	"errors"
	"testing"

	"github.com/szymonrychu/kagent-matrix-connector/internal/cli"
	"github.com/szymonrychu/kagent-matrix-connector/internal/config"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store"
	"github.com/szymonrychu/kagent-matrix-connector/internal/store/storetest"
)

func TestMigrateCommand(t *testing.T) {
	url := storetest.EmptyURL(t)
	t.Setenv("DATABASE_URL", url)
	root := cli.Root()
	root.SetArgs([]string{"migrate"})
	if err := root.ExecuteContext(t.Context()); err != nil {
		t.Fatal(err)
	}
	db, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	defer db.Close()
	var n int
	if err := db.QueryRow(t.Context(), "SELECT count(*) FROM settings").Scan(&n); err != nil || n != 1 {
		t.Fatalf("settings rows = %d, err %v, want 1", n, err)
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

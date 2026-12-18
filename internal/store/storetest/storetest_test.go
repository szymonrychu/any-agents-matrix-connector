package storetest

import (
	"strings"
	"testing"
)

// Without a server the tests must fail with a reason, never pass or skip.
func TestStartServer_FailsWithoutPostgres(t *testing.T) {
	t.Setenv("KMC_TEST_POSTGRES_URL", "")
	t.Setenv("PATH", t.TempDir())
	url, err := startServer()
	if err == nil || !strings.Contains(err.Error(), "KMC_TEST_POSTGRES_URL") || !strings.Contains(err.Error(), "mise") {
		t.Fatalf("startServer = %q, %v, want an error that names both ways", url, err)
	}
}

func TestStartServer_UsesGivenURL(t *testing.T) {
	t.Setenv("KMC_TEST_POSTGRES_URL", "postgres://db.example.com/x")
	if url, err := startServer(); err != nil || url != "postgres://db.example.com/x" {
		t.Fatalf("startServer = %q, %v", url, err)
	}
}

func TestNew_DatabasesAreSeparate(t *testing.T) {
	a, b := New(t), New(t)
	if _, err := a.Exec(t.Context(), "INSERT INTO rooms (room_id, membership) VALUES ('!r', 'join')"); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := b.QueryRow(t.Context(), "SELECT count(*) FROM rooms").Scan(&n); err != nil || n != 0 {
		t.Fatalf("the second database sees %d rows, err %v", n, err)
	}
}

// Package storetest gives tests a real Postgres. It uses the server of KMC_TEST_POSTGRES_URL, or
// starts a temporary one per test process from the mise tool postgres. Without both a test fails.
package storetest

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"syscall"
	"testing"
	"time"

	"github.com/google/uuid"
	"github.com/jackc/pgx/v5"
	"github.com/jackc/pgx/v5/pgxpool"

	"github.com/szymonrychu/any-agents-matrix-connector/internal/store"
)

const urlEnv = "KMC_TEST_POSTGRES_URL"

var server = sync.OnceValues(startServer)

// New returns a pool on a new migrated database, which is dropped when the test ends.
func New(t testing.TB) *pgxpool.Pool {
	t.Helper()
	url := EmptyURL(t)
	if err := store.Migrate(t.Context(), url); err != nil {
		t.Fatal(err)
	}
	p, err := store.Open(t.Context(), url)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(p.Close)
	return p
}

// EmptyURL returns the URL of a new database without any table, for tests of the migration.
func EmptyURL(t testing.TB) string {
	t.Helper()
	url, err := server()
	if err != nil {
		t.Fatal(err)
	}
	name := "kmc_test_" + strings.ReplaceAll(uuid.NewString(), "-", "")
	if err := run(t.Context(), url, "CREATE DATABASE "+name); err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() {
		ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
		defer cancel()
		if err := run(ctx, url, "DROP DATABASE "+name+" WITH (FORCE)"); err != nil {
			t.Error(err)
		}
	})
	cfg, err := pgx.ParseConfig(url)
	if err != nil {
		t.Fatalf("%s is not a valid Postgres URL", urlEnv)
	}
	return withDatabase(cfg, name)
}

// withDatabase writes the connection as key=value text, the form that also takes a socket directory.
func withDatabase(cfg *pgx.ConnConfig, name string) string {
	quote := strings.NewReplacer(`\`, `\\`, `'`, `\'`).Replace
	sslmode := "disable"
	if cfg.TLSConfig != nil {
		sslmode = "require"
	}
	return fmt.Sprintf("host='%s' port=%d user='%s' password='%s' dbname='%s' sslmode=%s",
		quote(cfg.Host), cfg.Port, quote(cfg.User), quote(cfg.Password), name, sslmode)
}

func run(ctx context.Context, url, sql string) error {
	conn, err := pgx.Connect(ctx, url)
	if err != nil {
		return fmt.Errorf("test postgres: %w", err)
	}
	defer func() { _ = conn.Close(context.WithoutCancel(ctx)) }()
	_, err = conn.Exec(ctx, sql)
	return err
}

// startServer returns the URL of the given server or of a new one.
func startServer() (string, error) {
	if url := os.Getenv(urlEnv); url != "" {
		return url, nil
	}
	bin, err := binDir()
	if err != nil {
		return "", err
	}
	// The path of a socket has a limit of about 100 bytes, so this is not under t.TempDir.
	dir, err := os.MkdirTemp("/tmp", "kmc-pg-")
	if err != nil {
		return "", err
	}
	data := filepath.Join(dir, "data")
	initdb := exec.Command(filepath.Join(bin, "initdb"), "-D", data, "-U", "postgres", "-A", "trust",
		"-E", "UTF8", "--no-locale", "--no-sync")
	if out, err := initdb.CombinedOutput(); err != nil {
		_ = os.RemoveAll(dir)
		return "", fmt.Errorf("initdb: %w\n%s", err, out)
	}
	// The shell reads from a pipe that only this process holds open. However this process ends,
	// the read returns, and the shell stops the server and removes its files.
	const script = `
"$1/postgres" -D "$2/data" -k "$2" -c listen_addresses= -c fsync=off -c synchronous_commit=off \
	-c full_page_writes=off -c max_connections=200 </dev/null >"$2/log" 2>&1 &
pid=$!
read -r _
kill -INT "$pid"
wait "$pid"
rm -rf "$2"`
	cmd := exec.Command("/bin/sh", "-c", script, "sh", bin, dir)
	if _, err := cmd.StdinPipe(); err != nil {
		return "", err
	}
	// Ctrl-C must reach the shell through the pipe only, or it leaves the files behind.
	cmd.SysProcAttr = &syscall.SysProcAttr{Setpgid: true}
	if err := cmd.Start(); err != nil {
		_ = os.RemoveAll(dir)
		return "", err
	}
	// The goroutine also keeps the pipe: without a reference the garbage collector closes it.
	go func() { _ = cmd.Wait() }()
	url := fmt.Sprintf("host=%s user=postgres dbname=postgres sslmode=disable", dir)
	for deadline := time.Now().Add(30 * time.Second); ; time.Sleep(50 * time.Millisecond) {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		err = run(ctx, url, "SELECT 1")
		cancel()
		if err == nil {
			return url, nil
		}
		if time.Now().After(deadline) {
			log, _ := os.ReadFile(filepath.Join(dir, "log"))
			return "", fmt.Errorf("postgres does not answer: %w\n%s", err, log)
		}
	}
}

// binDir finds the server programs on the PATH or through mise.
func binDir() (string, error) {
	if path, err := exec.LookPath("initdb"); err == nil {
		return filepath.Dir(path), nil
	}
	out, err := exec.Command("mise", "where", "postgres").Output()
	if dir := string(bytes.TrimSpace(out)); err == nil && dir != "" {
		return filepath.Join(dir, "bin"), nil
	}
	return "", errors.New("no Postgres for the tests: run them through mise (mise install, mise run test) or set " + urlEnv)
}

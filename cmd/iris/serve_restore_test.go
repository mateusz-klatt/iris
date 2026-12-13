package main

import (
	"context"
	"database/sql"
	"errors"
	"net"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestServePreflightFailureLeavesRestoreAndRecoveryStateIntact(t *testing.T) {
	for _, failure := range []string{"port in use", "invalid token file", "missing TLS certificate", "bad TLS pair"} {
		t.Run(failure, func(t *testing.T) {
			dir := t.TempDir()
			path := filepath.Join(dir, "hub.db")
			s, err := store.Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			for _, id := range []string{"active", "recovering"} {
				if _, err := s.Call(t.Context(), "sessions", store.Request{Host: "laptop", Client: "codex", SessionID: id, Cwd: dir, Worktree: dir, Source: "hook"}); err != nil {
					t.Fatal(err)
				}
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			raw, err := sql.Open("sqlite", path)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = raw.Close() }()
			now := time.Now()
			if err := store.MarkRestore(t.Context(), raw, now); err != nil {
				t.Fatal(err)
			}
			deadline := now.Add(time.Minute).UnixMilli()
			if _, err := raw.Exec("UPDATE Execution SET recovery_deadline=? WHERE session_id='recovering'", deadline); err != nil {
				t.Fatal(err)
			}

			listen := "127.0.0.1:0"
			tokenDir := filepath.Join(dir, "token-dir")
			tokenPath := filepath.Join(tokenDir, "owner.token")
			var tlsFlags []string
			switch failure {
			case "port in use":
				taken, err := net.Listen("tcp", listen)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = taken.Close() }()
				listen = taken.Addr().String()
			case "invalid token file":
				if err := os.MkdirAll(tokenPath, 0o700); err != nil {
					t.Fatal(err)
				}
			case "missing TLS certificate":
				tlsFlags = []string{"--tls-cert", filepath.Join(dir, "missing.pem"), "--tls-key", filepath.Join(dir, "missing.key")}
			case "bad TLS pair":
				certPath, keyPath := filepath.Join(dir, "bad.pem"), filepath.Join(dir, "bad.key")
				if err := os.WriteFile(certPath, []byte("not a certificate"), 0o600); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(keyPath, []byte("not a key"), 0o600); err != nil {
					t.Fatal(err)
				}
				tlsFlags = []string{"--tls-cert", certPath, "--tls-key", keyPath}
			}
			var startupErr error
			_, stderr := capture(t, func() {
				startupErr = run(append([]string{"serve", "--listen", listen, "--db", path, "--token-file", tokenPath}, tlsFlags...))
			})
			var listenErr *net.OpError
			switch failure {
			case "port in use":
				if !errors.As(startupErr, &listenErr) || listenErr.Op != "listen" {
					t.Fatalf("expected a listen error, got %v", startupErr)
				}
			case "invalid token file":
				// Windows refuses to open the directory, before the hub can inspect it.
				var openErr *os.PathError
				refused := errors.As(startupErr, &openErr) && openErr.Path == tokenPath
				if startupErr == nil || !refused && !strings.Contains(startupErr.Error(), "token must be a regular file") {
					t.Fatalf("expected a token file error, got %v", startupErr)
				}
			case "missing TLS certificate":
				if !errors.Is(startupErr, os.ErrNotExist) {
					t.Fatalf("expected a missing certificate error, got %v", startupErr)
				}
			case "bad TLS pair":
				if startupErr == nil || !strings.Contains(startupErr.Error(), "failed to find any PEM data") {
					t.Fatalf("expected a PEM parse error, got %v", startupErr)
				}
			}
			if failure != "invalid token file" {
				for _, created := range []string{tokenPath, tokenDir} {
					if _, err := os.Stat(created); !errors.Is(err, os.ErrNotExist) {
						t.Fatalf("failed start created %s: %v", created, err)
					}
				}
			}
			var epoch, markedMS int64
			var active, recovering sql.NullInt64
			if err := raw.QueryRow(`SELECT boot_epoch,
				(SELECT COALESCE(MAX(made_ms),0) FROM RestoreMarker),
				(SELECT recovery_deadline FROM Execution WHERE session_id='active'),
				(SELECT recovery_deadline FROM Execution WHERE session_id='recovering') FROM Meta`).Scan(&epoch, &markedMS, &active, &recovering); err != nil {
				t.Fatal(err)
			}
			if epoch != 1 || markedMS != now.UnixMilli() || active.Valid || recovering != (sql.NullInt64{Int64: deadline, Valid: true}) {
				t.Fatalf("failed start changed state: epoch %d, marker time %d, active deadline %v, recovering deadline %v", epoch, markedMS, active, recovering)
			}
			if strings.Contains(stderr, "listening") || strings.Contains(stderr, "restored backup") {
				t.Fatalf("a failed start announced %q", stderr)
			}
		})
	}
}

func TestServeSecondBindFailureClosesStore(t *testing.T) {
	origListen := serveListen
	t.Cleanup(func() { serveListen = origListen })
	bindFailed := errors.New("second bind refused")
	calls := 0
	serveListen = func(network, address string) (net.Listener, error) {
		calls++
		if calls == 1 {
			return net.Listen(network, address)
		}
		return nil, bindFailed
	}
	dir := t.TempDir()
	dbPath := filepath.Join(dir, "hub.db")
	tokenPath := filepath.Join(dir, "owner.token")
	var serveErr error
	_, stderr := capture(t, func() {
		serveErr = run([]string{"serve", "--listen", "127.0.0.1:0", "--db", dbPath, "--token-file", tokenPath})
	})
	if !errors.Is(serveErr, bindFailed) {
		t.Fatalf("expected second bind error, got %v", serveErr)
	}
	if calls != 2 {
		t.Fatalf("serveListen called %d times, want 2", calls)
	}
	if strings.Contains(stderr, "listening") || strings.Contains(stderr, "retention sweep") {
		t.Fatalf("failed second bind announced or swept: %q", stderr)
	}
	// Opening the store succeeds only if serve closed it on the second bind error.
	s, err := store.Open(dbPath, nil)
	if err != nil {
		t.Fatalf("store remained locked after second bind error: %v", err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// A hub started on a restored backup says that it runs on a new stream, once: the start consumes
// the backup's restore marker, so the next start on the same database says nothing (ADR 006).
func TestServeSaysWhenItStartsOnARestoredBackup(t *testing.T) {
	dir := t.TempDir()
	t.Setenv("HOME", dir)
	t.Setenv("USERPROFILE", dir)
	t.Setenv("AppData", dir)
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(dir, "cfg"))
	db := filepath.Join(dir, "hub.db")
	s, err := store.Open(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	_ = s.Close()
	raw, _ := sql.Open("sqlite", db)
	if err := store.MarkRestore(context.Background(), raw, time.Now()); err != nil {
		t.Fatal(err)
	}
	_ = raw.Close()
	original := serveContext
	t.Cleanup(func() { serveContext = original })
	serve := func() string {
		ctx, stop := context.WithCancel(context.Background())
		defer stop()
		serveContext = func() (context.Context, context.CancelFunc) { return ctx, stop }
		errCh := make(chan error, 1)
		_, stderr := capture(t, func() {
			go func() {
				errCh <- run([]string{"serve", "--listen", "127.0.0.1:0", "--db", db, "--token-file", filepath.Join(dir, "hub.token")})
			}()
			stop()
			select {
			case err := <-errCh:
				if err != nil {
					t.Errorf("the hub did not exit cleanly: %v", err)
				}
			case <-time.After(10 * time.Second):
				t.Error("the hub did not stop")
			}
		})
		return stderr
	}
	const said = "restored backup, so the hub runs on a new stream"
	if first := serve(); !strings.Contains(first, said) {
		t.Fatalf("the first start on the backup said %q", first)
	}
	if second := serve(); strings.Contains(second, said) {
		t.Fatalf("a later start said it again: %q", second)
	}
}

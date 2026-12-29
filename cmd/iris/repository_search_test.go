package main

import (
	"context"
	"database/sql"
	"net"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestServeBuildsPendingRepositorySearchIndexesInBackground(t *testing.T) {
	db := filepath.Join(t.TempDir(), "hub.db")
	s, err := store.Open(db, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	info, err := s.Call(t.Context(), "sessions", store.Request{
		Client: "claude", Host: "serve-host", SessionID: "serve-search",
		Cwd: "/repo/serve-search", Worktree: "/repo/serve-search", RootCommit: "serve-search", Source: "hook",
	})
	if err != nil {
		t.Fatal(err)
	}
	repo := info["repository_id"].(string)
	if _, err := s.Call(t.Context(), "messages", store.Request{
		ExecutionID: info["execution_id"].(string),
		Generation:  info["generation"].(int64),
		Key:         "serve-search-msg-1",
		To:          []string{info["agent"].(map[string]any)["name"].(string)},
		Subject:     "background build",
		Body:        "Indexed by iris serve",
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s = nil

	originalContext, originalListen := serveContext, serveListen
	defer func() { serveContext, serveListen = originalContext, originalListen }()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	serveContext = func() (context.Context, context.CancelFunc) { return ctx, stop }
	binds, listening := 0, make(chan struct{})
	serveListen = func(network, address string) (net.Listener, error) {
		listener, err := net.Listen(network, address)
		if binds++; binds == 2 {
			close(listening)
		}
		return listener, err
	}

	_, stderr := capture(t, func() {
		done := make(chan error, 1)
		go func() {
			done <- run([]string{"serve", "--listen", "127.0.0.1:0", "--db", db, "--token-file", filepath.Join(filepath.Dir(db), "hub.token")})
		}()
		select {
		case <-listening:
		case <-time.After(hangLimit):
			t.Error("the hub did not listen")
			stop()
			return
		}
		raw, err := sql.Open("sqlite", db)
		if err != nil {
			t.Error(err)
		} else {
			defer func() { _ = raw.Close() }()
			ready := false
			for deadline := time.Now().Add(10 * time.Second); time.Now().Before(deadline); time.Sleep(10 * time.Millisecond) {
				if raw.QueryRow(`SELECT ready FROM RepositorySearchIndex WHERE repository_id=?`, repo).Scan(&ready) == nil && ready {
					break
				}
			}
			if !ready {
				t.Errorf("iris serve did not build RepositorySearchIndex for %s in the background", repo)
			}
		}
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the hub did not stop cleanly: %v", err)
			}
		case <-time.After(hangLimit):
			t.Error("the hub did not stop")
		}
	})
	if stderr == "" {
		t.Fatal("expected serve startup output")
	}
}

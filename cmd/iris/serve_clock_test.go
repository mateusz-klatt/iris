package main

import (
	"context"
	"database/sql"
	"net"
	"path/filepath"
	"regexp"
	"testing"
	"time"
)

// serveFor runs a hub on db, tells it to stop once it has listened for the given time, and returns
// what it wrote to stderr. The stop has to be a clean one.
func serveFor(t *testing.T, db string, up time.Duration) string {
	t.Helper()
	originalContext, originalListen := serveContext, serveListen
	defer func() { serveContext, serveListen = originalContext, originalListen }()
	ctx, stop := context.WithCancel(context.Background())
	defer stop()
	serveContext = func() (context.Context, context.CancelFunc) { return ctx, stop }
	// The second bind is the one that serves, and by then the store is open and its clocks run.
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
			time.Sleep(up)
		case <-time.After(10 * time.Second):
			t.Error("the hub did not listen")
		}
		stop()
		select {
		case err := <-done:
			if err != nil {
				t.Errorf("the hub did not stop cleanly: %v", err)
			}
		case <-time.After(10 * time.Second):
			t.Error("the hub did not stop")
		}
	})
	return stderr
}

// The hub sweeps at its start and then every hour, and each sweep saves its clocks. What it counts
// after the first sweep of a short run is saved by the stop alone (ADR 047).
func TestServeSavesTheTimeItCountedWhenItStops(t *testing.T) {
	db := filepath.Join(t.TempDir(), "hub.db")
	saved := func() (ms int64) {
		t.Helper()
		raw, err := sql.Open("sqlite", db)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = raw.Close() }()
		if err = raw.QueryRow("SELECT saved_ms FROM RetryClock").Scan(&ms); err != nil {
			t.Fatal(err)
		}
		return ms
	}
	serveFor(t, db, 0)
	before := saved()
	const up = 300 * time.Millisecond
	serveFor(t, db, up)
	if counted := time.Duration(saved()-before) * time.Millisecond; counted < up {
		t.Fatalf("the hub ran for %v and saved %v of it", up, counted)
	}
}

func TestServeStopsWhenItCannotSaveItsClocks(t *testing.T) {
	db := filepath.Join(t.TempDir(), "hub.db")
	serveFor(t, db, 0)
	raw, err := sql.Open("sqlite", db)
	if err != nil {
		t.Fatal(err)
	}
	if _, err = raw.Exec("CREATE TRIGGER no_save BEFORE UPDATE ON RetryClock BEGIN SELECT RAISE(ABORT,'refused by the test'); END"); err != nil {
		t.Fatal(err)
	}
	if err = raw.Close(); err != nil {
		t.Fatal(err)
	}
	// The time counted in these milliseconds is what the stop has to save.
	stderr := serveFor(t, db, 10*time.Millisecond)
	if !regexp.MustCompile(`clocks were not saved.*refused by the test`).MatchString(stderr) {
		t.Fatalf("the hub did not say that its clocks were not saved: %q", stderr)
	}
}

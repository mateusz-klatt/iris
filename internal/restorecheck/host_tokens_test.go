package restorecheck

import (
	"bytes"
	"context"
	"database/sql"
	"errors"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/store"
)

type checkOutput func([]byte) (int, error)

func (write checkOutput) Write(p []byte) (int, error) { return write(p) }

func TestRestoreCheckSeparatesProductionPolicyFromEnforcedRehearsal(t *testing.T) {
	for _, tc := range []struct {
		name        string
		saved       bool
		require     bool
		marked      bool
		want        string
		copiedCount int
	}{
		{"compatibility destination", false, false, true, "", 2},
		{"forced marked", false, true, true, "2 active copied named credentials", 2},
		{"forced unmarked", false, true, false, "1 active unbound named credential", 2},
		{"saved marked", true, false, true, "1 active copied named credential", 1},
	} {
		t.Run(tc.name, func(t *testing.T) {
			ctx := t.Context()
			source := backup(t, true)
			sourceStore, err := store.OpenWithHostTokens(source, nil, "", tc.saved)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = sourceStore.Close() })
			if _, err := sourceStore.AddHostToken(ctx, "copied-bound", "laptop"); err != nil {
				t.Fatal(err)
			}
			if !tc.saved {
				if _, err := sourceStore.AddToken(ctx, "copied-legacy"); err != nil {
					t.Fatal(err)
				}
			}
			if err := sourceStore.Close(); err != nil {
				t.Fatal(err)
			}
			if tc.marked {
				markBackup(t, source)
			}
			before, err := os.ReadFile(source)
			if err != nil {
				t.Fatal(err)
			}
			scratch := filepath.Join(t.TempDir(), "scratch")
			scratchDB := filepath.Join(scratch, "hub.db")
			var output bytes.Buffer
			preflightSeen := false
			originalDial := dialWatch
			t.Cleanup(func() { dialWatch = originalDial })
			dialWatch = func(ctx context.Context, target string, opt *websocket.DialOptions) (*websocket.Conn, *http.Response, error) {
				address, err := url.Parse(target)
				if err != nil {
					return nil, nil, err
				}
				if query := address.Query(); query.Get("generation") != "1" || query.Get("execution_id") == "" {
					t.Errorf("watch omitted the rehearsal generation or Execution: %v", query)
				}
				return originalDial(ctx, target, opt)
			}
			out := io.MultiWriter(&output, checkOutput(func(p []byte) (int, error) {
				if bytes.Contains(p, []byte("production host-token policy")) {
					preflightSeen = true
					raw, err := os.ReadFile(scratchDB)
					if err != nil || !bytes.Equal(raw, before) {
						t.Errorf("scratch copy changed before its production policy was reported: %v", err)
					}
				}
				return len(p), nil
			}))

			err = RunWithHostTokens(ctx, source, scratch, tc.require, out)
			if tc.want == "" {
				if err != nil || !strings.Contains(output.String(), "snapshot compatibility, destination compatibility") || strings.Contains(output.String(), "FAIL") {
					t.Fatalf("compatibility destination: %v\n%s", err, output.String())
				}
			} else if err == nil || !strings.Contains(err.Error(), tc.want) || strings.Contains(err.Error(), "of the restore checks failed") {
				t.Fatalf("expected only the production refusal, got %v\n%s", err, output.String())
			} else if remedy := "mark-restored --require-host-tokens"; tc.marked != strings.Contains(err.Error(), remedy) || !strings.Contains(output.String(), "FAIL "+err.Error()) {
				// Only copied credentials are what that command revokes, so only their refusal names
				// it, and the FAIL line carries the same text. (An unmarked backup's warning names
				// mark-restored for the restore marker, which is a different remedy.)
				t.Fatalf("remedy %q named %v, want %v: %v", remedy, !tc.marked, tc.marked, err)
			}
			if !preflightSeen {
				t.Fatal("production policy was not reported")
			}
			report := output.String()
			for _, want := range []string{"ok   the restored hub answers status", "ok   a session presenting a generation", "ok   a terminal generation 1", "ok   a monitor whose cursor is ahead of the restored history gets a reset"} {
				if !strings.Contains(report, want) {
					t.Fatalf("missing rehearsal result %q:\n%s", want, report)
				}
			}
			if tc.marked != strings.Contains(report, "runs on a new stream") || tc.marked == strings.Contains(report, "warn the backup has no restore marker") {
				t.Fatalf("wrong restore marker outcome:\n%s", report)
			}
			after, err := os.ReadFile(source)
			if err != nil || !bytes.Equal(before, after) {
				t.Fatalf("source backup changed: %v", err)
			}
			if !tc.saved {
				if _, err := os.Lstat(source + ".host-tokens"); !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("source gained an enforcement sidecar: %v", err)
				}
			}
			db, err := sql.Open("sqlite", scratchDB)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = db.Close() }()
			var retired int
			if err := db.QueryRow("SELECT COUNT(*) FROM HostToken WHERE name IN ('copied-bound','copied-legacy') AND revoked_ms IS NOT NULL").Scan(&retired); err != nil || retired != tc.copiedCount {
				t.Fatalf("revoked %d copied credentials, want %d: %v", retired, tc.copiedCount, err)
			}
			var mode string
			if err := db.QueryRow("SELECT mode FROM HostTokenPolicy WHERE id=1").Scan(&mode); err != nil || mode != "enforced" {
				t.Fatalf("scratch rehearsal policy %q: %v", mode, err)
			}
		})
	}
}

func TestEnforcedRestoreCheckReportsWhenNoActiveSessionCanEnroll(t *testing.T) {
	ctx := t.Context()
	source := backup(t, false)
	s, err := store.Open(source, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	if _, err := s.Call(ctx, "sessions", store.Request{Host: "host with whitespace", Client: "codex", SessionID: "s1", Cwd: "/repo", Worktree: "/repo", Source: "hook"}); err != nil {
		t.Fatal(err)
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := RunWithHostTokens(ctx, source, filepath.Join(t.TempDir(), "scratch"), true, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	for _, want := range []string{"1 of 1 sessions active at backup time are recovering", "no active session in the backup is eligible for machine enrollment", "gets a reset"} {
		if !strings.Contains(out.String(), want) {
			t.Fatalf("missing %q:\n%s", want, out.String())
		}
	}
}

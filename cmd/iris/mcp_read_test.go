package main

import (
	"fmt"
	"io"
	"io/fs"
	"maps"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// The files of a session refuse a read as they refuse any other call. But only the other call may say so to
// doctor, because nothing that a read leaves on this computer depends on what it found (ADR 057). The
// process is connected here as iris mcp connects it, and the files are real.
func TestAReadGoesByTheFilesOfItsSessionAndRecordsNothing(t *testing.T) {
	previous := newBindingSessions
	t.Cleanup(func() { newBindingSessions = previous })
	newBindingSessions = func(token string) *hook.Sessions {
		// On a slow disk the log would otherwise give up, and the last check would fail.
		return hook.NewTestSessions(token, nil, func(time.Duration) <-chan time.Time { return nil })
	}
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/bind" && r.URL.Path != hubclient.BindExistingPath {
			t.Errorf("unexpected hub request %s", r.URL.Path)
		}
		_, _ = io.WriteString(w, `{"execution_id":"ex","generation":3,"repository_id":"rp","session_id":"s"}`)
	}))
	t.Cleanup(hub.Close)

	for name, c := range map[string]struct {
		live, ended string
		refused     bool
	}{
		"no files":                 {},
		"a live session":           {live: "3\n"},
		"an earlier end":           {live: "3\n", ended: "2\n"},
		"a session that has ended": {ended: "3\n", refused: true},
		"a later generation":       {live: "4\n", refused: true},
		"a damaged generation":     {live: "three\n", refused: true},
		"a damaged end marker":     {live: "3\n", ended: "three\n", refused: true},
	} {
		for _, bound := range []bool{false, true} {
			t.Run(fmt.Sprintf("%s, bound %v", name, bound), func(t *testing.T) {
				dir := t.TempDir()
				token := filepath.Join(dir, "hub.token")
				env := map[string]string{"IRIS_HUB_URL": hub.URL, "CLAUDE_CODE_SESSION_ID": "s"}
				getenv := func(key string) string { return env[key] }
				config := (hubclient.EnvConfig{Getenv: getenv, DefaultTokenFile: token}).Load()
				resolver := &binding.Resolver{
					Hub: &hubclient.Client{Config: config}, Client: "claude", Host: "h", CWD: dir, Getenv: getenv,
					Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
				}
				sessions, err := bindingSessions(resolver, config)
				if err != nil {
					t.Fatal(err)
				}
				if bound {
					if _, _, err = resolver.ResolveCall(t.Context(), "", "", ""); err != nil {
						t.Fatal(err)
					}
				}
				if err = sessions.Protect(); err != nil {
					t.Fatal(err)
				}
				evidence, err := sessions.InspectEvidence("claude", "s", time.Time{}, false, false)
				if err != nil {
					t.Fatal(err)
				}
				for suffix, text := range map[string]string{"": c.live, ".ended": c.ended} {
					if text == "" {
						continue
					}
					if err = os.WriteFile(evidence.BasePath+suffix, []byte(text), 0o600); err != nil {
						t.Fatal(err)
					}
				}

				before := filesBelow(t, dir)
				b, err := resolver.ReadCall(t.Context(), "", "", "")
				if (err != nil) != c.refused || err != nil && !binding.SessionGone(err) || err == nil && b.ExecutionID != "ex" {
					t.Errorf("read for %+v, %v, want it refused: %v", b, err, c.refused)
				}
				if after := filesBelow(t, dir); !maps.Equal(after, before) {
					t.Errorf("the read changed the files\n%q\nto\n%q", before, after)
				}

				if _, _, err = resolver.ResolveCall(t.Context(), "", "", ""); (err != nil) != c.refused {
					t.Errorf("the call got %v, want it refused: %v", err, c.refused)
				}
				recorded, err := hook.ReadRecentObservations(token, 10)
				if err != nil {
					t.Fatal(err)
				}
				if (len(recorded) > 0) != c.refused {
					t.Errorf("the call recorded %+v, want a refusal there: %v", recorded, c.refused)
				}
			})
		}
	}
}

// filesBelow has every file below dir with its content.
func filesBelow(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		files[path] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

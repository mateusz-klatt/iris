package main

import (
	"context"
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
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// The files of a session refuse a read as they refuse any other call. But only the other call may say so to
// doctor, because nothing that a read leaves on this computer depends on what it found (ADR 057). The
// process is connected here as iris mcp connects it, and the files are real.
func TestAReadGoesByTheFilesOfItsSessionAndRecordsNothing(t *testing.T) {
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
				resolver, dir, token, path := connectedProcess(t, hub.URL)
				if bound {
					if _, _, err := resolver.ResolveCall(t.Context(), "", "", ""); err != nil {
						t.Fatal(err)
					}
				}
				for suffix, text := range map[string]string{"": c.live, ".ended": c.ended} {
					if text == "" {
						continue
					}
					if err := os.WriteFile(path+suffix, []byte(text), 0o600); err != nil {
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

// connectedProcess is a process for the session s, connected as iris mcp connects it. Everything that it writes is
// below dir, and path is where its hooks write about the session.
func connectedProcess(t *testing.T, hubURL string) (resolver *binding.Resolver, dir, token, path string) {
	t.Helper()
	previous := newBindingSessions
	t.Cleanup(func() { newBindingSessions = previous })
	newBindingSessions = func(token string) *hook.Sessions {
		// On a slow disk the log would otherwise give up, and a test that looks for an entry would fail.
		return hook.NewTestSessions(token, nil, func(time.Duration) <-chan time.Time { return nil })
	}
	dir = t.TempDir()
	token = filepath.Join(dir, "hub.token")
	env := map[string]string{"IRIS_HUB_URL": hubURL, "CLAUDE_CODE_SESSION_ID": "s"}
	getenv := func(key string) string { return env[key] }
	config := (hubclient.EnvConfig{Getenv: getenv, DefaultTokenFile: token}).Load()
	resolver = &binding.Resolver{
		Hub: &hubclient.Client{Config: config}, Client: "claude", Host: "h", CWD: dir, Getenv: getenv,
		Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
	}
	sessions, err := bindingSessions(resolver, config)
	if err != nil {
		t.Fatal(err)
	}
	if err = sessions.Protect(); err != nil {
		t.Fatal(err)
	}
	evidence, err := sessions.InspectEvidence("claude", "s", time.Time{}, false, false)
	if err != nil {
		t.Fatal(err)
	}
	return resolver, dir, token, evidence.BasePath
}

// A process can continue a session itself, where no hook did. Only the exact record that its shim wrote stands for
// such a child. So a read needs what any other call needs: that record, a client that lives, and a call that names
// no handle. Here too only the other call may say what it refused. And a read takes no lock, so it doesn't make
// the lock file either, which the other call does.
func TestAReadWithAChildThatNoHookKnowsGoesByItsRecord(t *testing.T) {
	const prior, child, other = "ex_aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", "ex_bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb", "ex_cccccccccccccccccccccccccccccccc"
	hub := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/bind" {
			t.Errorf("unexpected hub request %s", r.URL.Path)
		}
		_, _ = fmt.Fprintf(w, `{"execution_id":%q,"generation":3,"repository_id":"rp","session_id":"s","hook_seen":false,"prior_execution_id":%q,"capabilities":[%q],"creation_source":"shim","creation_proof":"shim_succession"}`,
			child, prior, hubclient.SuccessionProofCapability)
	}))
	t.Cleanup(hub.Close)
	recordAfter := func(prior string) string {
		t.Helper()
		raw, err := sessionproof.EncodeRecord(sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child, PriorGeneration: 2, PriorExecutionID: prior,
		})
		if err != nil {
			t.Fatal(err)
		}
		return string(raw)
	}

	for name, c := range map[string]struct {
		// files has what becomes of the files meanwhile. Without a text the file is gone.
		files   map[string]string
		exited  bool
		handle  string
		refused bool
	}{
		"nothing has changed":             {},
		"the client has exited":           {exited: true, refused: true},
		"the call names it":               {handle: child, refused: true},
		"no record":                       {files: map[string]string{".execution": ""}, refused: true},
		"a damaged record":                {files: map[string]string{".execution": "{}\n"}, refused: true},
		"a record after another session":  {files: map[string]string{".execution": recordAfter(other)}, refused: true},
		"a later generation":              {files: map[string]string{"": "4\n"}, refused: true},
		"the end of an earlier session":   {files: map[string]string{".ended": "1\n"}},
		"the end of the session before":   {files: map[string]string{".ended": "2\n"}, refused: true},
		"no generation, and it still can": {files: map[string]string{"": ""}},
	} {
		t.Run(name, func(t *testing.T) {
			resolver, dir, token, path := connectedProcess(t, hub.URL)
			alive := true
			resolver.ParentAlive = func() bool { return alive }
			resolver.SuccessionEnabled = func(context.Context) bool { return true }
			write := func(files map[string]string) {
				t.Helper()
				for suffix, text := range files {
					err := os.WriteFile(path+suffix, []byte(text), 0o600)
					if text == "" {
						err = os.Remove(path + suffix)
					}
					if err != nil {
						t.Fatal(err)
					}
				}
			}
			write(map[string]string{"": "3\n", ".execution": recordAfter(prior)})
			if b, _, err := resolver.ResolveCall(t.Context(), "", "", ""); err != nil || !b.Class.IsHooklessSuccession() {
				t.Fatalf("the process keeps no such child: %+v, %v", b, err)
			}
			write(c.files)
			alive = !c.exited
			lock := filepath.Join(filepath.Dir(path), ".lock")
			if err := os.Remove(lock); err != nil {
				t.Fatal(err)
			}

			before := filesBelow(t, dir)
			b, err := resolver.ReadCall(t.Context(), c.handle, "", "")
			if (err != nil) != c.refused || err != nil && !binding.SessionGone(err) || err == nil && b.ExecutionID != child {
				t.Errorf("read for %+v, %v, want it refused: %v", b, err, c.refused)
			}
			if after := filesBelow(t, dir); !maps.Equal(after, before) {
				t.Errorf("the read changed the files\n%q\nto\n%q", before, after)
			}

			if _, _, err = resolver.ResolveCall(t.Context(), c.handle, "", ""); (err != nil) != c.refused {
				t.Errorf("the call got %v, want it refused: %v", err, c.refused)
			}
			if _, err = os.Stat(lock); err != nil {
				t.Errorf("the call took no lock, so this shows nothing: %v", err)
			}
			recorded, err := hook.ReadRecentObservations(token, 10)
			if err != nil {
				t.Fatal(err)
			}
			if byFiles := c.refused && c.files != nil; (len(recorded) > 0) != byFiles {
				t.Errorf("the call recorded %+v, want a refusal there: %v", recorded, byFiles)
			}
		})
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

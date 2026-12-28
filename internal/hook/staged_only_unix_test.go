//go:build !windows

package hook

import (
	"context"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestReducedScopeStagedOnlyVerification(t *testing.T) {
	t.Run("one-call and two-call reduced scope verify staged-only changes", func(t *testing.T) {
		clock := &hookClock{wall: time.Unix(1800000000, 0)}
		s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), clock)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = s.Close() }()
		srv := httptest.NewUnstartedServer(nil)
		srv.Config.Handler = hub.New(s, "secret", []string{srv.Listener.Addr().String()})
		srv.Start()
		defer srv.Close()

		for _, tc := range []struct {
			name          string
			cachedCapable bool
			submodules    []string
		}{
			{"two-call-discover", false, []string{"lib"}},
			{"one-call-cached", true, []string{"lib"}},
			{"two-call-no-submodules", false, nil},
			{"one-call-no-submodules", true, nil},
		} {
			t.Run(tc.name, func(t *testing.T) {
				// Each session has a worktree of its own, because the hub claims nothing in one that several
				// share. And each has a repository of its own, so that no claim of another case counts here.
				root, remote, rootCommit := t.TempDir(), "https://example.invalid/team/"+tc.name+".git", digest(tc.name)+"00000000"
				gitDir := filepath.Join(root, ".git")
				if err := os.MkdirAll(gitDir, 0o700); err != nil {
					t.Fatal(err)
				}
				if err := os.WriteFile(filepath.Join(gitDir, "index"), []byte("idx"), 0o600); err != nil {
					t.Fatal(err)
				}
				env := failureEnv(t)
				getenv := func(key string) string {
					if key == "IRIS_HUB_URL" {
						return srv.URL
					}
					return env(key)
				}
				m := sessionsFor(env)
				m.mono = stands
				reduced := breaker{
					V: 1, Worktree: root, Scope: scopeReduced,
					NextFullMS: clock.Now().Add(time.Minute).UnixMilli(),
					CooldownMS: time.Minute.Milliseconds(),
				}
				m.SetBreaker(root, reduced)
				m.SetCapable(srv.URL, tc.cachedCapable)

				head := "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa"
				statusMap := map[string]string{}
				var diffOut []string
				diffCalls := 0
				client := &hubclient.Client{Config: hubURL(srv.URL)}
				run := func(event, callID string) Output {
					t.Helper()
					payload := fmt.Sprintf(`{"session_id":%s,"cwd":%s,"tool_name":"Bash","tool_use_id":%s,"tool_input":{"command":"git"}}`, quote("s-"+tc.name), quote(root), quote(callID))
					return Runner{
						ClientName: "claude", EventName: event, Stdin: strings.NewReader(payload),
						Getenv: getenv, Memory: m, Hub: client, Now: clock.Now,
						Host:     func() string { return "unix-host" },
						Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{PID: 7, StartMS: 8, Name: "claude"}, nil },
						Find: func(string) (gitinfo.Repo, error) {
							return gitinfo.Repo{
								Worktree: root, GitDir: gitDir, CommonDir: gitDir,
								RemoteURL: remote, RootCommit: rootCommit,
								Branch: "main", HeadOID: head,
							}, nil
						},
						IndexID:  func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{Size: 3}, nil },
						Gitlinks: func(context.Context, string) ([]string, error) { return tc.submodules, nil },
						Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
							return statusMap, nil
						},
						DiffIndexCached: func(context.Context, string, string) ([]string, error) {
							diffCalls++
							return diffOut, nil
						},
						ShellDeadline: time.Hour, after: never, logAfter: never, lockClock: stands,
					}.Run()
				}

				// before at head A, then soft reset to head B with untouched staged lib & a.txt.
				run("PreToolUse", "tc-1")
				if !m.Capable(srv.URL) {
					t.Fatalf("expected shell_scope capability recorded for %s", srv.URL)
				}
				if !tc.cachedCapable {
					// Exercise two-call discovery (sess != nil -> ReconcileScoped) on after too.
					m.SetCapable(srv.URL, false)
				}
				// Without submodules the first hook ran full and ended the trip. The one after the
				// command starts out reduced again, and still has the witness when it runs full.
				m.SetBreaker(root, reduced)
				head = "cccccccccccccccccccccccccccccccccccccccc"
				statusMap = map[string]string{"lib": "M ", "a.txt": "A "}
				diffOut = nil
				out := run("PostToolUse", "tc-1")
				if out.Exit != 0 || diffCalls != 1 || strings.Contains(string(out.Stdout), "Shell edit detected") {
					t.Fatalf("reduced staged-only exit=%d diffCalls=%d stdout=%s", out.Exit, diffCalls, out.Stdout)
				}
				// The hub took that snapshot without a claim: a file that is new after it is the only one claimed.
				statusMap = map[string]string{"lib": "M ", "a.txt": "A ", "new.txt": "??"}
				run("PostToolUse", "tc-2")
				if claimed := claimedIn(t, client, remote, rootCommit); !slices.Equal(claimed, []string{"new.txt"}) {
					t.Fatalf("the hub claimed %v, want only new.txt", claimed)
				}
			})
		}
	})

	t.Run("reduced-due fallback to plain full reconcile when hub lacks shell_scope", func(t *testing.T) {
		now := time.Unix(1800000000, 0)
		root := t.TempDir()
		gitDir := filepath.Join(root, ".git")
		if err := os.MkdirAll(gitDir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(gitDir, "index"), []byte("idx"), 0o600); err != nil {
			t.Fatal(err)
		}
		env := failureEnv(t)
		m := sessionsFor(env)
		m.SetBreaker(root, breaker{
			V: 1, Worktree: root, Scope: scopeReduced,
			NextFullMS: now.Add(time.Minute).UnixMilli(),
			CooldownMS: time.Minute.Milliseconds(),
		})
		var plainReqs []hubclient.ReconcileRequest
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			switch req.URL.Path {
			case "/v1/sessions":
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"execution_id":"ex_plain","generation":1,"capabilities":["file_claims"]}`))}, nil
			case "/v1/shell/reconcile":
				var dec hubclient.ReconcileRequest
				_ = json.Unmarshal(raw, &dec)
				plainReqs = append(plainReqs, dec)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"message":"","conflicts":[]}`))}, nil
			default:
				return nil, fmt.Errorf("unexpected route %s", req.URL.Path)
			}
		})
		head := "1111111111111111111111111111111111111111"
		statusMap := map[string]string{}
		run := func(event, callID string) {
			t.Helper()
			payload := fmt.Sprintf(`{"session_id":"s-plain","cwd":%s,"tool_name":"Bash","tool_use_id":%s,"tool_input":{"command":"git"}}`, quote(root), quote(callID))
			Runner{
				ClientName: "claude", EventName: event, Stdin: strings.NewReader(payload),
				Getenv: env, Memory: m, Now: func() time.Time { return now },
				Hub:      &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}},
				Host:     func() string { return "unix-host" },
				Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{PID: 9, StartMS: 10, Name: "claude"}, nil },
				Find: func(string) (gitinfo.Repo, error) {
					return gitinfo.Repo{Worktree: root, GitDir: gitDir, CommonDir: gitDir, Branch: "main", HeadOID: head}, nil
				},
				Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					return statusMap, nil
				},
				DiffIndexCached: func(context.Context, string, string) ([]string, error) { return nil, nil },
				ShellDeadline:   time.Hour, after: never, logAfter: never, lockClock: stands,
			}.Run()
		}

		run("PreToolUse", "p1")
		// Keep breaker reduced for after so it walks the same fallback branch on after.
		m.SetBreaker(root, breaker{
			V: 1, Worktree: root, Scope: scopeReduced,
			NextFullMS: now.Add(time.Minute).UnixMilli(),
			CooldownMS: time.Minute.Milliseconds(),
		})
		head = "2222222222222222222222222222222222222222"
		statusMap = map[string]string{"a.txt": "M "}
		run("PostToolUse", "p1")
		if len(plainReqs) != 2 || !plainReqs[1].StagedVerified || len(plainReqs[1].StagedChanged) != 0 {
			t.Fatalf("plain fallback reqs = %+v", plainReqs)
		}
	})
}

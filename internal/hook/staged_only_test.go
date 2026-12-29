package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

func runHookGit(t *testing.T, dir string, args ...string) string {
	t.Helper()
	cmd := exec.Command("git", args...)
	cmd.Dir = dir
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v\n%s", args, err, out)
	}
	return strings.TrimSpace(string(out))
}

type twoCallOnlyHub struct {
	client *hubclient.Client
	reqs   []hubclient.ReconcileRequest
}

func (h *twoCallOnlyHub) RegisterSession(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	return h.client.RegisterSession(ctx, req)
}
func (h *twoCallOnlyHub) Touch(ctx context.Context, req hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	return h.client.Touch(ctx, req)
}
func (h *twoCallOnlyHub) EndExecution(ctx context.Context, id string, gen int) error {
	return h.client.EndExecution(ctx, id, gen)
}
func (h *twoCallOnlyHub) Reconcile(ctx context.Context, req hubclient.ReconcileRequest) (hubclient.CheckResponse, error) {
	h.reqs = append(h.reqs, req)
	return h.client.Reconcile(ctx, req)
}

func TestStagedOnlyShellReconciliationEndToEnd(t *testing.T) {
	for _, mode := range []string{"one-call", "two-call"} {
		t.Run(mode, func(t *testing.T) {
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

			root := t.TempDir()
			runHookGit(t, root, "init", "-q")
			runHookGit(t, root, "remote", "add", "origin", "https://example.invalid/team/staged640.git")
			runHookGit(t, root, "config", "user.name", "Test")
			runHookGit(t, root, "config", "user.email", "test@example.invalid")
			write := func(name, body string) {
				t.Helper()
				if err := os.WriteFile(filepath.Join(root, name), []byte(body), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			write("a.txt", "v1\n")
			write("del.txt", "del\n")
			runHookGit(t, root, "add", ".")
			runHookGit(t, root, "commit", "-q", "-m", "c1")

			write("a.txt", "v2\n")
			write("added.txt", "add\n")
			runHookGit(t, root, "rm", "-q", "del.txt")
			runHookGit(t, root, "add", ".")
			runHookGit(t, root, "commit", "-q", "-m", "c2")
			c2 := runHookGit(t, root, "rev-parse", "HEAD")

			// Holder session claims a.txt from another worktree.
			direct := &hubclient.Client{Config: hubURL(srv.URL)}
			repoInfo, err := gitinfo.Find(root)
			if err != nil {
				t.Fatal(err)
			}
			holder, err := direct.RegisterSession(t.Context(), hubclient.SessionRequest{
				Client: "claude", Host: "other-host", SessionID: "holder", CWD: "/other", Worktree: "/other",
				RemoteURL: repoInfo.RemoteURL, RootCommit: repoInfo.RootCommit, Source: "hook",
			})
			if err != nil {
				t.Fatal(err)
			}
			if _, err := s.Call(t.Context(), "claim", store.Request{
				ExecutionID: holder.ExecutionID, Generation: int64(holder.Generation),
				Key: "hold-a", Path: "a.txt", Kind: "exact",
			}); err != nil {
				t.Fatal(err)
			}
			claimPaths := func() []string {
				t.Helper()
				res, err := s.Call(t.Context(), "claims", store.Request{RepositoryID: holder.RepositoryID})
				if err != nil {
					t.Fatal(err)
				}
				rows, _ := res["claims"].([]map[string]any)
				out := make([]string, 0, len(rows))
				for _, c := range rows {
					out = append(out, c["path"].(string))
				}
				return out
			}

			env := failureEnv(t)
			tokenPath := env("IRIS_TOKEN_FILE")
			if err := os.WriteFile(filepath.Join(filepath.Dir(tokenPath), "client.json"), []byte(`{"hub_url":`+quote(srv.URL)+`,"session_succession":true}`), 0o600); err != nil {
				t.Fatal(err)
			}
			var testHub Hub = direct
			var twoCall *twoCallOnlyHub
			if mode == "two-call" {
				twoCall = &twoCallOnlyHub{client: direct}
				testHub = twoCall
			}
			diffCalls := 0
			runShell := func(event, callID string) Output {
				t.Helper()
				payload := fmt.Sprintf(`{"session_id":"s1","cwd":%s,"tool_name":"Bash","tool_use_id":%s,"tool_input":{"command":"git"}}`, quote(root), quote(callID))
				return Runner{
					ClientName: "claude", EventName: event, Stdin: strings.NewReader(payload),
					Getenv: env, Hub: testHub, Host: func() string { return "win-host" },
					Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{PID: 42, StartMS: 99, Name: "claude"}, nil },
					DiffIndexCached: func(ctx context.Context, r, treeish string) ([]string, error) {
						diffCalls++
						return gitinfo.DiffIndexCached(ctx, r, treeish)
					},
					ShellDeadline: time.Hour, after: never, logAfter: never, lockClock: stands,
				}.Run()
			}

			// 1. Pure git reset --soft HEAD~1: zero warnings, zero new claims on added.txt/del.txt.
			runShell("PreToolUse", "call-soft")
			runHookGit(t, root, "reset", "--soft", "HEAD~1")
			out := runShell("PostToolUse", "call-soft")
			if strings.Contains(string(out.Stdout), "Shell edit detected") {
				t.Fatalf("pure reset --soft warned: %s", out.Stdout)
			}
			if diffCalls != 1 {
				t.Fatalf("diffCalls = %d, want 1", diffCalls)
			}
			if claims := claimPaths(); len(claims) != 1 || claims[0] != "a.txt" {
				t.Fatalf("unexpected claims after pure reset --soft: %+v", claims)
			}
			if twoCall != nil && (len(twoCall.reqs) < 2 || !twoCall.reqs[1].StagedVerified || len(twoCall.reqs[1].StagedChanged) != 0) {
				t.Fatalf("two-call after req = %+v", twoCall.reqs)
			}

			// 2. git reset --soft HEAD~1 + real edit & stage of a.txt -> warns on a.txt ONLY, not added.txt.
			runHookGit(t, root, "reset", "--hard", "-q", c2)
			runShell("PreToolUse", "call-compound")
			runHookGit(t, root, "reset", "--soft", "HEAD~1")
			write("a.txt", "v3-edited\n")
			runHookGit(t, root, "add", "a.txt")
			out2 := runShell("PostToolUse", "call-compound")
			if !strings.Contains(string(out2.Stdout), "Shell edit detected") || !strings.Contains(string(out2.Stdout), "a.txt") {
				t.Fatalf("compound edit did not warn on a.txt: %s", out2.Stdout)
			}
			if claims := claimPaths(); len(claims) != 1 || claims[0] != "a.txt" {
				t.Fatalf("untouched added.txt/del.txt should stay unclaimed: %+v", claims)
			}

			// 3. HEAD-unchanged real edit + stage -> fast path calls DiffIndexCached 0 times and claims new.txt.
			runHookGit(t, root, "reset", "--hard", "-q", c2)
			beforeFast := diffCalls
			runShell("PreToolUse", "call-fast")
			write("new.txt", "brand-new\n")
			runHookGit(t, root, "add", "new.txt")
			runShell("PostToolUse", "call-fast")
			if diffCalls != beforeFast {
				t.Fatalf("HEAD-unchanged fast path called DiffIndexCached (%d -> %d)", beforeFast, diffCalls)
			}
			claims := claimPaths()
			foundNew := false
			for _, p := range claims {
				if p == "new.txt" {
					foundNew = true
				}
			}
			if !foundNew {
				t.Fatalf("HEAD-unchanged staged edit new.txt was not claimed: %+v", claims)
			}

			// 4. git commit moves HEAD with zero newly-appearing Y==' ' paths -> skips DiffIndexCached.
			beforeCommit := diffCalls
			runShell("PreToolUse", "call-commit")
			runHookGit(t, root, "commit", "-q", "-m", "c3")
			runShell("PostToolUse", "call-commit")
			if diffCalls != beforeCommit {
				t.Fatalf("git commit called DiffIndexCached (%d -> %d)", beforeCommit, diffCalls)
			}
		})
	}
}

func TestShellWitnessPreDispatchInvalidationAndGuards(t *testing.T) {
	t.Run("failed before clears prior witness before dispatch", func(t *testing.T) {
		env := failureEnv(t)
		m := sessionsFor(env)
		root := "/repo/w1"
		head := "1111111111111111111111111111111111111111"
		statusMap := map[string]string{}
		failNext := false
		var seen []hubclient.ShellSessionRequest

		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			var dec hubclient.ShellSessionRequest
			_ = json.Unmarshal(raw, &dec)
			seen = append(seen, dec)
			if failNext {
				if _, err := os.Stat(m.shellWitnessPath(ClientClaude, "s1", "")); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("before dispatched with a stale receipt: %v", err)
				}
				return &http.Response{StatusCode: http.StatusInternalServerError, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"internal","message":"boom"}}`))}, nil
			}
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"session":{"execution_id":"ex_1","generation":1,"capabilities":["file_claims"]}}`))}, nil
		})
		run := func(event, callID string) {
			t.Helper()
			payload := fmt.Sprintf(`{"session_id":"s1","cwd":%s,"tool_name":"Bash","tool_call_id":%s,"tool_input":{"command":"git"}}`, quote(root), quote(callID))
			Runner{
				ClientName: "claude", EventName: event, Stdin: strings.NewReader(payload),
				Getenv: env, Memory: m,
				Hub:      &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}},
				Host:     func() string { return "h" },
				Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{PID: 1, StartMS: 2, Name: "claude"}, nil },
				Find: func(string) (gitinfo.Repo, error) {
					return gitinfo.Repo{Worktree: root, GitDir: root + "/.git", CommonDir: root + "/.git", HeadOID: head, Branch: "main"}, nil
				},
				Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
					return statusMap, nil
				},
				DiffIndexCached: func(context.Context, string, string) ([]string, error) { return nil, nil },
				ShellDeadline:   time.Hour, after: never, logAfter: never, lockClock: stands,
			}.Run()
		}

		// First before succeeds and writes witness at H1.
		run("PreToolUse", "c1")
		if _, err := os.Stat(m.shellWitnessPath(ClientClaude, "s1", "")); err != nil {
			t.Fatalf("first before did not save witness: %v", err)
		}
		// Second before fails at hub: prior witness MUST be cleared before dispatch and stay absent.
		failNext = true
		head = "2222222222222222222222222222222222222222"
		run("PreToolUse", "c2")
		if _, err := os.Stat(m.shellWitnessPath(ClientClaude, "s1", "")); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("failed before left stale witness behind: %v", err)
		}
		// After sees no receipt and sends a baseline without staged evidence.
		failNext = false
		head = "3333333333333333333333333333333333333333"
		statusMap = map[string]string{"a.txt": "M "}
		run("PostToolUse", "c2")
		if last := seen[len(seen)-1]; last.Kind != "before" || last.StagedVerified || len(last.StagedChanged) != 0 {
			t.Fatalf("after following failed before did not send a baseline: %+v", last)
		}
	})

	t.Run("verifyStagedAfter guards", func(t *testing.T) {
		ctx := t.Context()

		a := &registrationAttempt{}
		if got := exactExecutionID(a, 2); got != "" {
			t.Fatalf("absent record execID = %q", got)
		}
		a.preSnap.RecordState = sessionproof.FileValid
		a.preSnap.Record.ExecutionID = "ex_exact"
		a.preSnap.Record.Generation = 2
		if got := exactExecutionID(a, 2); got != "ex_exact" {
			t.Fatalf("valid record execID = %q", got)
		}
		if got := exactExecutionID(a, 3); got != "" {
			t.Fatalf("older generation's record supplied execID %q", got)
		}

		// isStagedOnlyCode covers all non-staged cases.
		for _, code := range []string{"", " M", "X "} {
			if isStagedOnlyCode(code) {
				t.Errorf("isStagedOnlyCode(%q) = true", code)
			}
		}

		// verifyStagedAfter error, filtering, and staged_changed byte cap guards.
		baseW := shellWitness{
			HeadOID: "1111", BeforePaths: []string{"dir/"},
		}
		baseRepo := gitinfo.Repo{Worktree: "/r", HeadOID: "2222"}
		status := map[string]string{"dir": "M ", "a.txt": "M ", "bad\\path": "M ", "u.txt": " M"}

		// DiffIndexCached error degrades safely.
		rErr := Runner{DiffIndexCached: func(context.Context, string, string) ([]string, error) { return nil, errors.New("git err") }}
		if got := rErr.verifyStagedAfter(ctx, baseRepo, status, baseW); got.verified {
			t.Fatal("diff error verified")
		}
		// Duplicate/non-candidate/invalid paths are ignored; real candidate kept.
		rFilter := Runner{DiffIndexCached: func(context.Context, string, string) ([]string, error) {
			return []string{"../bad", "other.txt", "a.txt", "a.txt"}, nil
		}}
		got := rFilter.verifyStagedAfter(ctx, baseRepo, status, baseW)
		if !got.verified || len(got.changed) != 1 || got.changed[0] != "a.txt" {
			t.Fatalf("filtered stagedCheck = %+v", got)
		}
		// Byte cap overflow on staged_changed degrades safely to verified=false.
		bigStatus := map[string]string{}
		bigDiff := make([]string, 0, 200)
		for i := range 200 {
			p := fmt.Sprintf("%s/%04d.txt", strings.Repeat("x", 70), i)
			bigStatus[p] = "M "
			bigDiff = append(bigDiff, p)
		}
		rCap := Runner{DiffIndexCached: func(context.Context, string, string) ([]string, error) { return bigDiff, nil }}
		if got := rCap.verifyStagedAfter(ctx, baseRepo, bigStatus, baseW); got.verified {
			t.Fatal("staged_changed byte cap overflow verified")
		}
		// Default DiffIndexCached calls gitinfo.DiffIndexCached directly (fails cleanly on bogus dir).
		if _, err := (Runner{}).diffIndexCached(ctx, filepath.Join(t.TempDir(), "nope"), "1111"); err == nil {
			t.Fatal("expected gitinfo.DiffIndexCached error on missing dir")
		}
	})

	t.Run("snapshot clears HeadOID on Find error or mid-status HEAD change", func(t *testing.T) {
		repo := gitinfo.Repo{Worktree: "/r", Branch: "main", HeadOID: "1111"}
		r1 := Runner{
			Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				return map[string]string{}, nil
			},
			Find: func(string) (gitinfo.Repo, error) { return gitinfo.Repo{}, errors.New("gone") },
		}
		if _, err := r1.snapshot(t.Context(), &runState{}, &repo, gitinfo.FullScope, &gitinfo.Attempt{}); err != nil {
			t.Fatal(err)
		}
		if repo.Branch != "" || repo.HeadOID != "" {
			t.Fatalf("Find error kept branch=%q head=%q", repo.Branch, repo.HeadOID)
		}

		repo2 := gitinfo.Repo{Worktree: "/r", Branch: "main", HeadOID: "1111"}
		r2 := Runner{
			Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				return map[string]string{}, nil
			},
			Find: func(string) (gitinfo.Repo, error) {
				return gitinfo.Repo{Worktree: "/r", Branch: "main", HeadOID: "2222"}, nil
			},
		}
		if _, err := r2.snapshot(t.Context(), &runState{}, &repo2, gitinfo.FullScope, &gitinfo.Attempt{}); err != nil {
			t.Fatal(err)
		}
		if repo2.Branch != "main" || repo2.HeadOID != "" {
			t.Fatalf("moved HeadOID kept branch=%q head=%q", repo2.Branch, repo2.HeadOID)
		}
	})
}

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
				setTestBreaker(t, m, root, reduced)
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
				if !tc.cachedCapable && len(tc.submodules) != 0 {
					// Exercise two-call discovery (sess != nil -> ReconcileScoped) on after too.
					m.SetCapable(srv.URL, false)
				}
				// Without submodules the first hook ran full and ended the trip. Even
				// if the breaker trips again, the after hook still runs full.
				setTestBreaker(t, m, root, reduced)
				head = "cccccccccccccccccccccccccccccccccccccccc"
				statusMap = map[string]string{"lib": "M ", "a.txt": "A "}
				diffOut = nil
				out := run("PostToolUse", "tc-1")
				if out.Exit != 0 || diffCalls != 1 || strings.Contains(string(out.Stdout), "Shell edit detected") {
					t.Fatalf("reduced staged-only exit=%d diffCalls=%d stdout=%s", out.Exit, diffCalls, out.Stdout)
				}
				// The hub took that snapshot without a claim: a file that is new after it is the only one claimed.
				run("PreToolUse", "tc-2")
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
		setTestBreaker(t, m, root, breaker{
			V: 1, Worktree: root, Scope: scopeReduced,
			NextFullMS: now.Add(time.Minute).UnixMilli(),
			CooldownMS: time.Minute.Milliseconds(),
		})
		var plainReqs []hubclient.ReconcileRequest
		combinedCalls := 0
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			switch req.URL.Path {
			case "/v1/sessions":
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"execution_id":"ex_plain","generation":1,"capabilities":["file_claims"]}`))}, nil
			case "/v1/shell/reconcile":
				var dec hubclient.ReconcileRequest
				_ = json.Unmarshal(raw, &dec)
				if dec.ExecutionID == "" {
					// The after hook is pinned to full and tries the combined
					// route first. This older hub needs the separate registration.
					combinedCalls++
					return &http.Response{StatusCode: http.StatusBadRequest, Body: io.NopCloser(strings.NewReader(`{"error":{"code":"bad_request"}}`))}, nil
				}
				plainReqs = append(plainReqs, dec)
				return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"message":"","conflicts":[]}`))}, nil
			default:
				return nil, fmt.Errorf("unexpected route %s", req.URL.Path)
			}
		})
		head := "1111111111111111111111111111111111111111"
		statusMap := map[string]string{}
		run := func(event, callID string) Output {
			t.Helper()
			payload := fmt.Sprintf(`{"session_id":"s-plain","cwd":%s,"tool_name":"Bash","tool_use_id":%s,"tool_input":{"command":"git"}}`, quote(root), quote(callID))
			return Runner{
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
		// Keep the breaker reduced for after, which must still use the full receipt.
		setTestBreaker(t, m, root, breaker{
			V: 1, Worktree: root, Scope: scopeReduced,
			NextFullMS: now.Add(time.Minute).UnixMilli(),
			CooldownMS: time.Minute.Milliseconds(),
		})
		head = "2222222222222222222222222222222222222222"
		statusMap = map[string]string{"a.txt": "M "}
		assertAllow(t, ClientClaude, run("PostToolUse", "p1"))
		if combinedCalls != 1 || len(plainReqs) != 2 || plainReqs[1].Kind != "after" || !plainReqs[1].StagedVerified || len(plainReqs[1].StagedChanged) != 0 {
			t.Fatalf("combined calls = %d, plain fallback reqs = %+v", combinedCalls, plainReqs)
		}
	})
}

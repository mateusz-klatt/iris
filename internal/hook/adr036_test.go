package hook

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestSupersedeProcessAndFailClosedSingleSessionClassification(t *testing.T) {
	const root = "/work/adr036"
	fakeRepo := func(dir string) (gitinfo.Repo, error) {
		return gitinfo.Repo{
			Worktree: dir, WorktreeID: "wt-1", GitDir: dir + "/.git", CommonDir: dir + "/.git",
			RemoteURL: "https://example.invalid/team/project.git", RootCommit: "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa", Branch: "main",
		}, nil
	}

	type wireCapture struct {
		path string
		req  hubclient.SessionRequest
	}
	runCapture := func(t *testing.T, client, event, payload string, anc proc.Ancestor, mem Memory, host func() string, status int, replyBody string) []wireCapture {
		t.Helper()
		var calls []wireCapture
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			raw, err := io.ReadAll(req.Body)
			if err != nil {
				return nil, err
			}
			var decoded hubclient.SessionRequest
			_ = json.Unmarshal(raw, &decoded)
			calls = append(calls, wireCapture{path: req.URL.Path, req: decoded})
			body := replyBody
			if req.URL.Path == "/v1/shell/reconcile" {
				body = `{"session":` + replyBody + `}`
			}
			return &http.Response{StatusCode: status, Body: io.NopCloser(strings.NewReader(body))}, nil
		})
		env := failureEnv(t)
		r := Runner{
			ClientName: client, EventName: event, Stdin: strings.NewReader(payload),
			Getenv: env, Memory: mem,
			Hub:  &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}},
			Host: host,
			Ancestor: func() (proc.Ancestor, error) {
				return anc, nil
			},
			Find: fakeRepo,
			Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				return map[string]string{"a.go": " M"}, nil
			},
			after: never, logAfter: never, lockClock: stands, ShellDeadline: time.Hour,
		}
		if client == "cursor" {
			interactiveCursor(t)
		}
		out := r.Run()
		if out.Exit != 0 {
			t.Fatalf("hook exit %d stderr=%q", out.Exit, out.Stderr)
		}
		return calls
	}

	okReply := `{"execution_id":"ex_1","generation":1,"capabilities":["file_claims"]}`

	// 1. Positively identified single-session initial SessionStart sets both SingleSession and SupersedeProcess.
	for _, tc := range []struct {
		name, client, event, payload string
		anc                          proc.Ancestor
		wantSingle, wantSupersede    bool
	}{
		{
			name: "kimi initial SessionStart", client: "kimi", event: "SessionStart",
			payload: `{"session_id":"k1","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 101, StartMS: 901, Name: "kimi"}, wantSingle: true, wantSupersede: true,
		},
		{
			name: "kimi-code initial SessionStart", client: "kimi", event: "SessionStart",
			payload: `{"session_id":"k2","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 102, StartMS: 902, Name: "kimi-code"}, wantSingle: true, wantSupersede: true,
		},
		{
			name: "antigravity agy initial SessionStart", client: "antigravity", event: "SessionStart",
			payload: `{"conversationId":"a1","workspacePaths":["` + root + `"]}`,
			anc:     proc.Ancestor{PID: 103, StartMS: 903, Name: "agy"}, wantSingle: true, wantSupersede: true,
		},
		{
			name: "cursor-agent CLI initial sessionStart", client: "cursor", event: "sessionStart",
			payload: `{"session_id":"c1","conversation_id":"c1","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 104, StartMS: 904, Name: "cursor-agent"}, wantSingle: true, wantSupersede: true,
		},
		{
			name: "Cursor IDE image cursor stays false (ADR 036 decision 6)", client: "cursor", event: "sessionStart",
			payload: `{"session_id":"c-ide","conversation_id":"c-ide","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 105, StartMS: 905, Name: "cursor"}, wantSingle: false, wantSupersede: false,
		},
		{
			name: "Claude stays false", client: "claude", event: "SessionStart",
			payload: `{"session_id":"cl1","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 106, StartMS: 906, Name: "claude"}, wantSingle: false, wantSupersede: false,
		},
		{
			name: "unknown ancestor stays false", client: "kimi", event: "SessionStart",
			payload: `{"session_id":"k-unk","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 107, StartMS: 907, Name: "bash"}, wantSingle: false, wantSupersede: false,
		},
		{
			name: "missing start_ms disables supersede_process", client: "kimi", event: "SessionStart",
			payload: `{"session_id":"k-nostart","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 108, StartMS: 0, Name: "kimi"}, wantSingle: true, wantSupersede: false,
		},
		{
			name: "missing pid disables supersede_process", client: "kimi", event: "SessionStart",
			payload: `{"session_id":"k-nopid","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 0, StartMS: 908, Name: "kimi"}, wantSingle: true, wantSupersede: false,
		},
		{
			name: "prompt never sets supersede_process", client: "kimi", event: "UserPromptSubmit",
			payload: `{"session_id":"k-prompt","cwd":"` + root + `","prompt":"hi"}`,
			anc:     proc.Ancestor{PID: 109, StartMS: 909, Name: "kimi"}, wantSingle: true, wantSupersede: false,
		},
		{
			name: "antigravity PreInvocation never sets supersede_process", client: "antigravity", event: "PreInvocation",
			payload: `{"conversationId":"a-pre","workspacePaths":["` + root + `"]}`,
			anc:     proc.Ancestor{PID: 110, StartMS: 910, Name: "agy"}, wantSingle: true, wantSupersede: false,
		},
		{
			name: "subagent start never sets supersede_process", client: "grok", event: "SubagentStart",
			payload: `{"session_id":"g-sub","parent_session_id":"g-root","cwd":"` + root + `"}`,
			anc:     proc.Ancestor{PID: 111, StartMS: 911, Name: "grok"}, wantSingle: false, wantSupersede: false,
		},
		{
			name: "shell reconcile never sets supersede_process", client: "kimi", event: "PreToolUse",
			payload: `{"session_id":"k-sh","cwd":"` + root + `","tool_name":"Bash","tool_input":{"command":"pwd"}}`,
			anc:     proc.Ancestor{PID: 112, StartMS: 912, Name: "kimi"}, wantSingle: true, wantSupersede: false,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			calls := runCapture(t, tc.client, tc.event, tc.payload, tc.anc, nil, func() string { return "h" }, http.StatusOK, okReply)
			if len(calls) != 1 {
				t.Fatalf("expected 1 call, got %+v", calls)
			}
			if calls[0].req.SingleSession != tc.wantSingle || calls[0].req.SupersedeProcess != tc.wantSupersede {
				t.Fatalf("got single=%t supersede=%t, want single=%t supersede=%t",
					calls[0].req.SingleSession, calls[0].req.SupersedeProcess, tc.wantSingle, tc.wantSupersede)
			}
		})
	}

	// 2. Remembered positive generation and ADR 006 floor retry both omit supersede_process.
	t.Run("remembered generation and floor retry omit supersede_process", func(t *testing.T) {
		m := newFileMemory(t)
		m.Remember("kimi", "k-rem", 2)
		var reqs []hubclient.SessionRequest
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			raw, _ := io.ReadAll(req.Body)
			var decoded hubclient.SessionRequest
			_ = json.Unmarshal(raw, &decoded)
			reqs = append(reqs, decoded)
			if len(reqs) == 1 {
				return &http.Response{
					StatusCode: http.StatusConflict,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"lost","message":"expired","details":{"highest_generation":2}}}`)),
				}, nil
			}
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"execution_id":"ex_3","generation":3,"capabilities":["file_claims"]}`)),
			}, nil
		})
		r := Runner{
			ClientName: "kimi", EventName: "SessionStart",
			Stdin:    strings.NewReader(`{"session_id":"k-rem","cwd":"` + root + `"}`),
			Getenv:   failureEnv(t),
			Memory:   m,
			Hub:      &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}},
			Host:     func() string { return "h" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{PID: 201, StartMS: 9201, Name: "kimi"}, nil },
			Find:     fakeRepo,
			after:    never, logAfter: never, lockClock: stands,
		}
		if out := r.Run(); out.Exit != 0 {
			t.Fatalf("exit %d", out.Exit)
		}
		if len(reqs) != 2 {
			t.Fatalf("expected 2 requests (positive gen + floor retry), got %d", len(reqs))
		}
		if reqs[0].Generation != 2 || reqs[0].SupersedeProcess {
			t.Fatalf("positive-generation start set supersede_process: %+v", reqs[0])
		}
		if reqs[1].Generation != 0 || reqs[1].RetryGeneration != 2 || reqs[1].SupersedeProcess {
			t.Fatalf("floor-retry start set supersede_process: %+v", reqs[1])
		}
	})
}

func TestAtomicKindSessionEndOlderHubFallbackIdempotentRetryAndEdgeCases(t *testing.T) {
	root := gitRepo(t)
	payload := `{"session_id":"s-end","cwd":` + quote(root) + `}`

	t.Run("older hub with generation 0 skips legacy registration and makes 1 request", func(t *testing.T) {
		var paths []string
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			return &http.Response{
				StatusCode: http.StatusNotFound,
				Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"not_found","message":"unknown API route"}}`)),
			}, nil
		})
		env := failureEnv(t)
		m := sessionsFor(env)
		out := Runner{
			ClientName: "claude", EventName: "SessionEnd", Stdin: strings.NewReader(payload),
			Getenv: env, Memory: m,
			Hub:      &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}},
			Host:     func() string { return "h" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if len(paths) != 1 || paths[0] != "/v1/sessions/end" {
			t.Fatalf("proofless older-hub end paths = %v, want [/v1/sessions/end]", paths)
		}
		if failures, err := ReadRecentFailures(env("IRIS_TOKEN_FILE"), 10); err != nil || len(failures) != 0 {
			t.Fatalf("unexpected failures logged on older hub no-op: %v, %v", failures, err)
		}
	})

	t.Run("older hub with positive proof falls back to RegisterSession and EndExecution", func(t *testing.T) {
		var paths []string
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			paths = append(paths, req.URL.Path)
			switch req.URL.Path {
			case "/v1/sessions/end":
				return &http.Response{
					StatusCode: http.StatusNotFound,
					Body:       io.NopCloser(strings.NewReader(`{"error":{"code":"not_found","message":"unknown API route"}}`)),
				}, nil
			case "/v1/sessions":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{"execution_id":"ex_old","generation":2,"capabilities":["file_claims"]}`)),
				}, nil
			case "/v1/executions/ex_old/end":
				return &http.Response{
					StatusCode: http.StatusOK,
					Body:       io.NopCloser(strings.NewReader(`{}`)),
				}, nil
			default:
				t.Fatalf("unexpected path %s", req.URL.Path)
				return nil, nil
			}
		})
		env := failureEnv(t)
		m := sessionsFor(env)
		m.Remember("claude", "s-end", 2)
		out := Runner{
			ClientName: "claude", EventName: "SessionEnd", Stdin: strings.NewReader(payload),
			Getenv: env, Memory: m,
			Hub:      &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}},
			Host:     func() string { return "h" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if len(paths) != 3 || paths[0] != "/v1/sessions/end" || paths[1] != "/v1/sessions" || paths[2] != "/v1/executions/ex_old/end" {
			t.Fatalf("positive-proof older-hub fallback paths = %v", paths)
		}
		if got := m.Recall("claude", "s-end"); got != 0 {
			t.Fatalf("expected proof cleared after fallback end, got G%d", got)
		}
		if ended, err := readGeneration(endedMarkerPath(m.name("claude", "s-end"))); err != nil || ended != 2 {
			t.Fatalf("expected .ended=2 after fallback end, got %d (%v)", ended, err)
		}
	})

	t.Run("ended:false is a quiet no-op that logs no failure and alters no proof or marker", func(t *testing.T) {
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			return &http.Response{
				StatusCode: http.StatusOK,
				Body:       io.NopCloser(strings.NewReader(`{"ended":false}`)),
			}, nil
		})
		env := failureEnv(t)
		m := sessionsFor(env)
		out := Runner{
			ClientName: "claude", EventName: "SessionEnd", Stdin: strings.NewReader(payload),
			Getenv: env, Memory: m,
			Hub:      &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}},
			Host:     func() string { return "h" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if _, err := os.Stat(endedMarkerPath(m.name("claude", "s-end"))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("ended:false wrote .ended marker: %v", err)
		}
		if failures, err := ReadRecentFailures(env("IRIS_TOKEN_FILE"), 10); err != nil || len(failures) != 0 {
			t.Fatalf("ended:false logged hook failure: %v, %v", failures, err)
		}
	})

	t.Run("proofless end passes hub returned generation to Forget and lost-response retry cleans up without second requeue", func(t *testing.T) {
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

		direct := &hubclient.Client{Config: hubURL(srv.URL)}
		reg, err := direct.RegisterSession(t.Context(), hubclient.SessionRequest{
			Client: "claude", Host: "host", SessionID: "s-end", CWD: root, Worktree: root, Source: "hook",
		})
		if err != nil || reg.Generation != 1 {
			t.Fatalf("register: %+v, %v", reg, err)
		}

		// Drop the HTTP response after the hub commits POST /v1/sessions/end on attempt 1.
		dropFirst := true
		flakyTransport := restoreTransport(func(req *http.Request) (*http.Response, error) {
			res, err := http.DefaultTransport.RoundTrip(req)
			if err == nil && dropFirst && req.URL.Path == "/v1/sessions/end" {
				dropFirst = false
				_ = res.Body.Close()
				return nil, errors.New("dropped response after commit")
			}
			return res, err
		})
		env := failureEnv(t)
		m := sessionsFor(env)

		// Attempt 1 commits on the hub, loses its reply, and leaves local .ended unwritten.
		out1 := Runner{
			ClientName: "claude", EventName: "SessionEnd", Stdin: strings.NewReader(payload),
			Getenv: env, Memory: m,
			Hub:      &hubclient.Client{Config: hubURL(srv.URL), HTTP: &http.Client{Transport: flakyTransport}},
			Host:     func() string { return "host" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
		assertAllow(t, ClientClaude, out1)
		if _, err := os.Stat(endedMarkerPath(m.name("claude", "s-end"))); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("lost reply unexpectedly wrote .ended: %v", err)
		}

		eventsBeforeRetry, err := s.Call(t.Context(), "ui_events", store.Request{})
		if err != nil {
			t.Fatal(err)
		}

		// Retry with generation 0 hits the idempotent replay row on the hub, receives generation=1,
		// writes .ended=1 locally, and emits zero new events on the hub.
		out2 := Runner{
			ClientName: "claude", EventName: "SessionEnd", Stdin: strings.NewReader(payload),
			Getenv: env, Memory: m,
			Hub:      direct,
			Host:     func() string { return "host" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
		assertAllow(t, ClientClaude, out2)
		if ended, err := readGeneration(endedMarkerPath(m.name("claude", "s-end"))); err != nil || ended != 1 {
			t.Fatalf("retry did not write .ended=1 from proofless response: %d (%v)", ended, err)
		}
		eventsAfterRetry, err := s.Call(t.Context(), "ui_events", store.Request{})
		if err != nil {
			t.Fatal(err)
		}
		if eventsAfterRetry["cursor"] != eventsBeforeRetry["cursor"] {
			t.Fatalf("idempotent retry emitted hub event: before=%v after=%v", eventsBeforeRetry["cursor"], eventsAfterRetry["cursor"])
		}
	})

	t.Run("sessionEnd handles preInspect veto and hostname failure with sessionEndHub", func(t *testing.T) {
		var calls int
		tr := restoreTransport(func(req *http.Request) (*http.Response, error) {
			calls++
			return &http.Response{StatusCode: http.StatusOK, Body: io.NopCloser(strings.NewReader(`{"ended":false}`))}, nil
		})
		hc := &hubclient.Client{Config: hubURL("http://127.0.0.1:1"), HTTP: &http.Client{Transport: tr}}

		// 1) Damaged .ended marker vetoes before EndSession makes any HTTP call.
		env := failureEnv(t)
		m := sessionsFor(env)
		if err := os.MkdirAll(m.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(endedMarkerPath(m.name("claude", "s-end")), []byte("corrupt"), 0o600); err != nil {
			t.Fatal(err)
		}
		out := Runner{
			ClientName: "claude", EventName: "SessionEnd", Stdin: strings.NewReader(payload),
			Getenv: env, Memory: m, Hub: hc, Host: func() string { return "h" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if calls != 0 {
			t.Fatalf("damaged marker still called EndSession %d times", calls)
		}

		// 2) Hostname resolution error fails open without calling EndSession.
		env2 := failureEnv(t)
		origHost := osHostname
		osHostname = func() (string, error) { return "", errors.New("no hostname") }
		t.Cleanup(func() { osHostname = origHost })
		out2 := Runner{
			ClientName: "claude", EventName: "SessionEnd", Stdin: strings.NewReader(payload),
			Getenv: env2, Hub: hc,
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
		assertAllow(t, ClientClaude, out2)
		if calls != 0 {
			t.Fatalf("missing hostname still called EndSession %d times", calls)
		}
	})
}

func TestClearSupersessionRebindsRung3ShimAndIgnoresAntigravityWakeWriteFailures(t *testing.T) {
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

	root := gitRepo(t)
	env := failureEnv(t)
	tokenPath := env("IRIS_TOKEN_FILE")
	if err := os.WriteFile(filepath.Join(filepath.Dir(tokenPath), "client.json"), []byte(`{"hub_url":`+quote(srv.URL)+`,"session_succession":true}`), 0o600); err != nil {
		t.Fatal(err)
	}
	client := &hubclient.Client{Config: hubURL(srv.URL)}
	anc := proc.Ancestor{PID: 7742, StartMS: 1800001234, Name: "agy"}

	runHook := func(event, conv string) Output {
		t.Helper()
		return Runner{
			ClientName: "antigravity", EventName: event,
			Stdin:    strings.NewReader(`{"conversationId":` + quote(conv) + `,"workspacePaths":[` + quote(root) + `]}`),
			Getenv:   env,
			Hub:      client,
			Host:     func() string { return "host" },
			Ancestor: func() (proc.Ancestor, error) { return anc, nil },
			after:    never, logAfter: never, lockClock: stands,
		}.Run()
	}

	// 1. Start conv-1 and bind a Rung-3 MCP resolver (with session_succession ON).
	out1 := runHook("SessionStart", "conv-1")
	if out1.Exit != 0 || !strings.Contains(string(out1.Stdout), "Iris handle:") {
		t.Fatalf("conv-1 start failed: %+v", out1)
	}
	sessions := NewTestSessions(tokenPath, stands, nil)
	resolver := &binding.Resolver{
		Hub: client, Client: "antigravity", Host: "host", CWD: root,
		Getenv:            env,
		Ancestor:          func() (proc.Ancestor, error) { return anc, nil },
		Recall:            sessions.RecallBindingGeneration,
		Evidence:          sessions,
		SuccessionEnabled: func(context.Context) bool { return true },
		ParentAlive:       func() bool { return true },
	}
	bound1, err := resolver.Resolve(t.Context(), "")
	if err != nil || bound1.Rung != 3 || bound1.SessionID != "conv-1" {
		t.Fatalf("initial Rung-3 bind: %+v, %v", bound1, err)
	}

	// 2. Induce an Antigravity local wake-state write failure (replace antigravity/ wake dir with a regular file)
	// and run hedged/concurrent SessionStart for conv-2: hub supersession MUST still commit on the same Agent.
	wakeDir := filepath.Join(filepath.Dir(tokenPath), "antigravity")
	_ = os.RemoveAll(wakeDir)
	if err := os.WriteFile(wakeDir, []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	var wg sync.WaitGroup
	for range 2 {
		wg.Add(1)
		go func() {
			defer wg.Done()
			res := runHook("SessionStart", "conv-2")
			if res.Exit != 0 {
				t.Errorf("conv-2 start exit=%d", res.Exit)
			}
		}()
	}
	wg.Wait()

	// 3. The bound shim ticks: heartbeat on ended conv-1 gets lost, reattachRung3Held is refused as lost,
	// dropHeld runs, and the next Resolve / tick rebinds unambiguously via Rung 3 to conv-2 on the SAME Agent!
	ticks := 0
	resolver.Maintain(t.Context(), "shim", time.Millisecond, func() bool {
		ticks++
		return ticks <= 3
	}, func() {})
	bound2, err := resolver.Resolve(t.Context(), "")
	if err != nil {
		t.Fatalf("Rung-3 rebind after supersession failed: %v", err)
	}
	if bound2.SessionID != "conv-2" || bound2.ExecutionID == bound1.ExecutionID || bound2.Agent.ID != bound1.Agent.ID || bound2.Agent.Name != bound1.Agent.Name {
		t.Fatalf("expected conv-2 on same Agent %q (%s), got %+v (was %+v)", bound1.Agent.Name, bound1.Agent.ID, bound2, bound1)
	}
}

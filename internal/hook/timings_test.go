package hook

import (
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestStatusLocalTimingsTrackLaunchAndWait(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		timings := hubclient.NewTimings()
		wantErr := errors.New("git could not start")
		r := Runner{timings: timings, Status: func(ctx context.Context, _ string, _ gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
			launch := timings.Snapshot().Local
			if launch.GitStatusCount != 1 || launch.GitStatusStartMS == nil || launch.GitStatusRunMS != nil {
				t.Fatalf("launch: %+v", launch)
			}
			return nil, wantErr
		}}
		if _, err := r.status(t.Context(), "", gitinfo.FullScope, &gitinfo.Attempt{}); err != wantErr {
			t.Fatalf("launch error changed: %v", err)
		}
		r.Status = func(ctx context.Context, _ string, _ gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
			a.Begin(ctx, time.Now())
			run := timings.Snapshot().Local
			if run.GitStatusCount != 2 || run.GitStatusRunMS == nil || *run.GitStatusRunMS != 0 {
				t.Fatalf("running: %+v", run)
			}
			a.End()
			return map[string]string{"file": " M"}, nil
		}
		if got, err := r.status(t.Context(), "", gitinfo.FullScope, &gitinfo.Attempt{}); err != nil || got["file"] != " M" {
			t.Fatalf("status result changed: %v, %v", got, err)
		}
	})
}

var allowedTimingKeys = map[string]bool{
	"phase":         true,
	"attempt":       true,
	"startup_ms":    true,
	"local_ms":      true,
	"local":         true,
	"dns_ms":        true,
	"connect_ms":    true,
	"tls_ms":        true,
	"first_byte_ms": true,
	"read_ms":       true,
}

type loggedFailure struct {
	Failure
	rawTimings json.RawMessage
}

type holdErrorTransport struct {
	base    http.RoundTripper
	release <-chan struct{}
}

func (t holdErrorTransport) RoundTrip(req *http.Request) (*http.Response, error) {
	res, err := t.base.RoundTrip(req)
	if err != nil {
		<-t.release
	}
	return res, err
}

// phaseWaitHub wraps a real *hubclient.Client and closes reached once the
// request's own Timings tracker records wantPhase (for example PhaseFirstByte).
type phaseWaitHub struct {
	*hubclient.Client
	wantPhase      string
	reached        chan struct{}
	once           sync.Once
	afterReconcile func()
}

func (h *phaseWaitHub) watchPhase(ctx context.Context) func() {
	done := make(chan struct{})
	go func() {
		tm := hubclient.TimingsFromContext(ctx)
		if tm == nil {
			return
		}
		t := time.NewTicker(time.Millisecond)
		defer t.Stop()
		for {
			if s := tm.Snapshot(); s != nil && s.Phase == h.wantPhase {
				h.once.Do(func() { close(h.reached) })
				return
			}
			select {
			case <-t.C:
			case <-done:
				return
			case <-ctx.Done():
				return
			}
		}
	}()
	return func() { close(done) }
}

func (h *phaseWaitHub) RegisterSession(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	stop := h.watchPhase(ctx)
	defer stop()
	return h.Client.RegisterSession(ctx, req)
}

func (h *phaseWaitHub) ReconcileSession(ctx context.Context, req hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
	stop := h.watchPhase(ctx)
	defer stop()
	res, err := h.Client.ReconcileSession(ctx, req)
	if h.afterReconcile != nil {
		h.afterReconcile()
	}
	return res, err
}

func readLoggedFailures(t *testing.T, dir string) []loggedFailure {
	t.Helper()
	raw, err := os.ReadFile(failurePath(filepath.Join(dir, "token")))
	if err != nil {
		t.Fatal(err)
	}
	var out []loggedFailure
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var f Failure
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("decode failure %q: %v", line, err)
		}
		var rawFields map[string]json.RawMessage
		if err := json.Unmarshal([]byte(line), &rawFields); err != nil {
			t.Fatalf("decode raw failure %q: %v", line, err)
		}
		out = append(out, loggedFailure{Failure: f, rawTimings: rawFields["timings"]})
	}
	return out
}

func assertRawTimingsClean(t *testing.T, raw json.RawMessage, forbidden ...string) {
	t.Helper()
	if len(raw) == 0 {
		t.Fatal("expected raw timings object")
	}
	var fields map[string]json.RawMessage
	if err := json.Unmarshal(raw, &fields); err != nil {
		t.Fatalf("decode raw timings %s: %v", raw, err)
	}
	for k := range fields {
		if !allowedTimingKeys[k] {
			t.Fatalf("unexpected timing key %q in %s", k, raw)
		}
	}
	var local map[string]int64
	if err := json.Unmarshal(fields["local"], &local); err != nil {
		t.Fatalf("decode the fixed local breakdown: %v", err)
	}
	if _, ok := local["other_ms"]; !ok {
		t.Fatal("missing local timing remainder")
	}
	var localMS, accounted int64
	if err := json.Unmarshal(fields["local_ms"], &localMS); err != nil {
		t.Fatalf("decode aggregate local timing: %v", err)
	}
	for key, value := range local {
		if value < 0 {
			t.Fatalf("negative local timing %q: %d", key, value)
		}
		switch key {
		case "git_status_count", "git_links_count", "git_diff_count":
			continue
		case "input_ms", "repo_ms", "git_status_start_ms", "git_status_run_ms", "git_links_ms",
			"git_diff_ms", "client_proc_ms", "lock_wait_ms", "state_ms", "other_ms":
			accounted += value
		default:
			t.Fatalf("unexpected local timing key %q", key)
		}
	}
	if accounted != localMS {
		t.Fatalf("local timing durations sum to %d, want local_ms=%d", accounted, localMS)
	}
	text := string(raw)
	for _, secret := range forbidden {
		if strings.Contains(text, secret) {
			t.Fatalf("timings leaked %q: %s", secret, text)
		}
	}
}

func TestHookTimingsOmittedOnSuccessAndRecordedOnFailures(t *testing.T) {
	t.Run("success writes no failure log", func(t *testing.T) {
		dir := t.TempDir()
		token := filepath.Join(dir, "token")
		if err := os.WriteFile(token, []byte("secret-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"Read","session_id":"s1","cwd":"/tmp"}`),
			Getenv: func(k string) string {
				if k == "IRIS_TOKEN_FILE" {
					return token
				}
				return ""
			},
			Deadline: time.Second,
		}
		r.Run()
		if _, err := os.Stat(failurePath(token)); !os.IsNotExist(err) {
			t.Fatalf("expected no failure log on success, err=%v", err)
		}
	})

	t.Run("local timeout records local phase only", func(t *testing.T) {
		dir := t.TempDir()
		token := filepath.Join(dir, "token")
		if err := os.WriteFile(token, []byte("secret-token\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		logged := make(chan struct{})
		runDone := make(chan struct{})
		entered := make(chan struct{})
		release := make(chan struct{})
		stopFire := make(chan struct{})
		defer close(stopFire)
		var releaseOnce sync.Once
		unblock := func() { releaseOnce.Do(func() { close(release) }) }
		defer unblock()
		fire := make(chan time.Time, 1)
		go func() {
			select {
			case <-entered:
				fire <- time.Now()
			case <-time.After(2 * time.Second):
				fire <- time.Now()
			case <-stopFire:
			}
		}()
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"Edit","tool_input":{"file_path":"` + filepath.ToSlash(filepath.Join(root, "a.go")) + `"},"session_id":"s1","cwd":"` + filepath.ToSlash(root) + `"}`),
			Getenv: func(k string) string {
				if k == "IRIS_TOKEN_FILE" {
					return token
				}
				return ""
			},
			Find: func(string) (gitinfo.Repo, error) {
				close(entered)
				<-release
				return gitinfo.Repo{}, nil
			},
			after:       func(time.Duration) <-chan time.Time { return fire },
			logged:      func() { close(logged) },
			runFinished: runDone,
		}
		out := r.Run()
		unblock()
		assertAllow(t, ClientClaude, out)
		for name, ch := range map[string]chan struct{}{
			"find entered": entered,
			"failure log":  logged,
			"run finished": runDone,
		} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s", name)
			}
		}
		entries := readLoggedFailures(t, dir)
		if len(entries) != 1 || entries[0].Timings == nil {
			t.Fatalf("expected 1 entry with timings, got %+v", entries)
		}
		if entries[0].Stage != "repository" || entries[0].Error != "hook deadline exceeded" {
			t.Fatalf("got stage=%q error=%q, want stage=%q error=%q", entries[0].Stage, entries[0].Error, "repository", "hook deadline exceeded")
		}
		assertRawTimingsClean(t, entries[0].rawTimings, token, "secret-token", root, "hook deadline exceeded", `"attempt"`)
		tm := entries[0].Timings
		if tm.Phase != hubclient.PhaseLocal || tm.Attempt != 0 || tm.LocalMS == nil || tm.DNSMS != nil || tm.ConnectMS != nil || tm.TLSMS != nil || tm.FirstByteMS != nil || tm.ReadMS != nil {
			t.Fatalf("unexpected local timings: %+v", tm)
		}
	})

	t.Run("hub timeout records HTTP phase without leaking external text", func(t *testing.T) {
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)

		dir := t.TempDir()
		token := filepath.Join(dir, "token")
		if err := os.WriteFile(token, []byte("secret-token-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		logged := make(chan struct{})
		runDone := make(chan struct{})
		reached := make(chan struct{})
		releaseErr := make(chan struct{})
		var errOnce sync.Once
		unblockErr := func() { errOnce.Do(func() { close(releaseErr) }) }
		defer unblockErr()
		stopFire := make(chan struct{})
		defer close(stopFire)
		fire := make(chan time.Time, 1)
		go func() {
			select {
			case <-reached:
				fire <- time.Now()
			case <-time.After(2 * time.Second):
				fire <- time.Now()
			case <-stopFire:
			}
		}()
		baseTransport := srv.Client().Transport
		if baseTransport == nil {
			baseTransport = http.DefaultTransport
		}
		hub := &phaseWaitHub{
			Client: &hubclient.Client{
				Config: hubclient.EnvConfig{
					FlagHubURL:    srv.URL,
					FlagTokenFile: token,
					Getenv:        func(string) string { return "" },
				}.Load(),
				HTTP: &http.Client{Transport: holdErrorTransport{base: baseTransport, release: releaseErr}},
			},
			wantPhase: hubclient.PhaseFirstByte,
			reached:   reached,
		}
		r := Runner{
			ClientName: "claude",
			EventName:  "SessionStart",
			Stdin:      strings.NewReader(`{"hook_event_name":"SessionStart","session_id":"s1","cwd":"` + filepath.ToSlash(root) + `"}`),
			Getenv: func(k string) string {
				if k == "IRIS_TOKEN_FILE" {
					return token
				}
				return ""
			},
			Find: func(string) (gitinfo.Repo, error) {
				return gitinfo.Repo{Worktree: root, RootCommit: "abc", Branch: "main"}, nil
			},
			Host:        func() string { return "test-host" },
			Hub:         hub,
			after:       func(time.Duration) <-chan time.Time { return fire },
			logged:      func() { close(logged) },
			runFinished: runDone,
		}
		out := r.Run()
		unblockErr()
		assertAllow(t, ClientClaude, out)
		for name, ch := range map[string]chan struct{}{
			"first_byte trace": reached,
			"failure log":      logged,
			"run finished":     runDone,
		} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s", name)
			}
		}
		entries := readLoggedFailures(t, dir)
		if len(entries) != 1 || entries[0].Timings == nil {
			t.Fatalf("expected 1 entry with timings, got %+v", entries)
		}
		if entries[0].Error != "hook deadline exceeded" {
			t.Fatalf("got error=%q, want %q", entries[0].Error, "hook deadline exceeded")
		}
		tm := entries[0].Timings
		if tm.Phase != hubclient.PhaseFirstByte || tm.Attempt != 1 || tm.ConnectMS == nil || tm.FirstByteMS == nil || tm.ReadMS != nil {
			t.Fatalf("unexpected first_byte timings: %+v", tm)
		}
		assertRawTimingsClean(t, entries[0].rawTimings, srv.URL, token, "secret-token-value", root, "v1/sessions", "hook deadline exceeded", context.DeadlineExceeded.Error())
	})

	runShellTimeout := func(t *testing.T, shellDeadline time.Duration, fireOuterOnWrite bool, wantErr string) {
		t.Helper()
		release := make(chan struct{})
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()
		defer close(release)

		dir := t.TempDir()
		token := filepath.Join(dir, "token")
		if err := os.WriteFile(token, []byte("secret-token-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		logged := make(chan struct{})
		shellDone := make(chan struct{})
		runDone := make(chan struct{})
		reached := make(chan struct{})
		var afterFn func(time.Duration) <-chan time.Time
		var settlingFn func(bool)
		var afterReconcile func()
		var shellTimeoutFn func(context.Context, time.Duration) (context.Context, context.CancelFunc)
		releaseSettle := make(chan struct{})
		var settleOnce sync.Once
		unblockSettle := func() { settleOnce.Do(func() { close(releaseSettle) }) }
		defer unblockSettle()
		detachedCh := make(chan context.CancelFunc, 1)
		cancelDetached := func() {
			select {
			case c := <-detachedCh:
				c()
			default:
			}
		}
		defer cancelDetached()
		if fireOuterOnWrite {
			stopFire := make(chan struct{})
			defer close(stopFire)
			fire := make(chan time.Time, 1)
			go func() {
				select {
				case <-reached:
					fire <- time.Now()
				case <-time.After(2 * time.Second):
					fire <- time.Now()
				case <-stopFire:
				}
			}()
			afterFn = func(time.Duration) <-chan time.Time { return fire }
			// Hold shell settlement and detach the hedged request context from
			// Run's cancel until Run has logged its snapshot, so freeze/resumeLocal
			// cannot contend with Snapshot() while keeping HedgedClient intact.
			settlingFn = func(first bool) {
				if first {
					<-releaseSettle
				}
			}
			shellTimeoutFn = func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
				sctx, scancel := context.WithTimeout(context.WithoutCancel(ctx), d)
				detachedCh <- scancel
				return sctx, func() {}
			}
		} else {
			// Expire the shell budget only after the request is waiting for its
			// first byte. The outer timer is just a watchdog if that never happens.
			afterFn = func(time.Duration) <-chan time.Time { return time.After(3 * time.Second) }
			shellTimeoutFn = func(parent context.Context, d time.Duration) (context.Context, context.CancelFunc) {
				ctx, cancel := handTimeout(parent, d)
				go func() {
					select {
					case <-reached:
						passDeadline(ctx)
					case <-ctx.Done():
					}
				}()
				return ctx, cancel
			}
			// The shell deadline cancels the real request and settles the hook
			// concurrently. Let the client finish updating its trace before Run
			// takes the nonblocking snapshot. Hold the worker here so the shell
			// deadline still owns settlement and the failure stage.
			returned := make(chan struct{})
			afterReconcile = func() {
				close(returned)
				<-releaseSettle
			}
			settlingFn = func(first bool) {
				if first {
					select {
					case <-returned:
					case <-time.After(2 * time.Second):
						t.Error("timed out waiting for the canceled shell request to return")
					}
				}
			}
		}
		hub := &phaseWaitHub{
			Client: &hubclient.Client{
				Config: hubclient.EnvConfig{
					FlagHubURL:    srv.URL,
					FlagTokenFile: token,
					Getenv:        func(string) string { return "" },
				}.Load(),
				HTTP: hubclient.HedgedClient(),
			},
			wantPhase:      hubclient.PhaseFirstByte,
			reached:        reached,
			afterReconcile: afterReconcile,
		}
		r := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      strings.NewReader(`{"hook_event_name":"PreToolUse","tool_name":"Bash","tool_input":{"command":"echo hi"},"session_id":"s1","cwd":"` + filepath.ToSlash(root) + `"}`),
			Getenv: func(k string) string {
				if k == "IRIS_TOKEN_FILE" {
					return token
				}
				return ""
			},
			Find: func(string) (gitinfo.Repo, error) {
				return gitinfo.Repo{Worktree: root, RootCommit: "abc", Branch: "main"}, nil
			},
			Status: func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error) {
				time.Sleep(40 * time.Millisecond)
				return map[string]string{}, nil
			},
			Host:          func() string { return "test-host" },
			Hub:           hub,
			ShellDeadline: shellDeadline,
			after:         afterFn,
			shellTimeout:  shellTimeoutFn,
			settling:      settlingFn,
			logged:        func() { close(logged) },
			shellFinished: shellDone,
			runFinished:   runDone,
		}
		out := r.Run()
		cancelDetached()
		unblockSettle()
		assertAllow(t, ClientClaude, out)
		for name, ch := range map[string]chan struct{}{
			"first_byte trace": reached,
			"failure log":      logged,
			"shell finished":   shellDone,
			"run finished":     runDone,
		} {
			select {
			case <-ch:
			case <-time.After(2 * time.Second):
				t.Fatalf("timed out waiting for %s", name)
			}
		}
		entries := readLoggedFailures(t, dir)
		if len(entries) != 1 || entries[0].Timings == nil {
			t.Fatalf("expected 1 entry with timings, got %+v", entries)
		}
		if entries[0].Stage != "shell session" || entries[0].Error != wantErr {
			t.Fatalf("got stage=%q error=%q, want stage=%q error=%q", entries[0].Stage, entries[0].Error, "shell session", wantErr)
		}
		tm := entries[0].Timings
		if tm.Phase != hubclient.PhaseFirstByte || tm.Attempt != 1 || tm.LocalMS == nil || *tm.LocalMS < 25 || tm.ConnectMS == nil || tm.FirstByteMS == nil || tm.ReadMS != nil {
			t.Fatalf("unexpected shell first_byte timings: %+v", tm)
		}
		assertRawTimingsClean(t, entries[0].rawTimings, srv.URL, token, "secret-token-value", root, "v1/shell", wantErr, context.DeadlineExceeded.Error())
	}

	t.Run("shell budget expires before outer deadline", func(t *testing.T) {
		runShellTimeout(t, 250*time.Millisecond, false, shellOverBudget)
	})

	t.Run("outer deadline expires before shell budget", func(t *testing.T) {
		runShellTimeout(t, 1200*time.Millisecond, true, "hook deadline exceeded")
	})
}

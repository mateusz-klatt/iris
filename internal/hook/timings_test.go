package hook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

var allowedTimingKeys = map[string]bool{
	"phase":         true,
	"attempt":       true,
	"local_ms":      true,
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
				time.Sleep(120 * time.Millisecond)
				return gitinfo.Repo{}, nil
			},
			Deadline: 30 * time.Millisecond,
			logged:   func() { close(logged) },
		}
		out := r.Run()
		assertAllow(t, ClientClaude, out)
		select {
		case <-logged:
		case <-time.After(time.Second):
			t.Fatal("timed out waiting for failure log")
		}
		entries := readLoggedFailures(t, dir)
		if len(entries) != 1 || entries[0].Timings == nil {
			t.Fatalf("expected 1 entry with timings, got %+v", entries)
		}
		assertRawTimingsClean(t, entries[0].rawTimings, token, "secret-token", root, context.DeadlineExceeded.Error())
		tm := entries[0].Timings
		if tm.Phase != hubclient.PhaseLocal || tm.LocalMS == nil || tm.DNSMS != nil || tm.ConnectMS != nil || tm.TLSMS != nil || tm.FirstByteMS != nil || tm.ReadMS != nil {
			t.Fatalf("unexpected local timings: %+v", tm)
		}
	})

	t.Run("hub timeout records HTTP phase without leaking external text", func(t *testing.T) {
		release := make(chan struct{})
		entered := make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(entered) })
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
		stopFire := make(chan struct{})
		defer close(stopFire)
		fire := make(chan time.Time, 1)
		go func() {
			select {
			case <-entered:
			case <-stopFire:
				return
			}
			select {
			case <-time.After(15 * time.Millisecond):
				fire <- time.Now()
			case <-stopFire:
			}
		}()
		client := &hubclient.Client{
			Config: hubclient.EnvConfig{
				FlagHubURL:    srv.URL,
				FlagTokenFile: token,
				Getenv:        func(string) string { return "" },
			}.Load(),
			HTTP: srv.Client(),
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
			Hub:         client,
			after:       func(time.Duration) <-chan time.Time { return fire },
			logged:      func() { close(logged) },
			runFinished: runDone,
		}
		out := r.Run()
		assertAllow(t, ClientClaude, out)
		for name, ch := range map[string]chan struct{}{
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
		tm := entries[0].Timings
		if tm.Phase != hubclient.PhaseFirstByte || tm.Attempt != 1 || tm.ConnectMS == nil || tm.FirstByteMS == nil || tm.ReadMS != nil {
			t.Fatalf("unexpected first_byte timings: %+v", tm)
		}
		assertRawTimingsClean(t, entries[0].rawTimings, srv.URL, token, "secret-token-value", root, "v1/sessions", context.DeadlineExceeded.Error())
	})

	runShellTimeout := func(t *testing.T, shellDeadline time.Duration, fireOuterOnEnter bool, wantErr string) {
		t.Helper()
		release := make(chan struct{})
		entered := make(chan struct{})
		var once sync.Once
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			once.Do(func() { close(entered) })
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
		var afterFn func(time.Duration) <-chan time.Time
		if fireOuterOnEnter {
			fire := make(chan time.Time, 1)
			go func() {
				<-entered
				fire <- time.Now()
			}()
			afterFn = func(time.Duration) <-chan time.Time { return fire }
		} else {
			afterFn = func(time.Duration) <-chan time.Time { return nil }
		}
		client := &hubclient.Client{
			Config: hubclient.EnvConfig{
				FlagHubURL:    srv.URL,
				FlagTokenFile: token,
				Getenv:        func(string) string { return "" },
			}.Load(),
			HTTP: hubclient.HedgedClient(),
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
			Hub:           client,
			ShellDeadline: shellDeadline,
			after:         afterFn,
			logged:        func() { close(logged) },
			shellFinished: shellDone,
			runFinished:   runDone,
		}
		out := r.Run()
		assertAllow(t, ClientClaude, out)
		for name, ch := range map[string]chan struct{}{
			"server entry":   entered,
			"failure log":    logged,
			"shell finished": shellDone,
			"run finished":   runDone,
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
		assertRawTimingsClean(t, entries[0].rawTimings, srv.URL, token, "secret-token-value", root, "v1/shell", wantErr)
	}

	t.Run("shell budget expires before outer deadline", func(t *testing.T) {
		runShellTimeout(t, 250*time.Millisecond, false, shellOverBudget)
	})

	t.Run("outer deadline expires before shell budget", func(t *testing.T) {
		runShellTimeout(t, 1200*time.Millisecond, true, context.DeadlineExceeded.Error())
	})
}

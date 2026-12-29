package hook

import (
	"context"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func readLoggedFailures(t *testing.T, dir string) []Failure {
	t.Helper()
	raw, err := os.ReadFile(failurePath(filepath.Join(dir, "token")))
	if err != nil {
		t.Fatal(err)
	}
	var out []Failure
	for _, line := range strings.Split(strings.TrimSpace(string(raw)), "\n") {
		if line == "" {
			continue
		}
		var f Failure
		if err := json.Unmarshal([]byte(line), &f); err != nil {
			t.Fatalf("decode failure %q: %v", line, err)
		}
		out = append(out, f)
	}
	return out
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
		tm := entries[0].Timings
		if tm.Phase != hubclient.PhaseLocal || tm.LocalMS == nil || tm.DNSMS != nil || tm.ConnectMS != nil || tm.TLSMS != nil || tm.FirstByteMS != nil || tm.ReadMS != nil {
			t.Fatalf("unexpected local timings: %+v", tm)
		}
	})

	t.Run("hub timeout records HTTP phase without leaking external text", func(t *testing.T) {
		release := make(chan struct{})
		defer close(release)
		srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			select {
			case <-release:
			case <-r.Context().Done():
			}
		}))
		defer srv.Close()

		dir := t.TempDir()
		token := filepath.Join(dir, "token")
		if err := os.WriteFile(token, []byte("secret-token-value\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		root := t.TempDir()
		logged := make(chan struct{})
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
			Host:     func() string { return "test-host" },
			Hub:      client,
			Deadline: 80 * time.Millisecond,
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
		tm := entries[0].Timings
		if tm.Phase != hubclient.PhaseFirstByte || tm.Attempt != 1 || tm.ConnectMS == nil || tm.FirstByteMS == nil || tm.ReadMS != nil {
			t.Fatalf("unexpected first_byte timings: %+v", tm)
		}
		encoded, err := json.Marshal(tm)
		if err != nil {
			t.Fatal(err)
		}
		text := string(encoded)
		for _, secret := range []string{srv.URL, token, "secret-token-value", root, "v1/sessions", context.DeadlineExceeded.Error()} {
			if strings.Contains(text, secret) {
				t.Fatalf("timings leaked %q: %s", secret, text)
			}
		}
	})
}

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
)

type hookWriteCounter int

func (w *hookWriteCounter) Write(p []byte) (int, error) {
	(*w)++
	return len(p), nil
}

func TestHookFailOpenOnBadJSONWithoutWriting(t *testing.T) {
	var stdout, stderr hookWriteCounter
	token := filepath.Join(t.TempDir(), "token")
	code := runHookIO(
		[]string{"--client", "kimi", "--event", "PreToolUse"},
		strings.NewReader("{"),
		&stdout, &stderr,
		func(key string) string {
			if key == "IRIS_TOKEN_FILE" {
				return token
			}
			return ""
		},
		200*time.Millisecond,
	)
	if code != 0 {
		t.Fatalf("exit %d", code)
	}
	if stdout != 0 || stderr != 0 {
		t.Fatalf("empty Kimi allow called Write %d times on stdout and %d times on stderr", stdout, stderr)
	}
}

func TestHookDeliversWholeAllowWhenClientResumesReading(t *testing.T) {
	token := filepath.Join(t.TempDir(), "missing", "token")
	synctest.Test(t, func(t *testing.T) {
		// Keep stdin open and idle so the watchdog supplies the allow.
		stdin, input := io.Pipe()
		defer func() { _ = input.CloseWithError(io.ErrUnexpectedEOF) }()
		checkHookPipeDelivery(t, "{\"decision\":\"allow\"}\n", func(stdout io.Writer) int {
			return runHookIO([]string{"--client", "antigravity", "--event", "pre_tool_use"},
				stdin, stdout, io.Discard, func(key string) string {
					if key == "IRIS_TOKEN_FILE" {
						return token
					}
					return ""
				}, hook.DefaultDeadline)
		})
	})
}

func TestHookDeliversWholeCanaryReceiptWhenClientResumesReading(t *testing.T) {
	const nonce = "0123456789abcdef"
	synctest.Test(t, func(t *testing.T) {
		checkHookPipeDelivery(t, "iris: canary "+nonce+"\n", func(stderr io.Writer) int {
			return runHookIO([]string{"--client", "kimi", "--event", "PreToolUse"},
				strings.NewReader(`{"session_id":"iris-canary","tool_name":"Read"}`), io.Discard, stderr,
				func(key string) string {
					if key == hook.CanaryNonce {
						return nonce
					}
					return ""
				}, hook.DefaultDeadline)
		})
	})
}

func checkHookPipeDelivery(t *testing.T, want string, run func(io.Writer) int) {
	t.Helper()
	output, writer := io.Pipe()
	defer func() { _ = output.Close() }()
	exited := make(chan int, 1)
	go func() {
		defer func() { _ = writer.Close() }()
		exited <- run(writer)
	}()

	// Consume a prefix, then stop reading for longer than both D3 budgets on the fake clock.
	var first [1]byte
	if _, err := io.ReadFull(output, first[:]); err != nil {
		t.Fatal(err)
	}
	<-time.After(2 * hook.DefaultDeadline)
	synctest.Wait()
	select {
	case code := <-exited:
		t.Fatalf("hook exited with code %d while its response was only partly read", code)
	default:
	}

	rest, err := io.ReadAll(output)
	if got := string(first[:]) + string(rest); err != nil || got != want {
		t.Fatalf("output %q, want %q, read error %v", got, want, err)
	}
	if code := <-exited; code != 0 {
		t.Fatalf("exit %d, want 0 after writing the response", code)
	}
}

func TestClientFromArgsRecoversTheNameTheFlagParserDropped(t *testing.T) {
	if got := clientFromArgs([]string{"--", "--client", "grok"}); got != "grok" {
		t.Fatal(got)
	}
	if got := clientFromArgs([]string{"--client=codex"}); got != "codex" {
		t.Fatal(got)
	}
	if got := clientFromArgs([]string{"--event", "Stop"}); got != "" {
		t.Fatal(got)
	}
	var out, err bytes.Buffer
	code := runHookIO([]string{"--", "--client", "kimi", "--event", "PreToolUse"}, strings.NewReader("{"), &out, &err, func(string) string { return "" }, 200*time.Millisecond)
	if code != 0 || out.Len() != 0 {
		t.Fatalf("exit %d stdout %q stderr %q", code, out.String(), err.String())
	}
}

// One lost packet must not cost an edit its claim. The first request never answers,
// so only the second can make this hook finish without failing open.
func TestAStalledRequestDoesNotCostTheEditItsClaim(t *testing.T) {
	var calls, touches atomic.Int32
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path == "/v1/sessions" && calls.Add(1) == 1 {
			// The server notices a closed connection only after the body is read.
			_, _ = io.Copy(io.Discard, r.Body)
			<-r.Context().Done()
			return
		}
		if r.URL.Path == "/v1/claims/touch" {
			touches.Add(1)
			_, _ = w.Write([]byte(`{"action":"allow"}`))
			return
		}
		_, _ = w.Write([]byte(`{"execution_id":"ex","generation":1}`))
	}))
	defer srv.Close()
	repo := t.TempDir()
	if err := os.Mkdir(filepath.Join(repo, ".git"), 0o700); err != nil {
		t.Fatal(err)
	}
	token := filepath.Join(t.TempDir(), "token")
	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	payload, err := json.Marshal(map[string]any{"session_id": "s", "cwd": repo, "tool_name": "Edit", "tool_use_id": "t", "tool_input": map[string]string{"file_path": filepath.Join(repo, "a.go")}})
	if err != nil {
		t.Fatal(err)
	}
	var out, errText bytes.Buffer
	code := runHookIO([]string{"--client", "claude", "--event", "PreToolUse"}, bytes.NewReader(payload), &out, &errText, func(key string) string {
		switch key {
		case "IRIS_HUB_URL":
			return srv.URL
		case "IRIS_TOKEN_FILE":
			return token
		}
		return ""
	}, hook.DefaultDeadline)
	if code != 0 || touches.Load() != 1 {
		t.Fatalf("code %d touches %d stdout %q stderr %q", code, touches.Load(), out.String(), errText.String())
	}
}

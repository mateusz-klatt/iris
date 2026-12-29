package main

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"maps"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/store"
)

// lateBudget is the shell budget of the hooks below. No clock has to reach it unless something is
// wrong, and then it ends before the test gives up on the hook.
const lateBudget = hangLimit / 2

// A real `iris hook` on a checkout whose submodule makes the full status late: there git asks the
// submodule's file system monitor what changed, and that is this test binary, which never answers.
// The first hook trips the breaker, and the next one, another process, sends a reduced snapshot,
// for which git leaves the submodule alone. Once the cooldown is over, a hook sends that snapshot
// first and tries the full status afterwards. The hooks find git's launcher, as most do, and end
// with their budget, although the real git goes on until then. Nothing of a late git is left (ADR 018).
func TestALateSubmoduleLeavesTheNextHookReduced(t *testing.T) {
	if how := os.Getenv("IRIS_CHILD_HOW"); how != "" {
		_ = os.Setenv("IRIS_HUB_URL", os.Getenv("IRIS_CHILD_HUB_URL"))
		_ = os.Setenv("IRIS_TOKEN_FILE", os.Getenv("IRIS_CHILD_TOKEN_FILE"))
		// The hook itself has no deadline here, and its shell budget is long. The test ends the budget
		// of a late one by closing the connection that the hook opens when its full status starts.
		hookAfter = func(time.Duration) <-chan time.Time { return nil }
		hookShellDeadline = lateBudget
		if how == "late" {
			ended := make(chan struct{})
			hookShellTimeout = endsWith(ended)
			hookStatus = func(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
				if scope != gitinfo.FullScope {
					return gitinfo.StatusScope(ctx, root, scope, a)
				}
				finished := make(chan struct{})
				go func() {
					poll := time.NewTicker(time.Millisecond)
					defer poll.Stop()
					for !a.Started() {
						select {
						case <-finished:
							return
						case <-poll.C:
						}
					}
					// The parent waits for this acknowledgement and for the monitor before ending the budget.
					conn := connectPeer("hook")
					defer func() { _ = conn.Close() }()
					_, _ = io.Copy(io.Discard, conn)
					close(ended)
				}()
				entries, err := gitinfo.StatusScope(ctx, root, scope, a)
				close(finished)
				if !a.Started() {
					_ = connectPeer("full status returned without starting git").Close()
				}
				return entries, err
			}
		}
		os.Exit(runHook([]string{"--client", "claude", "--event", os.Getenv("IRIS_CHILD_EVENT")}))
	}
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	launcher, _ := gitPrograms(t)
	t.Setenv("PATH", filepath.Dir(launcher)+string(os.PathListSeparator)+os.Getenv("PATH"))
	super := filepath.Join(t.TempDir(), "super")
	lib := filepath.Join(super, "lib")
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command("git", append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "advice.addEmbeddedRepo=false"}, args...)...)
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	if err := os.MkdirAll(lib, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, dir := range []string{lib, super} {
		if err := os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q", "--template=", ".")
		git(dir, "add", ".")
		git(dir, "commit", "-qm", "all")
	}
	git(lib, "config", "core.fsmonitor", envPeerRole+"=monitor '"+filepath.ToSlash(os.Args[0])+"' -test.run=^TestHookPeer$")
	git(lib, "config", "core.fsmonitorHookVersion", "2")

	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var reduced atomic.Int32
	scratch := httptest.NewUnstartedServer(nil)
	handler := hub.New(s, "secret", []string{scratch.Listener.Addr().String()})
	scratch.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, _ := io.ReadAll(r.Body)
		r.Body = io.NopCloser(bytes.NewReader(body))
		answer := httptest.NewRecorder()
		handler.ServeHTTP(answer, r)
		// The hub took it, and it names the submodule that was left out.
		if r.URL.Path == "/v1/shell/scoped" && answer.Code == http.StatusOK && bytes.Contains(body, []byte(`"scope":{"mode":"dirty","submodules":["lib"]}`)) {
			reduced.Add(1)
		}
		maps.Copy(w.Header(), answer.Header())
		w.WriteHeader(answer.Code)
		_, _ = w.Write(answer.Body.Bytes())
	})
	scratch.Start()
	defer scratch.Close()
	token := filepath.Join(t.TempDir(), "hub.token")
	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}
	listener, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = listener.Close() }()
	t.Setenv(envPeerAt, listener.Addr().String())

	allow := string(hook.FallbackAllow(hook.ClientClaude).Stdout)
	run := func(event, how string, sent int32) {
		t.Helper()
		child := startHookChild(t, "TestALateSubmoduleLeavesTheNextHookReduced", super, "IRIS_CHILD_HOW="+how, "IRIS_CHILD_EVENT="+event,
			"IRIS_CHILD_HUB_URL="+scratch.URL, "IRIS_CHILD_TOKEN_FILE="+token)
		var monitor net.Conn
		if how == "late" {
			peers := acceptPeers(t, listener, child, "hook", "monitor")
			if got := reduced.Load(); got != sent {
				t.Fatalf("%d reduced snapshots when the full status looks into the submodule, want %d\n%s", got, sent, child.end())
			}
			monitor = peers["monitor"]
			_ = peers["hook"].Close()
		}
		if err := child.Wait(); err != nil || child.stdout.String() != allow {
			t.Fatalf("%s: %v and %q, want %q\n%s", event, err, child.stdout.String(), allow, child.stderr.String())
		}
		if monitor != nil && peerAnswers(t, monitor) {
			t.Fatal("what git left outlives the hook")
		}
		if got := reduced.Load(); got != sent {
			t.Fatalf("%d reduced snapshots after %s, want %d", got, event, sent)
		}
		hints := hook.ScopeHints(token, time.Now())
		if len(hints) != 1 || !hints[0].Suggested || hints[0].Due || !strings.Contains(hints[0].Reason, lateBudget.String()) {
			t.Fatalf("hints after %s: %+v", event, hints)
		}
	}
	run("PreToolUse", "late", 0)
	run("PostToolUse", "in time", 1)

	// The cooldown is over.
	breakers, err := filepath.Glob(filepath.Join(filepath.Dir(token), "sessions", "breaker-*"))
	if err != nil || len(breakers) != 1 {
		t.Fatalf("breakers %v, %v", breakers, err)
	}
	raw, err := os.ReadFile(breakers[0])
	if err != nil {
		t.Fatal(err)
	}
	var kept map[string]any
	if err := json.Unmarshal(raw, &kept); err != nil {
		t.Fatal(err)
	}
	kept["next_full_ms"] = time.Now().UnixMilli()
	raw, _ = json.Marshal(kept)
	if err := os.WriteFile(breakers[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
	run("PostToolUse", "late", 2)
}

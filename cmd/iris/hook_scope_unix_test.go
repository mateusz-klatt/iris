//go:build !windows

package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// slowStatusGit stands in for git: a full status records its pid and waits far past any
// budget; everything else, the reduced status included, is the real git. Each call is logged.
const slowStatusGit = `#!/bin/sh
printf '%s\n' "$*" >> "$IRIS_FAKE_GIT_LOG"
case " $* " in
*" status "*"--ignore-submodules=untracked"*) echo $$ >> "$IRIS_FAKE_GIT_PIDS"; exec sleep 30 ;;
esac
exec "$IRIS_REAL_GIT" "$@"
`

// gitRunning waits up to limit for pid to be gone, and gives its ps state if it is still running
// then. A zombie has stopped and only its parent's wait is outstanding, so it counts as gone. ps
// says a pid is gone by exiting with status 1 and no output. Any other error, or empty output
// without that exit status, fails the test because the process state is unknown.
func gitRunning(t *testing.T, pid int, limit time.Duration) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), limit+childLimit)
	defer cancel()
	for deadline := time.Now().Add(limit); ; time.Sleep(10 * time.Millisecond) {
		out, err := exec.CommandContext(ctx, "ps", "-o", "stat=", "-p", strconv.Itoa(pid)).Output()
		state := strings.TrimSpace(string(out))
		var exited *exec.ExitError
		switch {
		case errors.As(err, &exited) && exited.ExitCode() == 1 && state == "" && len(exited.Stderr) == 0:
			return ""
		case err != nil || state == "":
			t.Fatalf("ps could not say whether %d runs: %v %q", pid, err, state)
		case strings.HasPrefix(state, "Z"):
			return ""
		}
		if time.Now().After(deadline) {
			return state
		}
	}
}

// The cold hook's shell budget and whole-run deadline. The cold run measures whether a slow full
// status trips the breaker and is remembered, not how fast a loaded runner starts processes, and
// every timing condition that could refuse the trip scales with the budget: git must start with
// half of it left, before it ends, and before the run's own deadline. With the real 300 ms
// loopback budget, CI once ended this run with no breaker. The stand-in's full status still
// sleeps far past this budget, so it is still killed. The real values are held where no process
// start is timed: TestTheShellBudgetFollowsWhereTheHubIs holds the 300 ms loopback budget, and
// TestABreakerTripsOnlyWhenGitWasTheSlowPart holds the half-budget rule (internal/hook).
const (
	coldShellBudget = 3 * time.Second
	coldDeadline    = 10 * time.Second
)

// childLimit ends a process of these tests that hangs, long after every deadline it has itself.
const childLimit = 3 * time.Minute

// A real `iris hook` whose full git status cannot finish in its budget exits on time with valid
// output and leaves no git running, and the trip it wrote outlives it: the next hook process
// runs a reduced status and sends its snapshot on the scoped route. Once the cooldown is over, a
// hook sends that snapshot first and tries the full status afterwards. That one is stopped, too, and
// the hook still gives the hub's warning (ADR 018). Its budget ends when that git has started, and
// not by the clock, so a slow computer changes nothing.
func TestAHookThatTripsLeavesTheNextOneReduced(t *testing.T) {
	if os.Getenv("IRIS_TEST_HOOK_CHILD") == "1" {
		// TestMain clears inherited credentials; the parent passes its scratch hub under names
		// TestMain does not touch.
		_ = os.Setenv("IRIS_HUB_URL", os.Getenv("IRIS_CHILD_HUB_URL"))
		_ = os.Setenv("IRIS_TOKEN_FILE", os.Getenv("IRIS_CHILD_TOKEN_FILE"))
		args := []string{"--client", "claude", "--event", os.Getenv("IRIS_CHILD_EVENT")}
		if os.Getenv("IRIS_CHILD_UNTIL_GIT") == "1" {
			hookShellTimeout = func(ctx context.Context, d time.Duration) (context.Context, context.CancelFunc) {
				ctx, end := context.WithTimeout(ctx, d)
				go func() {
					for ctx.Err() == nil {
						if raw, _ := os.ReadFile(os.Getenv("IRIS_FAKE_GIT_PIDS")); bytes.HasSuffix(raw, []byte("\n")) {
							end()
						}
						time.Sleep(time.Millisecond)
					}
				}()
				return ctx, end
			}
		}
		if os.Getenv("IRIS_CHILD_UNHURRIED") == "1" {
			// The reduced hook is checked for what it does. With the real budgets, a loaded
			// machine spent the 300 ms loopback budget on the registration alone, so the hook
			// ran no git and sent nothing, and the test failed for the machine's speed.
			hookShellDeadline = time.Minute
			os.Exit(runHookIO(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, time.Minute))
		}
		hookShellDeadline = coldShellBudget
		os.Exit(runHookIO(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, coldDeadline))
	}
	realGit, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	base := t.TempDir()
	git := func(dir string, args ...string) {
		t.Helper()
		cmd := exec.Command(realGit, append([]string{"-c", "user.name=t", "-c", "user.email=t@example.com", "-c", "protocol.file.allow=always"}, args...)...)
		cmd.Dir = dir
		cmd.Env = append(os.Environ(), "GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		if out, err := cmd.CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, out)
		}
	}
	sub, super := filepath.Join(base, "sub"), filepath.Join(base, "super")
	for _, dir := range []string{sub, super} {
		if err = os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		git(dir, "init", "-q")
		if err = os.WriteFile(filepath.Join(dir, "file.txt"), []byte("x\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		git(dir, "add", "file.txt")
		git(dir, "commit", "-qm", "file")
	}
	git(super, "submodule", "-q", "add", sub, "lib")
	git(super, "commit", "-qm", "lib")
	const remote = "https://example.com/team/trip.git"
	git(super, "remote", "add", "origin", remote)

	fake := filepath.Join(base, "bin")
	if err = os.Mkdir(fake, 0o700); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(filepath.Join(fake, "git"), []byte(slowStatusGit), 0o700); err != nil {
		t.Fatal(err)
	}
	gitLog, pids := filepath.Join(base, "git.log"), filepath.Join(base, "git.pids")

	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	var mu sync.Mutex
	var routes []string
	scratch := httptest.NewUnstartedServer(nil)
	handler := hub.New(s, "secret", []string{scratch.Listener.Addr().String()})
	scratch.Config.Handler = http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		mu.Lock()
		routes = append(routes, r.Method+" "+r.URL.Path)
		mu.Unlock()
		handler.ServeHTTP(w, r)
	})
	scratch.Start()
	defer scratch.Close()
	token := filepath.Join(t.TempDir(), "hub.token")
	if err = os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	payload, _ := json.Marshal(map[string]any{"session_id": "trip", "cwd": super, "tool_name": "Bash", "tool_use_id": "t", "tool_input": map[string]string{"command": "make"}})
	exe, _ := os.Executable()
	// runChild runs one real hook process. The cold one gets coldDeadline and coldShellBudget. With
	// IRIS_CHILD_UNHURRIED it gets a minute for its whole run and for its shell reconcile, and with
	// IRIS_CHILD_UNTIL_GIT that reconcile ends once a full status has started.
	runChild := func(event string, settings ...string) (string, time.Duration) {
		t.Helper()
		ctx, cancel := context.WithTimeout(t.Context(), childLimit)
		defer cancel()
		cmd := exec.CommandContext(ctx, exe, "-test.run=^TestAHookThatTripsLeavesTheNextOneReduced$")
		cmd.WaitDelay = 10 * time.Second
		cmd.Env = append(os.Environ(), "IRIS_TEST_HOOK_CHILD=1", "IRIS_CHILD_EVENT="+event,
			"IRIS_CHILD_HUB_URL="+scratch.URL, "IRIS_CHILD_TOKEN_FILE="+token,
			"PATH="+fake+string(os.PathListSeparator)+os.Getenv("PATH"),
			"IRIS_REAL_GIT="+realGit, "IRIS_FAKE_GIT_LOG="+gitLog, "IRIS_FAKE_GIT_PIDS="+pids,
			"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
		cmd.Env = append(cmd.Env, settings...)
		cmd.Stdin = bytes.NewReader(payload)
		var stdout, stderr bytes.Buffer
		cmd.Stdout, cmd.Stderr = &stdout, &stderr
		started := time.Now()
		if err := cmd.Run(); err != nil {
			t.Fatalf("%s: %v\n%s", event, err, stderr.String())
		}
		return stdout.String(), time.Since(started)
	}
	readGitLog := func() string {
		raw, _ := os.ReadFile(gitLog)
		_ = os.Remove(gitLog)
		return string(raw)
	}

	// Launch the stand-in once before any hook runs. macOS assesses a new executable on its
	// first launch, and on an Intel Mac with macOS 26 that took 370 to 480 ms for a freshly
	// written script, longer than the hook's 300 ms loopback budget: the hook killed the
	// stand-in before it could log, and the test read an empty log. Later launches took 8 ms.
	// This run is outside every budget, so the hook below measures git, not that first launch.
	warm := exec.Command(filepath.Join(fake, "git"), "--version")
	warm.Env = append(os.Environ(), "IRIS_REAL_GIT="+realGit, "IRIS_FAKE_GIT_LOG="+gitLog, "IRIS_FAKE_GIT_PIDS="+pids)
	if out, err := warm.CombinedOutput(); err != nil {
		t.Fatalf("stand-in git --version: %v\n%s", err, out)
	}
	if calls := readGitLog(); calls != "--version\n" {
		t.Fatalf("stand-in logged %q", calls)
	}

	// The cold trip: the full status passes the cold budget and is killed. The time includes
	// starting the test binary, so it allows a second beyond the hook's own deadline.
	out, took := runChild("PreToolUse")
	if out != "{}\n" || took > coldDeadline+time.Second {
		t.Fatalf("first hook: %q in %v", out, took)
	}
	if calls := readGitLog(); !strings.Contains(calls, "--ignore-submodules=untracked") || strings.Contains(calls, "--ignore-submodules=dirty") {
		t.Fatalf("first hook ran:\n%s", calls)
	}
	// killed checks that the one full status since the last call is gone. The hook sends the kill
	// before it returns, but it does not wait for git to exit, and a killed git is a zombie until
	// its new parent reaps it. So this waits, within a bound, and counts a zombie as gone; a git
	// still running then is one the hook left behind.
	killed := func() {
		t.Helper()
		raw, _ := os.ReadFile(pids)
		_ = os.Remove(pids)
		pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
		if err != nil {
			t.Fatalf("pids %q", raw)
		}
		if state := gitRunning(t, pid, 5*time.Second); state != "" {
			t.Fatalf("the killed git %d is still running: %s", pid, state)
		}
	}
	killed()
	breakers, _ := filepath.Glob(filepath.Join(filepath.Dir(token), "sessions", "breaker-*"))
	if len(breakers) != 1 {
		t.Fatalf("breakers %v", breakers)
	}
	hints := hook.ScopeHints(token, time.Now())
	if len(hints) != 1 || !hints[0].Suggested || hints[0].Due || !strings.Contains(hints[0].Reason, coldShellBudget.String()) {
		t.Fatalf("hints %+v", hints)
	}

	// The next hook process runs reduced: it registers to learn the capability, then sends. It
	// runs unhurried, because this checks what it does, and the trip above already holds the real
	// budgets to account.
	if out, _ = runChild("PostToolUse", "IRIS_CHILD_UNHURRIED=1"); out != "{}\n" {
		t.Fatalf("second hook: %q", out)
	}
	if calls := readGitLog(); !strings.Contains(calls, "ls-files --stage -z") || !strings.Contains(calls, "--ignore-submodules=dirty") || strings.Contains(calls, "--ignore-submodules=untracked") {
		t.Fatalf("second hook ran:\n%s", calls)
	}
	scoped := func() int {
		mu.Lock()
		defer mu.Unlock()
		return strings.Count(strings.Join(routes, "\n"), "POST /v1/shell/scoped")
	}
	sent := scoped()
	if sent != 1 {
		t.Fatalf("%d reduced snapshots, want one", sent)
	}

	// The next command writes a file that another session holds, so the hub has something to say.
	client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: func(key string) string {
		return map[string]string{"IRIS_HUB_URL": scratch.URL, "IRIS_TOKEN_FILE": token}[key]
	}}}
	holder, err := client.RegisterSession(t.Context(), hubclient.SessionRequest{Client: "codex", SessionID: "holder", Host: "elsewhere", CWD: "/elsewhere", Worktree: "/elsewhere", RemoteURL: remote})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = client.Touch(t.Context(), hubclient.TouchRequest{ExecutionID: holder.ExecutionID, Generation: holder.Generation, ToolCallID: "held", Paths: []string{"held.txt"}}); err != nil {
		t.Fatal(err)
	}
	// The hook before it takes the snapshot that the one after it is compared with.
	if out, _ = runChild("PreToolUse", "IRIS_CHILD_UNHURRIED=1"); out != "{}\n" {
		t.Fatalf("hook before the next command: %q", out)
	}
	if calls := readGitLog(); !strings.Contains(calls, "--ignore-submodules=dirty") || strings.Contains(calls, "--ignore-submodules=untracked") {
		t.Fatalf("hook before the next command ran:\n%s", calls)
	}
	if now := scoped(); now != sent+1 {
		t.Fatalf("%d reduced snapshots before the next command, want %d", now, sent+1)
	}
	sent++
	if err = os.WriteFile(filepath.Join(super, "held.txt"), []byte("x\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	// End the cooldown. The hook tries the full status, which is still running at the end of the
	// budget, and gives the hub's answer all the same.
	raw, err := os.ReadFile(breakers[0])
	if err != nil {
		t.Fatal(err)
	}
	var kept map[string]any
	if err = json.Unmarshal(raw, &kept); err != nil {
		t.Fatal(err)
	}
	kept["next_full_ms"] = time.Now().UnixMilli()
	raw, _ = json.Marshal(kept)
	if err = os.WriteFile(breakers[0], raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if out, _ = runChild("PostToolUse", "IRIS_CHILD_UNHURRIED=1", "IRIS_CHILD_UNTIL_GIT=1"); !json.Valid([]byte(out)) || !strings.Contains(out, "held.txt") {
		t.Fatalf("third hook: %q", out)
	}
	reduced, full, found := strings.Cut(readGitLog(), "--ignore-submodules=dirty")
	if !found || strings.Contains(reduced, "--ignore-submodules=untracked") || strings.Count(full, "--ignore-submodules=untracked") != 1 {
		t.Fatalf("third hook ran:\n%s\nand then:\n%s", reduced, full)
	}
	killed()
	if now := scoped(); now != sent+1 {
		t.Fatalf("%d reduced snapshots, want %d", now, sent+1)
	}
	if hints = hook.ScopeHints(token, time.Now()); len(hints) != 1 || !hints[0].Suggested || hints[0].Due {
		t.Fatalf("hints after the try %+v", hints)
	}
}

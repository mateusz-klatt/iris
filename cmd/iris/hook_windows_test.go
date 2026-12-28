package main

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
)

// These tell this test binary what to be when it runs as another process of
// TestNothingOfGitOutlivesALateHook, and where that test listens.
const (
	envPeerRole = "IRIS_TEST_PEER_ROLE"
	envPeerAt   = "IRIS_TEST_PEER_AT"
)

// connectPeer tells the test that this process is there. The connection lasts as long as the
// process does, so the test sees its end without knowing its pid.
func connectPeer(role string) net.Conn {
	conn, err := net.Dial("tcp", os.Getenv(envPeerAt))
	if err != nil {
		os.Exit(2)
	}
	_, _ = io.WriteString(conn, role+"\n")
	return conn
}

// runPeer runs this test binary again in the given role.
func runPeer(role string) *exec.Cmd {
	cmd := exec.Command(os.Args[0], "-test.run=^TestHookPeer$")
	cmd.Env = append(os.Environ(), "IRIS_TEST_HOOK_CHILD=1", envPeerRole+"="+role)
	return cmd
}

// A process that git or the test starts beside a hook. It echoes what the test writes, and ends
// when the test closes the connection. As a monitor that leaves something, it starts that and fails
// at once, and git goes on without a monitor.
func TestHookPeer(t *testing.T) {
	role := os.Getenv(envPeerRole)
	if role == "" {
		t.Skip("runs only as another process of TestNothingOfGitOutlivesALateHook")
	}
	if role == "leaves" {
		if err := runPeer("left").Start(); err != nil {
			t.Fatal(err)
		}
		os.Exit(1)
	}
	conn := connectPeer(role)
	_, _ = io.Copy(conn, conn)
	os.Exit(1)
}

// peerAnswers is whether the process at the other end still lives. It waits for the answer or for
// the end of the connection, which Windows closes with the process.
func peerAnswers(t *testing.T, conn net.Conn) bool {
	t.Helper()
	_ = conn.SetDeadline(time.Now().Add(hangLimit))
	_, err := conn.Write([]byte{'?'})
	if err == nil {
		_, err = io.ReadFull(conn, make([]byte, 1))
	}
	if errors.Is(err, os.ErrDeadlineExceeded) {
		t.Fatal("a process neither answers nor ends")
	}
	return err == nil
}

// overBudget is a context that says, when it ends, that its time ran out.
type overBudget struct{ context.Context }

func (c overBudget) Err() error {
	if c.Context.Err() == nil {
		return nil
	}
	return context.DeadlineExceeded
}

// gitPrograms are the two programs of Git for Windows that a hook can find as git: cmd\git.exe, a
// launcher that waits for the real git, and that one itself, which Git Bash puts first.
func gitPrograms(t *testing.T) (launcher, real string) {
	t.Helper()
	out, err := exec.Command("git", "--exec-path").Output()
	if err != nil {
		t.Fatal(err)
	}
	real = filepath.Join(filepath.FromSlash(strings.TrimSpace(string(out))), "git.exe")
	launcher = filepath.Join(filepath.Dir(real), "..", "..", "..", "cmd", "git.exe")
	for _, program := range []string{launcher, real} {
		if _, err := os.Stat(program); err != nil {
			t.Fatal(err)
		}
	}
	return launcher, real
}

// waitForStatus waits until this process has seen the end of the git status it started. If that
// takes too long, it ends the process and says so.
func waitForStatus() {
	stacks := make([]byte, 1<<20)
	for deadline := time.Now().Add(hangLimit); ; time.Sleep(time.Millisecond) {
		n := runtime.Stack(stacks, true)
		// A dump that fills the buffer can be cut off, so it doesn't show that the status is over.
		if n < len(stacks) && !bytes.Contains(stacks[:n], []byte("gitinfo.StatusScope(")) {
			return
		}
		if time.Now().After(deadline) {
			_, _ = fmt.Fprintf(os.Stderr, "this hook has not seen the end of its git status:\n%s\n", stacks[:n])
			os.Exit(3)
		}
	}
}

// Git asks its file system monitor what changed, and here the monitor is this test binary, which
// never answers: a process that the real git started, below a shell and maybe the launcher. It ends
// with the hook, whether the hook runs out of time, only its shell budget does, or its client kills
// it. In the second case the hook finds the real git.exe. Stopping it ends that git alone, so the
// hook sees git's end while the monitor still runs. What the client started beside the hook lives
// on, and so does what a finished git left running. The last case is the same hook without the tie
// of the real command, where the monitor goes on: it shows that this test can tell.
func TestNothingOfGitOutlivesALateHook(t *testing.T) {
	args := []string{"--client", "claude", "--event", "PreToolUse"}
	if how := os.Getenv("IRIS_CHILD_HOW"); how != "" {
		_ = os.Setenv("IRIS_HUB_URL", os.Getenv("IRIS_CHILD_HUB_URL"))
		// Not the clock ends the hook's time or its shell budget, but the test, when it closes this
		// connection.
		conn, ended := connectPeer("hook"), make(chan struct{})
		go func() { _, _ = io.Copy(io.Discard, conn); close(ended) }()
		late := make(chan time.Time)
		hookAfter = func(time.Duration) <-chan time.Time { return late }
		hookShellTimeout = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
			return context.WithCancel(ctx)
		}
		if how == "over budget" {
			hookShellTimeout = func(ctx context.Context, _ time.Duration) (context.Context, context.CancelFunc) {
				ctx, end := context.WithCancel(ctx)
				go func() { <-ended; end() }()
				return overBudget{ctx}, end
			}
		} else {
			go func() { <-ended; close(late) }()
		}
		if how == "untied" {
			os.Exit(runHookIO(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, hook.DefaultDeadline))
		}
		exit := runHook(args)
		if how == "over budget" {
			waitForStatus()
		}
		os.Exit(exit)
	}
	launcher, realGit := gitPrograms(t)
	hub := httptest.NewServer(http.NotFoundHandler())
	defer hub.Close()
	allow := string(hook.FallbackAllow(hook.ClientClaude).Stdout)
	for _, tc := range []struct {
		name, how string
		git       string // the program that the hook finds as git
		monitor   string // the role of git's monitor
		fromGit   string // the role of the process that git leaves
		end       func(hook *exec.Cmd, conn net.Conn)
		exit      int
		stdout    string
		lives     bool // whether that process outlives the hook
	}{
		{name: "the hook runs out of time", how: "tied", git: launcher, monitor: "monitor", fromGit: "monitor", stdout: allow,
			end: func(_ *exec.Cmd, conn net.Conn) { _ = conn.Close() }},
		{name: "its shell budget runs out, and it sees the end of git", how: "over budget", git: realGit, monitor: "monitor", fromGit: "monitor", stdout: allow,
			end: func(_ *exec.Cmd, conn net.Conn) { _ = conn.Close() }},
		{name: "the client kills the hook", how: "tied", git: launcher, monitor: "monitor", fromGit: "monitor", exit: 1,
			end: func(hook *exec.Cmd, _ net.Conn) { _ = hook.Process.Kill() }},
		{name: "git finished in time", how: "tied", git: launcher, monitor: "leaves", fromGit: "left", stdout: allow, lives: true,
			end: func(*exec.Cmd, net.Conn) {}},
		{name: "a hook that is not tied to its gits", how: "untied", git: launcher, monitor: "monitor", fromGit: "monitor", stdout: allow, lives: true,
			end: func(_ *exec.Cmd, conn net.Conn) { _ = conn.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("PATH", filepath.Dir(tc.git)+string(os.PathListSeparator)+os.Getenv("PATH"))
			root := t.TempDir()
			monitor := envPeerRole + "=" + tc.monitor + " '" + filepath.ToSlash(os.Args[0]) + "' -test.run=^TestHookPeer$"
			for _, args := range [][]string{{"init", "-q", "--template=", "."}, {"config", "core.fsmonitor", monitor}, {"config", "core.fsmonitorHookVersion", "2"}} {
				git := exec.Command("git", args...)
				git.Dir = root
				if out, err := git.CombinedOutput(); err != nil {
					t.Fatalf("git %v: %v\n%s", args, err, out)
				}
			}
			listener, err := net.Listen("tcp", "127.0.0.1:0")
			if err != nil {
				t.Fatal(err)
			}
			t.Setenv(envPeerAt, listener.Addr().String())

			beside := runPeer("beside")
			if err := beside.Start(); err != nil {
				t.Fatal(err)
			}
			// Closing the listener also ends a process that was not accepted yet.
			defer func() { _ = listener.Close(); _ = beside.Process.Kill(); _ = beside.Wait() }()
			payload, _ := json.Marshal(map[string]any{"session_id": "late", "cwd": root, "tool_name": "Bash", "tool_use_id": "t", "tool_input": map[string]string{"command": "make"}})
			var stdout, stderr bytes.Buffer
			ctx, cancel := context.WithTimeout(t.Context(), hangLimit)
			defer cancel()
			child := exec.CommandContext(ctx, os.Args[0], "-test.run=^TestNothingOfGitOutlivesALateHook$")
			child.WaitDelay = hangLimit
			child.Env = append(os.Environ(), "IRIS_TEST_HOOK_CHILD=1", "IRIS_CHILD_HOW="+tc.how, "IRIS_CHILD_HUB_URL="+hub.URL)
			child.Stdin, child.Stdout, child.Stderr = bytes.NewReader(payload), &stdout, &stderr
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}
			// endHook ends the hook when the test cannot go on, and returns what it wrote to stderr.
			endHook := func() string {
				cancel()
				_ = child.Wait()
				return stderr.String()
			}

			peers := map[string]net.Conn{}
			for range 3 {
				_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(hangLimit))
				conn, err := listener.Accept()
				if err != nil {
					t.Fatalf("no further process beside %v: %v\n%s", peers, err, endHook())
				}
				defer func() { _ = conn.Close() }()
				_ = conn.SetReadDeadline(time.Now().Add(hangLimit))
				role := ""
				for b := []byte{0}; !strings.HasSuffix(role, "\n"); role += string(b) {
					if _, err := io.ReadFull(conn, b); err != nil {
						t.Fatalf("a process did not say its role, only %q: %v\n%s", role, err, endHook())
					}
				}
				_ = conn.SetReadDeadline(time.Time{})
				peers[strings.TrimSpace(role)] = conn
			}
			if peers["hook"] == nil || peers["beside"] == nil || peers[tc.fromGit] == nil {
				t.Fatalf("processes: %v\n%s", peers, endHook())
			}

			tc.end(child, peers["hook"])
			_ = child.Wait()
			if got := child.ProcessState.ExitCode(); got != tc.exit || stdout.String() != tc.stdout {
				t.Errorf("the hook ended with %d and %q, want %d and %q\n%s", got, stdout.String(), tc.exit, tc.stdout, stderr.String())
			}
			if got := peerAnswers(t, peers[tc.fromGit]); got != tc.lives {
				t.Errorf("what git left outlives the hook: %v, want %v", got, tc.lives)
			}
			if !peerAnswers(t, peers["beside"]) {
				t.Error("what the client started beside the hook ended with it")
			}
		})
	}
}

package main

import (
	"bytes"
	"encoding/json"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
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
func peerAnswers(conn net.Conn) bool {
	_ = conn.SetDeadline(time.Now().Add(hangLimit))
	if _, err := conn.Write([]byte{'?'}); err != nil {
		return false
	}
	_, err := io.ReadFull(conn, make([]byte, 1))
	return err == nil
}

// Git asks its file system monitor what changed, and here the monitor is this test binary, which
// never answers: a process that the real git started, below its launcher and a shell. It ends with
// the hook, whether the hook runs out of time or its client kills it. What the client started
// beside the hook lives on, and so does what a finished git left running. The last case is the same
// hook without the tie of the real command, where the monitor goes on: it shows that this test can
// tell.
func TestNothingOfGitOutlivesALateHook(t *testing.T) {
	args := []string{"--client", "claude", "--event", "PreToolUse"}
	if how := os.Getenv("IRIS_CHILD_HOW"); how != "" {
		_ = os.Setenv("IRIS_HUB_URL", os.Getenv("IRIS_CHILD_HUB_URL"))
		// The hook runs out of time when the test closes this connection, not by the clock.
		hookShellDeadline = hangLimit
		hookAfter = func(time.Duration) <-chan time.Time {
			late := make(chan time.Time)
			go func() {
				_, _ = io.Copy(io.Discard, connectPeer("hook"))
				close(late)
			}()
			return late
		}
		if how == "untied" {
			os.Exit(runHookIO(args, os.Stdin, os.Stdout, os.Stderr, os.Getenv, hook.DefaultDeadline))
		}
		os.Exit(runHook(args))
	}
	hub := httptest.NewServer(http.NotFoundHandler())
	defer hub.Close()
	allow := string(hook.FallbackAllow(hook.ClientClaude).Stdout)
	for _, tc := range []struct {
		name, how string
		monitor   string // the role of git's monitor
		fromGit   string // the role of the process that git leaves
		end       func(hook *exec.Cmd, conn net.Conn)
		exit      int
		stdout    string
		lives     bool // whether that process outlives the hook
	}{
		{name: "the hook runs out of time", how: "tied", monitor: "monitor", fromGit: "monitor", stdout: allow,
			end: func(_ *exec.Cmd, conn net.Conn) { _ = conn.Close() }},
		{name: "the client kills the hook", how: "tied", monitor: "monitor", fromGit: "monitor", exit: 1,
			end: func(hook *exec.Cmd, _ net.Conn) { _ = hook.Process.Kill() }},
		{name: "git finished in time", how: "tied", monitor: "leaves", fromGit: "left", stdout: allow, lives: true,
			end: func(*exec.Cmd, net.Conn) {}},
		{name: "a hook that is not tied to its gits", how: "untied", monitor: "monitor", fromGit: "monitor", stdout: allow, lives: true,
			end: func(_ *exec.Cmd, conn net.Conn) { _ = conn.Close() }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			root := t.TempDir()
			monitor := envPeerRole + "=" + tc.monitor + " '" + filepath.ToSlash(os.Args[0]) + "' -test.run=^TestHookPeer$"
			for _, args := range [][]string{{"init", "-q", "--template=", "."}, {"config", "core.fsmonitor", monitor}} {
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
			defer func() { _ = listener.Close(); _ = beside.Wait() }()
			payload, _ := json.Marshal(map[string]any{"session_id": "late", "cwd": root, "tool_name": "Bash", "tool_use_id": "t", "tool_input": map[string]string{"command": "make"}})
			var stdout bytes.Buffer
			child := exec.Command(os.Args[0], "-test.run=^TestNothingOfGitOutlivesALateHook$")
			child.Env = append(os.Environ(), "IRIS_TEST_HOOK_CHILD=1", "IRIS_CHILD_HOW="+tc.how, "IRIS_CHILD_HUB_URL="+hub.URL)
			child.Stdin, child.Stdout = bytes.NewReader(payload), &stdout
			if err := child.Start(); err != nil {
				t.Fatal(err)
			}

			peers := map[string]net.Conn{}
			for range 3 {
				_ = listener.(*net.TCPListener).SetDeadline(time.Now().Add(hangLimit))
				conn, err := listener.Accept()
				if err != nil {
					t.Fatalf("no further process beside %v: %v", peers, err)
				}
				defer func() { _ = conn.Close() }()
				role := ""
				for b := []byte{0}; !strings.HasSuffix(role, "\n"); role += string(b) {
					if _, err := io.ReadFull(conn, b); err != nil {
						t.Fatalf("a process ended after %q: %v", role, err)
					}
				}
				peers[strings.TrimSpace(role)] = conn
			}
			if peers["hook"] == nil || peers["beside"] == nil || peers[tc.fromGit] == nil {
				t.Fatalf("processes: %v", peers)
			}

			tc.end(child, peers["hook"])
			_ = child.Wait()
			if got := child.ProcessState.ExitCode(); got != tc.exit || stdout.String() != tc.stdout {
				t.Errorf("the hook ended with %d and %q, want %d and %q", got, stdout.String(), tc.exit, tc.stdout)
			}
			if got := peerAnswers(peers[tc.fromGit]); got != tc.lives {
				t.Errorf("what git left outlives the hook: %v, want %v", got, tc.lives)
			}
			if !peerAnswers(peers["beside"]) {
				t.Error("what the client started beside the hook ended with it")
			}
		})
	}
}

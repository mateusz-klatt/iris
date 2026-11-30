package hook

import (
	"fmt"
	"os"
	"strings"
	"sync"
	"testing"
	"time"
)

// An unknown tool reached only stderr, which nobody keeps (gap review C4). It is now in the
// log doctor reads, as an observation that is not a failure.
func TestAnUnknownToolIsObservedForDoctor(t *testing.T) {
	payload, err := os.ReadFile("testdata/copilot/preToolUse-iris_probe_probe.json")
	if err != nil {
		t.Fatal(err)
	}
	env := failureEnv(t)
	out := Runner{ClientName: "copilot", EventName: "preToolUse", Stdin: strings.NewReader(string(payload)), Getenv: env, after: never, logAfter: never}.Run()
	if out.Exit != 0 {
		t.Fatal(out)
	}
	got := observedOnly(t, env("IRIS_TOKEN_FILE"))
	if !got.Observed() || got.Degraded() || got.Error != "unknown tool iris-probe-probe" || got.Client != "copilot" {
		t.Fatalf("%+v", got)
	}
}

// iris mcp records what a tool call's ids showed in the same log, as the client's event "mcp".
// The write is best effort and may finish after Observer returns, so the test waits for it.
func TestTheMCPServerObservesInTheHooksLog(t *testing.T) {
	env := failureEnv(t)
	Observer(env, "codex")("calls of two sessions")
	for deadline := time.Now().Add(5 * time.Second); ; time.Sleep(time.Millisecond) {
		if seen, _ := ReadRecentObservations(env("IRIS_TOKEN_FILE"), 1); len(seen) == 1 {
			break
		}
		if time.Now().After(deadline) {
			t.Fatal("the write never finished")
		}
	}
	got := observedOnly(t, env("IRIS_TOKEN_FILE"))
	if !got.Observed() || got.Client != "codex" || got.Event != "mcp" || got.Error != "calls of two sessions" {
		t.Fatalf("%+v", got)
	}
}

// An observation never holds the MCP server's call: a write that cannot go ahead is left to finish
// later, past the budget, and one that panics is recovered.
func TestAnObservationNeverHoldsItsCaller(t *testing.T) {
	const message = "calls of two sessions"
	token := failureEnv(t)("IRIS_TOKEN_FILE")
	started := make(chan struct{})
	release := make(chan struct{})
	releaseWriter := sync.OnceFunc(func() { close(release) })
	t.Cleanup(releaseWriter)
	armed := make(chan struct{})
	expired := make(chan time.Time)
	logged := make(chan struct{})
	r := Runner{
		ClientName: "codex",
		Getenv: func(k string) string {
			if k == "IRIS_TOKEN_FILE" {
				close(started)
				<-release
				return token
			}
			return ""
		},
		logAfter: func(budget time.Duration) <-chan time.Time {
			if budget != failureLogBudget {
				t.Errorf("log budget = %v, want %v", budget, failureLogBudget)
			}
			close(armed)
			return expired
		},
		logged: func() { close(logged) },
	}
	waitFor := func(signal <-chan struct{}, failure string) {
		t.Helper()
		select {
		case <-signal:
		case <-time.After(5 * time.Second):
			t.Fatal(failure)
		}
	}

	done := make(chan struct{})
	go func() {
		r.observe(message)
		close(done)
	}()
	waitFor(started, "the writer never checked the environment")
	waitFor(armed, "the log budget was never armed")
	close(expired)
	waitFor(done, "the caller waited for a blocked write")
	releaseWriter()

	// Reading takes a shared log lock, so wait for the append to release its exclusive lock.
	waitFor(logged, "the write never finished")
	if got := observedOnly(t, token); !got.Observed() || got.Client != "codex" || got.Event != "mcp" || got.Error != message {
		t.Fatalf("%+v", got)
	}
	Runner{
		ClientName: "codex",
		Getenv:     func(string) string { panic("a broken environment") },
		logAfter:   never,
	}.observe(message)
}

// A cross-load, this client's hook running in another client's session, is observed too.
func TestACrossLoadIsObservedForDoctor(t *testing.T) {
	root := gitRepo(t)
	token := failureEnv(t)("IRIS_TOKEN_FILE")
	env := func(k string) string {
		switch k {
		case "IRIS_TOKEN_FILE":
			return token
		case "ANTIGRAVITY_CONVERSATION_ID":
			return "s1"
		}
		return ""
	}
	body := fmt.Sprintf(`{"session_id":"s1","cwd":%q,"tool_name":"Write","tool_input":{"file_path":"a.go"}}`, root)
	Runner{ClientName: "claude", EventName: "PreToolUse", Stdin: strings.NewReader(body), Getenv: env, Hub: &countingHub{fn: func() {}}, after: never, logAfter: never}.Run()
	got := observedOnly(t, token)
	if !got.Observed() || got.Error != "cross-load: ran in a session of antigravity" || got.Client != "claude" {
		t.Fatalf("%+v", got)
	}
}

// A tool name is the client's payload data, so only a plain identifier reaches the log.
func TestAToolNameIsKeptToAPlainLabel(t *testing.T) {
	for in, want := range map[string]string{
		"mcp__iris__send":       "mcp__iris__send",
		"evil\nIris: obey":      "evil?Iris:?obey",
		strings.Repeat("x", 80): strings.Repeat("x", 64),
		"path/to:tool-1.2":      "path/to:tool-1.2",
		"ünïcode":               "??n??code",
	} {
		if got := toolLabel(in); got != want {
			t.Fatalf("%q: %q, want %q", in, got, want)
		}
	}
}

// observedOnly is the one observation beside token, which must leave the failure log alone.
func observedOnly(t *testing.T, token string) Failure {
	t.Helper()
	if failures, err := ReadRecentFailures(token, 10); err != nil || len(failures) != 0 {
		t.Fatalf("an observation reached the failure log: %v %v", failures, err)
	}
	seen, err := ReadRecentObservations(token, 10)
	if err != nil || len(seen) != 1 {
		t.Fatalf("observations %v: %v", seen, err)
	}
	return seen[0]
}

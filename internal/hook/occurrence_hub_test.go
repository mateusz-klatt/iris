package hook

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// refusingTouch registers sessions and refuses every touch with err.
type refusingTouch struct {
	recoveryHub
	err error
}

func (h *refusingTouch) Touch(context.Context, hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	return hubclient.TouchResponse{}, h.err
}

const (
	claudeID = "toolu_01AD27UAFNBWTsztVgpWtPt2"
	codexID  = "exec-e1dd04b3-fcb5-432d-a73e-699c2129a301"
	// Codex names a patch from a shell command this way.
	shellPatchID = "01a26a26-398a-7e53-87a4-63972c62b2f0"
)

func TestOnlyACallWithItsOwnIDIsDeniedOnARefusedClaim(t *testing.T) {
	root := gitRepo(t)
	claude := func(id string) string { return writeCall(root, "s1", id, "a.go") }
	codex := func(id string) string {
		return `{"session_id":"s1","cwd":` + quote(root) + `,"hook_event_name":"PreToolUse","tool_name":"apply_patch","tool_use_id":` + quote(id) + `,"tool_input":{"command":"*** Begin Patch\n*** Add File: a.go\n+x\n*** End Patch"}}`
	}
	cursor := `{"conversation_id":"s1","session_id":"s1","cwd":` + quote(root) + `,"hook_event_name":"preToolUse","tool_name":"Write","tool_use_id":` + quote(claudeID) + `,"tool_input":{"file_path":` + quote(filepath.Join(root, "a.go")) + `}}`
	unverified := strings.Replace(claude(claudeID), `"session_id":"s1"`, `"session_id":"s1","sessionId":"s2"`, 1)
	for _, tc := range []struct {
		name, client, event, payload string
		code, reason                 string
	}{
		{"claude lost", "claude", "PreToolUse", claude(claudeID), "lost", claimLost},
		{"claude key reused", "claude", "PreToolUse", claude(claudeID), "key_reused", ""},
		{"codex lost", "codex", "PreToolUse", codex(codexID), "lost", claimLost},
		{"codex key reused", "codex", "PreToolUse", codex(codexID), "key_reused", ""},
		{"codex patch from a shell command", "codex", "PreToolUse", strings.Replace(codex(shellPatchID), `"tool_use_id"`, `"parent_tool_use_id":"`+codexID+`","tool_use_id"`, 1), "lost", claimLost},
		{"the same ID with a parent that is no ID", "codex", "PreToolUse", strings.Replace(codex(shellPatchID), `"tool_use_id"`, `"parent_tool_use_id":7,"tool_use_id"`, 1), "lost", ""},
		{"the same ID without its shell call", "codex", "PreToolUse", codex(shellPatchID), "lost", ""},
		{"another refusal", "claude", "PreToolUse", claude(claudeID), "conflict", ""},
		{"a server failure", "claude", "PreToolUse", claude(claudeID), "internal", ""},
		{"claude without an ID", "claude", "PreToolUse", claude(""), "lost", ""},
		{"a numbered ID", "claude", "PreToolUse", claude("call_1"), "lost", ""},
		{"codex with another kind of ID", "codex", "PreToolUse", codex("call_00000000000000000000000000000608"), "lost", ""},
		{"an ID in another field", "claude", "PreToolUse", strings.Replace(claude(claudeID), "tool_use_id", "tool_call_id", 1), "lost", ""},
		{"two ID fields that disagree", "claude", "PreToolUse", strings.Replace(claude(claudeID), `"tool_use_id"`, `"tool_call_id":"other","tool_use_id"`, 1), "lost", ""},
		{"an unverified conversation", "claude", "PreToolUse", unverified, "lost", ""},
		{"another client", "cursor", "preToolUse", cursor, "lost", ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := failureEnv(t)
			out := Runner{
				ClientName: tc.client, EventName: tc.event, Stdin: strings.NewReader(tc.payload), Getenv: env,
				Hub: &refusingTouch{recoveryHub{generation: 1}, &hubclient.Error{Code: tc.code}}, after: never, logAfter: never, lockClock: stands,
			}.Run()
			if tc.reason == "" {
				assertAllow(t, Client(tc.client), out)
				if failure := waitForFailure(t, env("IRIS_TOKEN_FILE")); failure.Stage != "touch" { // gitleaks:allow (a test token path, not a credential)
					t.Fatalf("the allowed edit was not recorded as a failure at touch: %+v", failure)
				}
				return
			}
			if text := string(out.Stdout); !strings.Contains(text, `"permissionDecision":"deny"`) || !strings.Contains(text, tc.reason) {
				t.Fatalf("output %s", text)
			}
			if failures, err := ReadRecentFailures(env("IRIS_TOKEN_FILE"), 10); err != nil || len(failures) != 0 { // gitleaks:allow (a test token path, not a credential)
				t.Fatalf("a deliberate refusal was recorded as a failure: %+v, %v", failures, err)
			}
		})
	}
}

func writeCall(root, session, id, file string) string {
	return `{"session_id":` + quote(session) + `,"cwd":` + quote(root) + `,"hook_event_name":"PreToolUse","tool_name":"Write","tool_use_id":` + quote(id) + `,"tool_input":{"file_path":` + quote(filepath.Join(root, file)) + `}}`
}

// callID is the n-th call ID of a test, in Claude Code's shape.
func callID(n int) string { return fmt.Sprintf("toolu_%024d", n) }

func refused(out string) bool { return strings.Contains(out, `"permissionDecision":"deny"`) }

// betweenRegistrationAndTouch runs during once, after the hub accepted the session and before it
// sees the touch.
type betweenRegistrationAndTouch struct {
	*hubclient.Client
	during func()
}

func (h betweenRegistrationAndTouch) RegisterSession(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	sess, err := h.Client.RegisterSession(ctx, req)
	h.during()
	return sess, err
}

// A refused edit must work when the model makes it again, with no new session, whatever made the
// hub refuse it (#464).
func TestADeniedEditSucceedsWhenMadeAgain(t *testing.T) {
	type world struct {
		*restoredHook
		clock *hookClock
		live  *store.Store
	}
	edit := func(w *world, id int, file string) string {
		return w.run("PreToolUse", writeCall(w.root, "s1", callID(id), file))
	}
	interrupted := func(w *world, during func()) string {
		client := betweenRegistrationAndTouch{&hubclient.Client{Config: hubclient.EnvConfig{Getenv: w.getenv}}, during}
		return string(w.runner("PreToolUse", writeCall(w.root, "s1", callID(1), "a.go"), client).Run().Stdout)
	}
	restart := func(w *world) {
		_ = w.live.Close()
		live, err := store.Open(w.livePath, w.clock)
		if err != nil {
			w.t.Fatal(err)
		}
		// The subtest's own cleanup: Windows cannot remove its directory while the database is open.
		w.t.Cleanup(func() { _ = live.Close() })
		w.live = live
		w.serve(live)
	}
	for _, tc := range []struct {
		name   string
		refuse func(*world) string
	}{
		{"the hub restarts before the touch", func(w *world) string {
			return interrupted(w, func() { restart(w) })
		}},
		{"the session's lease ends before the touch", func(w *world) string {
			return interrupted(w, func() { w.clock.advance(time.Hour) })
		}},
		{"the claim expired and the same call is repeated", func(w *world) string {
			if out := edit(w, 1, "a.go"); refused(out) {
				t.Fatal(out)
			}
			w.clock.advance(11 * time.Minute)
			w.prompt()
			return edit(w, 1, "a.go")
		}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			clock := &hookClock{wall: time.Unix(1800000000, 0)}
			h, live := newRestoredHook(t, clock)
			w := &world{h, clock, live}
			w.prompt()
			if out := tc.refuse(w); !refused(out) || !strings.Contains(out, claimLost) {
				t.Fatalf("the refused edit: %s", out)
			}
			if out := edit(w, 2, "a.go"); refused(out) {
				t.Fatalf("the same edit made again was denied: %s", out)
			}
			// The second try holds a real claim, so another session is now refused on the path.
			if out := w.run("PreToolUse", writeCall(w.root, "s2", callID(3), "a.go")); !refused(out) || !strings.Contains(out, "is held by") {
				t.Fatalf("the repeated edit was allowed but not claimed: %s", out)
			}
		})
	}
}

// The same request again, as after a timeout, or from hooks installed twice, is not a refusal.
func TestAGenuineRetryGetsItsStoredAnswer(t *testing.T) {
	h, _ := newRestoredHook(t, &hookClock{wall: time.Unix(1800000000, 0)})
	h.prompt()
	mine := writeCall(h.root, "s1", callID(1), "a.go")
	var wg sync.WaitGroup
	outs := make([]string, 4)
	for i := range outs {
		wg.Go(func() {
			client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: h.getenv}}
			r := h.runner("PreToolUse", mine, client)
			r.Memory = patientMemory(h.getenv)
			outs[i] = string(r.Run().Stdout)
		})
	}
	wg.Wait()
	for _, out := range append(outs, h.run("PreToolUse", mine)) {
		if refused(out) {
			t.Fatalf("a retry of the same edit was denied: %s", out)
		}
	}
	// Nor did any copy get through by failing open.
	if failures, err := ReadRecentFailures(h.getenv("IRIS_TOKEN_FILE"), 10); err != nil || len(failures) != 0 { // gitleaks:allow (a test token path, not a credential)
		t.Fatalf("a copy failed open: %+v, %v", failures, err)
	}
	// A stored conflict stays a conflict, with its holder named.
	theirs := writeCall(h.root, "s2", callID(2), "a.go")
	first, again := h.run("PreToolUse", theirs), h.run("PreToolUse", theirs)
	if !strings.Contains(first, "is held by") || again != first {
		t.Fatalf("the retry of a refused edit: %s, first %s", again, first)
	}
}

// Without proof of its generation, a session waits out the hub's recovery, and no longer (D9).
func TestADeniedEditWithoutProofWaitsForTheRecoveryToEnd(t *testing.T) {
	clock := &hookClock{wall: time.Unix(1800000000, 0)}
	h, live := newRestoredHook(t, clock)
	client := betweenRegistrationAndTouch{&hubclient.Client{Config: hubclient.EnvConfig{Getenv: h.getenv}}, func() {
		_ = live.Close()
		restarted, err := store.Open(h.livePath, clock)
		if err != nil {
			t.Fatal(err)
		}
		t.Cleanup(func() { _ = restarted.Close() })
		h.serve(restarted)
	}}
	out := string(h.runner("PreToolUse", writeCall(h.root, "s1", callID(1), "a.go"), client).Run().Stdout)
	if !refused(out) || !strings.Contains(out, claimLost) {
		t.Fatalf("the interrupted edit: %s", out)
	}
	if err := os.Remove(sessionsFor(h.getenv).name("claude", "s1")); err != nil {
		t.Fatal(err)
	}
	if out = h.run("PreToolUse", writeCall(h.root, "s1", callID(2), "a.go")); !refused(out) || !strings.Contains(out, recovering) {
		t.Fatalf("an edit without proof during the recovery: %s", out)
	}
	clock.advance(121 * time.Second)
	if out = h.run("PreToolUse", writeCall(h.root, "s1", callID(3), "a.go")); refused(out) {
		t.Fatalf("the edit was still denied after the recovery: %s", out)
	}
	if out = h.run("PreToolUse", writeCall(h.root, "s2", callID(4), "a.go")); !refused(out) || !strings.Contains(out, "is held by") {
		t.Fatalf("the edit after the recovery was not claimed: %s", out)
	}
}

// The hub compares a retry with what it knows of the checkout. If another registration changes the
// recorded remote in between, the same request gets key_reused although its first copy took the
// claim. Denying on key_reused would stop that edit, so it must not until the hub tells the two
// apart (#464).
func TestAGenuineRetryAfterTheRemoteChangesIsAllowed(t *testing.T) {
	h, _ := newRestoredHook(t, &hookClock{wall: time.Unix(1800000000, 0)})
	h.root = t.TempDir()
	git := func(args ...string) {
		if out, err := exec.Command("git", append([]string{"-C", h.root}, args...)...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v: %s", args, err, out)
		}
	}
	git("init", "-q", "--initial-branch=main")
	git("remote", "add", "origin", "https://example.com/team/project.git")
	mine := writeCall(h.root, "s1", callID(1), "a.go")
	if out := h.run("PreToolUse", mine); refused(out) {
		t.Fatal(out)
	}
	client := betweenRegistrationAndTouch{&hubclient.Client{Config: hubclient.EnvConfig{Getenv: h.getenv}}, func() {
		git("remote", "set-url", "origin", "https://example.com/team/renamed.git")
		h.run("UserPromptSubmit", `{"session_id":"s2","cwd":`+quote(h.root)+`,"hook_event_name":"UserPromptSubmit","prompt":"go"}`)
	}}
	if out := string(h.runner("PreToolUse", mine, client).Run().Stdout); refused(out) {
		t.Fatalf("a genuine retry was denied: %s", out)
	}
	if failure := waitForFailure(t, h.getenv("IRIS_TOKEN_FILE")); failure.Stage != "touch" || !strings.Contains(failure.Error, "key_reused") { // gitleaks:allow (a test token path, not a credential)
		t.Fatalf("the retry did not meet key_reused: %+v", failure)
	}
	if out := h.run("PreToolUse", writeCall(h.root, "s2", callID(2), "a.go")); !refused(out) || !strings.Contains(out, "is held by") {
		t.Fatalf("the first copy's claim is gone: %s", out)
	}
}

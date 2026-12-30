//go:build compat

package hook

import (
	"cmp"
	"context"
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

type replayHookEvent struct {
	name, client, event, cwd, payload, conversation string
	routes                                          []string
	wantRequests, wantCurrentRequests               int
}

func (e replayHookEvent) expectedRequests(label string) int {
	if label != "v0.1.15" {
		return cmp.Or(e.wantCurrentRequests, e.wantRequests)
	}
	return e.wantRequests
}

type replayHookResult struct {
	compattest.HookRun
	requests       []compatExchange
	stdout, stderr string
	expiries       *strings.Replacer
	exit           int
}

// TestCompatM2fV0115FullHookTraceReplay is the release gate for OFF hook parity.
// Both shipping entry points run against the same v0.1.15 process and SQLite
// database. End and forget reset the first player's sessions through the hub
// so that the second player can use the very same inputs and checkout.
func TestCompatM2fV0115FullHookTraceReplay(t *testing.T) {
	// A recognized Claude ancestor stops both versions' process walks and
	// permits every hook adapter to run. Both passes share this process tuple.
	parent, runHere := replayUnderHookParent(t, "claude")
	if !runHere {
		return
	}
	root := compatRepoRoot(t)
	old := compatBuildBinary(t, root, compatHistoricalRefs["v0.1.15"])
	current := compatBuildCurrentBinary(t)
	dbDir := t.TempDir()
	hub := startLiveCompatHubAt(t, old, dbDir)
	proxy := newCompatTrace(t, hub)
	direct := compatClient(compatHookEnv(t, hub), nil)
	db, err := sql.Open("sqlite", filepath.Join(dbDir, "iris.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := t.TempDir()
	git := exec.Command("git", "init", "-q", "--initial-branch=main", "--template=")
	git.Dir = repo
	git.Env = replayHookEnv(t.TempDir())
	if out, err := git.CombinedOutput(); err != nil {
		t.Fatalf("initialize replay checkout: %v\n%s", err, out)
	}
	outside := t.TempDir()

	var reviewedPeerOutputs, reviewedBranchEntries, reviewedMissingReceipts int
	t.Run("session_lifecycle", func(t *testing.T) {
		peers, branches, missing := replayHookTraces(t, old, current, hub, proxy, direct, db, parent, replayHookLifecycle(repo, outside), 18, 15, 17)
		reviewedPeerOutputs += peers
		reviewedBranchEntries += branches
		reviewedMissingReceipts += missing
	})
	t.Run("captured_fixtures", func(t *testing.T) {
		TestDecodeFixtures(t)
		peers, branches, missing := replayHookTraces(t, old, current, hub, proxy, direct, db, parent, replayHookFixtures(t, repo), 172, 120, 126)
		reviewedPeerOutputs += peers
		reviewedBranchEntries += branches
		reviewedMissingReceipts += missing
	})
	if reviewedPeerOutputs != 17 {
		t.Errorf("checked %d #482 peer outputs, want 17", reviewedPeerOutputs)
	}
	if reviewedBranchEntries != 30 {
		t.Errorf("checked %d #480 claim group branch entries, want 30", reviewedBranchEntries)
	}
	if reviewedMissingReceipts != 4 {
		t.Errorf("checked %d #1018 snapshots without a receipt, want 4", reviewedMissingReceipts)
	}
	t.Logf("Checked %d #482 peer outputs and %d #480 claim group branch entries.", reviewedPeerOutputs, reviewedBranchEntries)
}

func TestCompatM2fV0115ReplayCancellation(t *testing.T) {
	if _, runHere := replayUnderHookParent(t, "claude"); !runHere {
		return
	}
	old := compatBuildBinary(t, compatRepoRoot(t), compatHistoricalRefs["v0.1.15"])
	current := compatBuildCurrentBinary(t)
	dbDir := t.TempDir()
	hub := startLiveCompatHubAt(t, old, dbDir)
	direct := compatClient(compatHookEnv(t, hub), nil)
	db, err := sql.Open("sqlite", filepath.Join(dbDir, "iris.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })

	repo := gitRepo(t)
	event := replayHookEvent{
		name: "Cursor preToolUse", client: "cursor", event: "preToolUse", cwd: repo,
		payload: `{"session_id":"retry","conversation_id":"retry","cwd":` + quote(repo) + `,"tool_name":"Write","tool_use_id":"t1","tool_input":{"file_path":` + quote(filepath.Join(repo, "a.go")) + `}}`,
		routes:  []string{"/v1/sessions", "/v1/claims/touch/files"}, wantRequests: 2,
	}
	for _, tc := range []struct {
		label, bin string
		cancel     bool
	}{
		{"v0.1.15", old, true}, {"v0.1.15", old, false}, {"M2 OFF", current, true}, {"M2 OFF", current, false},
	} {
		t.Run(fmt.Sprintf("%s/cancel=%v", tc.label, tc.cancel), func(t *testing.T) {
			defer resetReplayHub(t, direct, db)
			var stalled atomic.Bool
			stall := func(req *http.Request) {
				if req.Method == http.MethodPost && req.URL.Path == "/v1/sessions" && stalled.CompareAndSwap(false, true) {
					// The backup can finish while this request waits for the client to cancel it.
					<-req.Context().Done()
				}
			}
			var beforeForward, afterRecord func(*http.Request)
			if tc.cancel {
				beforeForward = stall
			} else {
				// Withhold the first reply after the hub has already answered it.
				afterRecord = stall
			}
			proxy := newCompatTraceWithGates(t, hub, nil, beforeForward, afterRecord)
			results := replayHookPlayer(t, tc.label, tc.bin, hub, proxy, direct, db, []replayHookEvent{event})
			// The stalled pass registers twice and is discarded, and the next one registers once. A
			// busy computer can add more discarded passes.
			trace, faults := proxy.recorded()
			answered, canceled := 0, 0
			for i, req := range trace {
				if req.uri == "/v1/sessions" && req.status == http.StatusOK {
					answered++
				} else if req.uri == "/v1/sessions" && req.status == 0 && replayClientCanceled(faults[i]) {
					canceled++
				}
			}
			if tc.cancel && canceled == 0 || answered+canceled < 3 {
				t.Errorf("the hub answered %d registrations and the hook canceled %d of %+v", answered, canceled, trace)
			}
			if err := checkReplayCounts(tc.label, results, 1, event.wantRequests); err != nil {
				t.Fatal(err)
			}
			assertReplayRoutes(t, results[0].requests, event.routes)
		})
	}
}

// Re-exec the whole test under a client name so both Iris binaries get the
// same immediate parent for every invocation.
func replayUnderHookParent(t *testing.T, client string) (proc.Snapshot, bool) {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if strings.TrimSuffix(filepath.Base(exe), ".exe") == client {
		parent, ok := proc.Lookup(os.Getpid())
		name, recognized := proc.ClientNameOf(parent, nil)
		if !ok || !recognized || name != client || parent.StartMS <= 0 {
			t.Fatalf("expected a recognizable %s hook parent, got %+v", client, parent)
		}
		return parent, true
	}
	parent := compattest.NamedParentBinary(t, client)
	cmd := exec.CommandContext(t.Context(), parent, "-test.run=^"+t.Name()+"$")
	// TestMain sets a temporary home. Carry the original Go workspace into
	// the copy so its historical builds use the caller's module cache.
	cmd.Env = compatGoEnv()
	if testing.Verbose() {
		cmd.Args = append(cmd.Args, "-test.v")
	}
	out, err := cmd.CombinedOutput()
	if err != nil {
		t.Fatalf("replay under %s: %v\n%s", client, err, out)
	}
	if testing.Verbose() {
		t.Logf("replay under %s:\n%s", client, out)
	}
	return proc.Snapshot{}, false
}

// The Grok-ancestor veto first shipped in v0.1.16 (ebb1433). Exercise it
// separately so the full parity replay always runs every registering hook.
func TestCompatM2fReleasedGrokCrossLoad(t *testing.T) {
	parent, runHere := replayUnderHookParent(t, "grok")
	if !runHere {
		return
	}
	root := compatRepoRoot(t)
	legacy := compatBuildBinary(t, root, compatHistoricalRefs["v0.1.15"])
	released := compatBuildBinary(t, root, compatHistoricalRef{
		Name: "v0.1.16", Commit: "dd75ff5d05cb0dd3c93289e356268f8f91332405",
	})
	current := compatBuildCurrentBinary(t)
	hub := startLiveCompatHub(t, legacy)
	proxy := newCompatTrace(t, hub)
	repo := gitRepo(t)
	event := replayHookEvent{
		name: "Grok cross-loaded Claude SessionStart", client: "claude", event: "SessionStart", cwd: repo,
		payload: `{"session_id":"grok-cross-load","cwd":` + quote(repo) + `}`,
	}
	for _, tc := range []struct {
		label, bin string
		register   bool
	}{
		{"v0.1.15", legacy, true},
		{"v0.1.16", released, false},
		{"M2 OFF", current, false},
	} {
		t.Run(tc.label, func(t *testing.T) {
			compattest.InTime(t, func() string {
				config, offset := compatWakeConfig(t, hub, proxy.url, false), len(proxy.snapshot())
				result := runReplayHook(t, tc.bin, config, event)
				requests := proxy.settledSnapshot()[offset:]
				if result.exit != 0 || result.stderr != "" {
					t.Fatalf("exit=%d stderr=%q", result.exit, result.stderr)
				}
				if tc.register {
					handle := strings.Contains(result.stdout, "Iris handle:")
					if result.Late(!handle || len(requests) != 1) {
						return fmt.Sprintf("the hook ran for %v, printed %q and sent %+v", result.Took, result.stdout, requests)
					}
					assertReplayRegistrationParent(t, event.name, requests, parent)
					if !handle {
						t.Fatalf("expected the legacy registration handle, got %q", result.stdout)
					}
					return ""
				}
				// A late hook prints the same and sends nothing either, so this holds every time.
				if len(requests) != 0 || result.stdout != "{}\n" {
					t.Fatalf("expected Grok allow and zero hub requests, got %q and %+v", result.stdout, requests)
				}
				observations, err := ReadRecentObservations(filepath.Join(config, "hub.token"), 10)
				if err == nil && (len(observations) == 0 || result.Late(false)) {
					// The hook has 50 ms to write the observation, and then leaves it out (#599).
					return fmt.Sprintf("the hook ran for %v and logged %q", result.Took, result.Logged)
				}
				if err != nil || len(observations) != 1 || observations[0].Error != "cross-load: ran in a session of grok" {
					t.Fatalf("expected the Grok cross-load observation, got %+v: %v", observations, err)
				}
				return ""
			})
		})
	}
}

func replayHookLifecycle(repo, outside string) []replayHookEvent {
	claude := func(name, cwd, session, event, data string, routes ...string) replayHookEvent {
		return replayHookEvent{
			name: name, cwd: cwd, client: "claude", event: event, conversation: session,
			payload: fmt.Sprintf(`{"session_id":%q,"cwd":%s%s}`, session, quote(cwd), data),
			routes:  append([]string{}, routes...), wantRequests: len(routes),
		}
	}
	const (
		session = "/v1/sessions"
		shell   = "/v1/shell/reconcile"
		touch   = "/v1/claims/touch/files"
		end     = "/end"
		away    = "/v1/sessions/outside"
	)
	withCurrent := func(ev replayHookEvent, current int) replayHookEvent {
		ev.wantCurrentRequests = current
		return ev
	}
	return []replayHookEvent{
		claude("start", repo, "trace", "SessionStart", "", session),
		claude("prompt", repo, "trace", "UserPromptSubmit", `,"prompt":"hello"`, session),
		claude("subagent_start", repo, "trace", "SubagentStart", "", session),
		claude("pre_read", repo, "trace", "PreToolUse", `,"tool_name":"Read","tool_input":{"file_path":"a.go"}`),
		claude("pre_edit", repo, "trace", "PreToolUse", `,"tool_name":"Write","tool_use_id":"write-1","tool_input":{"file_path":"a.go","content":"replay"}`, session, touch),
		claude("post_edit", repo, "trace", "PostToolUse", `,"tool_name":"Write","tool_use_id":"write-1","tool_input":{"file_path":"a.go","content":"replay"}`),
		claude("pre_shell", repo, "trace", "PreToolUse", `,"tool_name":"Bash","tool_input":{"command":"git status"}`, shell),
		claude("post_shell", repo, "trace", "PostToolUse", `,"tool_name":"Bash","tool_input":{"command":"git status"}`, shell),
		claude("post_failure", repo, "trace", "PostToolUseFailure", `,"tool_name":"Write","tool_input":{"file_path":"a.go"}`),
		claude("subagent_stop", repo, "trace", "SubagentStop", ""),
		claude("stop", repo, "trace", "Stop", ""),
		claude("unknown_event", repo, "trace", "FutureEvent", ""),
		withCurrent(claude("end", repo, "trace", "SessionEnd", "", session, end), 3),
		// Forget removed generation 1, so the next registering hook may
		// start generation 2 by presenting the end floor in its request.
		claude("next_generation_edit", repo, "trace", "PreToolUse", `,"tool_name":"Write","tool_use_id":"write-2","tool_input":{"file_path":"a.go"}`, session, touch),
		claude("start_after_end", repo, "trace", "SessionStart", "", session),
		claude("outside_start", outside, "outside-trace", "SessionStart", "", away),
		claude("outside_edit", outside, "outside-trace", "PreToolUse", `,"tool_name":"Write","tool_input":{"file_path":"a.go"}`),
		withCurrent(claude("outside_end", outside, "outside-trace", "SessionEnd", "", away, end), 3),
	}
}

// The v0.1.15 fixture replay sends these requests. Other captures make no
// hub call. Keep an expectation for each event so equal empty traces fail.
var replayFixtureRequests = map[string]int{
	"claude/PreToolUse-write-repeat-1-2.1.346.json":      2,
	"claude/PreToolUse-write-repeat-2-2.1.346.json":      2,
	"claude/PreToolUse-write-repeat-3-2.1.346.json":      2,
	"claude/PreToolUse-write-repeat-1-2.1.357.json":      2,
	"claude/PreToolUse-write-repeat-2-2.1.357.json":      2,
	"claude/PreToolUse-write-repeat-3-2.1.357.json":      2,
	"claude/PreToolUse-write-repeat-1-2.1.358.json":      2,
	"claude/PreToolUse-write-repeat-2-2.1.358.json":      2,
	"claude/PreToolUse-write-repeat-3-2.1.358.json":      2,
	"codex/PreToolUse-apply_patch-repeat-1-0.177.3.json": 2,
	"codex/PreToolUse-apply_patch-repeat-2-0.177.3.json": 2,
	"codex/PreToolUse-apply_patch-shell-1-0.177.3.json":  2,
	"codex/PreToolUse-apply_patch-shell-2-0.177.3.json":  2,
	"codex/PreToolUse-apply_patch-repeat-3-0.177.3.json": 2,
	"codex/PreToolUse-apply_patch-repeat-1-0.180.0.json": 2,
	"codex/PreToolUse-apply_patch-repeat-2-0.180.0.json": 2,
	"codex/PreToolUse-apply_patch-repeat-3-0.180.0.json": 2,
	"codex/PreToolUse-apply_patch-shell-1-0.180.0.json":  2,
	"codex/PreToolUse-apply_patch-shell-2-0.180.0.json":  2,
	"codex/PreToolUse-bash-patch-1-0.180.0.json":         1,
	"codex/PreToolUse-bash-patch-2-0.180.0.json":         1,

	// The same command, which changes a file and then fails (#1011).
	"antigravity/post_tool_use_command_failed_1.6.4.json": 1,
	"claude/PostToolUseFailure-bash-2.1.358.json":         1,
	"codex/PostToolUse-bash-failed-0.180.0.json":          1,

	"antigravity/post_tool_use_wake.json":              1,
	"antigravity/pre_invocation.json":                  1,
	"antigravity/pre_tool_use.json":                    2,
	"antigravity/pre_tool_use_command.json":            1,
	"antigravity/session_start.json":                   1,
	"claude/PostToolUse-bash.json":                     1,
	"claude/PostToolUse-monitor.json":                  1,
	"claude/PostToolUse-powershell.json":               1,
	"claude/PreToolUse-bash.json":                      1,
	"claude/PreToolUse-monitor.json":                   1,
	"claude/PreToolUse-powershell.json":                1,
	"claude/PreToolUse-write.json":                     2,
	"claude/SessionEnd.json":                           2,
	"claude/SessionStart.json":                         1,
	"claude/SubagentStart.json":                        1,
	"claude/UserPromptSubmit.json":                     1,
	"codex/PostToolUse-bash.json":                      1,
	"codex/PostToolUse-node_repl_js.json":              1,
	"codex/PreToolUse-apply_patch.json":                2,
	"codex/PreToolUse-bash.json":                       1,
	"codex/PreToolUse-node_repl_js.json":               1,
	"codex/SessionEnd.json":                            2,
	"codex/SessionStart-resume.json":                   1,
	"codex/SessionStart.json":                          1,
	"codex/SubagentStart.json":                         1,
	"codex/UserPromptSubmit-queued.json":               1,
	"codex/UserPromptSubmit.json":                      1,
	"copilot/postToolUse-bash.json":                    1,
	"copilot/preToolUse-apply_patch.json":              2,
	"copilot/preToolUse-bash.json":                     1,
	"copilot/sessionEnd.json":                          2,
	"copilot/sessionStart.json":                        1,
	"copilot/userPromptSubmitted.json":                 1,
	"cursor/afterShellExecution.json":                  1,
	"cursor/beforeShellExecution.json":                 1,
	"cursor/claude-plugin-SessionEnd.json":             2,
	"cursor/claude-plugin-SessionStart.json":           1,
	"cursor/claude-settings-PostToolUse-windows.json":  0,
	"cursor/claude-settings-PreToolUse-windows.json":   2,
	"cursor/claude-settings-SessionEnd-windows.json":   2,
	"cursor/claude-settings-SessionStart-windows.json": 1,
	"cursor/preToolUse-windows.json":                   2,
	"cursor/preToolUse.json":                           2,
	"cursor/sessionEnd.json":                           2,
	"cursor/sessionStart.json":                         1,
	"grok/PostToolUse-shell.json":                      1,
	"grok/PreToolUse-shell.json":                       1,
	"grok/PreToolUse.json":                             2,
	"grok/SessionEnd-subagent.json":                    2,
	"grok/SessionEnd.json":                             2,
	"grok/SessionStart.json":                           1,
	"grok/SubagentStart.json":                          1,
	"kimi/posttooluse.json":                            1,
	"kimi/pre_tool_use_bash.json":                      1,
	"kimi/pre_tool_use_write_denied.json":              2,
	"kimi/sessionstart.json":                           1,
	"kimi/sessionstart_clear.json":                     1,
	"kimi/userpromptsubmit.json":                       1,
	"kimi/userpromptsubmit_hookcheck.json":             1,
	"kimi/userpromptsubmit_print.json":                 1,
	"kimi/userpromptsubmit_tui.json":                   1,
}

func replayHookFixtures(t *testing.T, repo string) []replayHookEvent {
	t.Helper()
	// Put starts before tools and ends so captures from the same conversation
	// exercise remembered generations. The captures span unrelated sessions.
	var events []replayHookEvent
	order := []Kind{KindSessionStart, KindSubagentStart, KindPrompt, KindPreInvocation,
		KindPreTool, KindPostTool, KindPostToolFailure, KindPostInvocation,
		KindSubagentStop, KindStop, KindSessionEnd}
	for _, name := range slices.Sorted(maps.Keys(fixtureWant)) {
		// These captures arrived on the new base in #492, after the reviewed
		// 134-capture replay. TestDecodeFixtures still checks both captures.
		if name == "grok/Stop-interactive.json" || name == "grok/Stop-print.json" {
			continue
		}
		client, file, _ := strings.Cut(name, "/")
		// Antigravity's 1.6.5 subagent captures exercise the new parent mapping.
		// The v0.1.15 hook treats those children as roots. The current decoder
		// and TestAntigravitySubagentCapturedFixtures cover these captures.
		if client == "antigravity" && strings.HasSuffix(file, "_1.6.5.json") {
			continue
		}
		data, err := os.ReadFile(filepath.Join("testdata", client, file))
		if err != nil {
			t.Fatal(err)
		}
		// Point the capture at a real isolated checkout. Replace the JSON-escaped
		// prefix in memory so Windows paths and nested file paths are replayable
		// without changing the payloads checked into testdata.
		payload := string(data)
		if cwd := fixtureWant[name].cwd; cwd != "" {
			from, to := quote(cwd), quote(repo)
			payload = strings.ReplaceAll(payload, from[1:len(from)-1], to[1:len(to)-1])
		}
		events = append(events, replayHookEvent{
			name: name, client: client, event: argvEvent(client, file), cwd: repo, payload: payload,
			conversation: fixtureWant[name].session, wantRequests: replayFixtureRequests[name],
			wantCurrentRequests: replay036CurrentFixtureRequests[name],
		})
	}
	slices.SortStableFunc(events, func(a, b replayHookEvent) int {
		return slices.Index(order, fixtureWant[a.name].kind) - slices.Index(order, fixtureWant[b.name].kind)
	})
	return events
}

// Under ADR 036 decision 5, SessionEnd calls POST /v1/sessions/end first. Against v0.1.15 that
// route answers 404 unknown API route, after which positive-proof ends fall back to legacy
// register-then-end (3 requests) while proofless ends skip phantom allocation (1 request).
var replay036CurrentFixtureRequests = map[string]int{
	"claude/SessionEnd.json":                         3,
	"codex/SessionEnd.json":                          3,
	"copilot/sessionEnd.json":                        3,
	"cursor/claude-plugin-SessionEnd.json":           3,
	"cursor/claude-settings-SessionEnd-windows.json": 3,
	"cursor/sessionEnd.json":                         3,
	"grok/SessionEnd-subagent.json":                  1,
	"grok/SessionEnd.json":                           3,
}

func expectReplay036SessionEnd(t *testing.T, event replayHookEvent, before []compatExchange) []compatExchange {
	t.Helper()
	if len(before) != 2 || !strings.HasPrefix(before[1].uri, "/v1/executions/") || !strings.HasSuffix(before[1].uri, "/end") {
		return before
	}
	var reg hubclient.SessionRequest
	if err := json.Unmarshal([]byte(before[0].body), &reg); err != nil {
		t.Fatalf("%s: decode legacy SessionEnd registration: %v", event.name, err)
	}
	rawEnd, err := json.Marshal(hubclient.SessionEndRequest{
		Client: reg.Client, Host: reg.Host, SessionID: reg.SessionID, Generation: reg.Generation,
	})
	if err != nil {
		t.Fatal(err)
	}
	atomicEnd := compatExchange{
		method: http.MethodPost,
		uri:    "/v1/sessions/end",
		status: http.StatusNotFound,
		body:   string(rawEnd),
	}
	if reg.Generation <= 0 {
		return []compatExchange{atomicEnd}
	}
	return append([]compatExchange{atomicEnd}, before...)
}

// Under ADR 036 decision 6, SingleSession comes solely from proc.SingleSession(anc, client).
// This replay runs every hook under a synthetic "claude" parent process, so v0.1.15's former
// per-client override ("single_session":true for antigravity, kimi and cursor) becomes false.
func expectReplay036SingleSession(t *testing.T, event replayHookEvent, req compatExchange) string {
	t.Helper()
	switch event.client {
	case "antigravity", "kimi", "cursor":
	default:
		return req.body
	}
	switch req.uri {
	case "/v1/sessions", "/v1/sessions/outside", "/v1/shell/reconcile":
	default:
		return req.body
	}
	const oldFlag = `"single_session":true`
	if strings.Count(req.body, oldFlag) != 1 {
		t.Fatalf("%s: expected one %s in v0.1.15 %s body, got %s", event.name, oldFlag, req.uri, req.body)
	}
	return strings.Replace(req.body, oldFlag, `"single_session":false`, 1)
}

// These post-shell captures have no pre-shell capture from the same call in the replay. The
// other post-shell captures still send kind "after" and their requests stay byte-identical.
var replay1018MissingReceipts = map[string]struct{}{
	"antigravity/post_tool_use_command_failed_1.6.4.json": {},
	"antigravity/post_tool_use_wake.json":                 {},
	"claude/PostToolUseFailure-bash-2.1.358.json":         {},
	"codex/PostToolUse-bash-failed-0.180.0.json":          {},
}

func expectReplay1018Baseline(t *testing.T, event replayHookEvent, req compatExchange) string {
	t.Helper()
	const after = `"kind":"after"`
	if req.method != http.MethodPost || req.uri != "/v1/shell/reconcile" || strings.Count(req.body, after) != 1 {
		t.Fatalf("%s: expected one historical after snapshot, got %+v", event.name, req)
	}
	return strings.Replace(req.body, after, `"kind":"before"`, 1)
}

func replayHookTraces(t *testing.T, old, current string, hub *liveCompatHub, proxy *compatTrace, direct *hubclient.Client, db *sql.DB, parent proc.Snapshot, events []replayHookEvent, wantEvents, wantLegacyRequests, wantCurrentRequests int) (reviewedPeerOutputs, reviewedBranchEntries, reviewedMissingReceipts int) {
	t.Helper()
	legacy := replayHookPlayer(t, "v0.1.15", old, hub, proxy, direct, db, events)
	legacyIDs := resetReplayHub(t, direct, db)
	off := replayHookPlayer(t, "M2 OFF", current, hub, proxy, direct, db, events)
	offIDs := resetReplayHub(t, direct, db)
	// Keep checking stdout when a request differs so every reviewed peer output
	// is exercised independently of wire parity.
	requestIndex := 0
	for i, event := range events {
		before, after := legacy[i].requests, off[i].requests
		expected := expectReplay036SessionEnd(t, event, before)
		count := min(len(expected), len(after))
		_, reviewedBranch := replay480BranchEntries[event.name]
		_, missingReceipt := replay1018MissingReceipts[event.name]
		for j := range count {
			want, got := expected[j], after[j]
			want.body = expectReplay036SingleSession(t, event, want)
			want.body = expectReplayRetryKey(t, event, want)
			branchEntry := reviewedBranch && j == 1
			if branchEntry {
				want.body = expectReplay480Branch(t, event.name, want)
			}
			if missingReceipt {
				want.body = expectReplay1018Baseline(t, event, want)
			}
			want.uri, want.body = legacyIDs.Replace(want.uri), legacyIDs.Replace(want.body)
			got.uri, got.body = offIDs.Replace(got.uri), offIDs.Replace(got.body)
			if want != got {
				t.Errorf("diverging request #%d at %s (request %d)\nv0.1.15 (expected OFF wire): %+v\nM2 OFF: %+v",
					requestIndex+j+1, event.name, j+1, want, got)
			} else {
				if branchEntry {
					reviewedBranchEntries++
				}
				if missingReceipt {
					reviewedMissingReceipts++
				}
			}
		}
		if len(expected) != len(after) {
			t.Errorf("diverging request #%d at %s (request %d)\nexpected remaining: %+v\nM2 OFF remaining: %+v",
				requestIndex+count+1, event.name, count+1, expected[count:], after[count:])
		}
		requestIndex += len(before)
		if event.name == "start" || event.name == "antigravity/session_start.json" {
			for _, trace := range [][]compatExchange{before, after} {
				assertReplayRegistrationParent(t, event.name, trace, parent)
			}
		}
		if len(before) != event.wantRequests || len(after) != event.expectedRequests("M2 OFF") {
			t.Errorf("%s recorded %d v0.1.15 (want %d) and %d M2 OFF (want %d) requests",
				event.name, len(before), event.wantRequests, len(after), event.expectedRequests("M2 OFF"))
		}
	}
	if err := checkReplayCounts("v0.1.15", legacy, wantEvents, wantLegacyRequests); err != nil {
		t.Error(err)
	}
	if err := checkReplayCounts("M2 OFF", off, wantEvents, wantCurrentRequests); err != nil {
		t.Error(err)
	}
	var m2Differences []string
	for i, event := range events {
		t.Run(event.name, func(t *testing.T) {
			before, after := legacy[i], off[i]
			wantStdout := before.stdout
			if _, ok := replay482PeerOutputs[event.name]; ok {
				wantStdout = expectReplay482Peers(t, event.client, wantStdout)
				reviewedPeerOutputs++
			}
			if tool, ok := replayV0115UnknownTools[event.name]; ok {
				// Keep the exact old warning and its exact removal observable. The
				// built-in classifications landed independently of succession.
				if before.stderr != "iris: unknown tool "+tool+"\n" || after.stderr != "" || len(before.requests) != 0 || len(after.requests) != 0 {
					t.Fatalf("classifying %q changed more than its unknown-tool warning: legacy stderr=%q, OFF stderr=%q, requests=%+v",
						tool, before.stderr, after.stderr, before.requests)
				}
				t.Logf("Built-in recognition removed the v0.1.15 stderr warning for %s.", tool)
				before.stderr = ""
			}
			wantStdout = replayHookText(before, legacyIDs, wantStdout)
			if event.name == "start_after_end" {
				wantStdout = expectReplay487ClaimExpiry(t, wantStdout)
			}
			wantStderr := replayHookText(before, legacyIDs, before.stderr)
			gotStdout := replayHookText(after, offIDs, after.stdout)
			gotStderr := replayHookText(after, offIDs, after.stderr)
			if before.exit != after.exit || wantStdout != gotStdout || wantStderr != gotStderr {
				m2Differences = append(m2Differences, event.name)
				t.Errorf("different hook output for %s\nExpected OFF: exit=%d stdout=%q stderr=%q\nM2 OFF: exit=%d stdout=%q stderr=%q",
					event.name, before.exit, wantStdout, wantStderr, after.exit, gotStdout, gotStderr)
			}
			if event.routes != nil {
				assertReplayRoutes(t, before.requests, event.routes)
			}
		})
	}
	if len(m2Differences) != 0 {
		t.Errorf("unlisted M2 OFF output differences: %v", m2Differences)
	}
	t.Logf("Replayed %d hook events and %d requests from each client binary.", len(events), requestIndex)
	return reviewedPeerOutputs, reviewedBranchEntries, reviewedMissingReceipts
}

// The reviewed v0.1.18 branch metadata change (#480, af44780) applies to
// the second request of each of these events, a touch with one claim group.
var replay480BranchEntries = map[string]struct{}{
	"claude/PreToolUse-write-repeat-1-2.1.346.json":      {},
	"claude/PreToolUse-write-repeat-2-2.1.346.json":      {},
	"claude/PreToolUse-write-repeat-3-2.1.346.json":      {},
	"claude/PreToolUse-write-repeat-1-2.1.357.json":      {},
	"claude/PreToolUse-write-repeat-2-2.1.357.json":      {},
	"claude/PreToolUse-write-repeat-3-2.1.357.json":      {},
	"claude/PreToolUse-write-repeat-1-2.1.358.json":      {},
	"claude/PreToolUse-write-repeat-2-2.1.358.json":      {},
	"claude/PreToolUse-write-repeat-3-2.1.358.json":      {},
	"codex/PreToolUse-apply_patch-repeat-1-0.177.3.json": {},
	"codex/PreToolUse-apply_patch-repeat-2-0.177.3.json": {},
	"codex/PreToolUse-apply_patch-shell-1-0.177.3.json":  {},
	"codex/PreToolUse-apply_patch-shell-2-0.177.3.json":  {},
	"codex/PreToolUse-apply_patch-repeat-3-0.177.3.json": {},
	"codex/PreToolUse-apply_patch-repeat-1-0.180.0.json": {},
	"codex/PreToolUse-apply_patch-repeat-2-0.180.0.json": {},
	"codex/PreToolUse-apply_patch-repeat-3-0.180.0.json": {},
	"codex/PreToolUse-apply_patch-shell-1-0.180.0.json":  {},
	"codex/PreToolUse-apply_patch-shell-2-0.180.0.json":  {},

	"pre_edit":                                       {},
	"next_generation_edit":                           {},
	"antigravity/pre_tool_use.json":                  {},
	"claude/PreToolUse-write.json":                   {},
	"codex/PreToolUse-apply_patch.json":              {},
	"copilot/preToolUse-apply_patch.json":            {},
	"cursor/claude-settings-PreToolUse-windows.json": {},
	"cursor/preToolUse-windows.json":                 {},
	"cursor/preToolUse.json":                         {},
	"grok/PreToolUse.json":                           {},
	"kimi/pre_tool_use_write_denied.json":            {},
}

// Add the approved field to the expected bytes. Comparing the complete
// exchange also requires HTTP 200 on the same route from the same hub.
func expectReplay480Branch(t *testing.T, event string, req compatExchange) string {
	t.Helper()
	if req.method != http.MethodPost || req.uri != "/v1/claims/touch/files" || req.status != http.StatusOK {
		t.Fatalf("%s: #480 requires a legacy grouped touch with HTTP 200, got %+v", event, req)
	}
	const paths = `,"paths":`
	prefix, suffix, found := strings.Cut(req.body, paths)
	if !found || strings.Contains(suffix, paths) || strings.Contains(req.body, `"branch":`) {
		t.Fatalf("%s: #480 requires one legacy claim group without a branch, got %s", event, req.body)
	}
	return prefix + `,"branch":"main"` + paths + suffix
}

// The reviewed v0.1.18 peer display change (#482, 06a1023) applies only to
// these SessionStart and SubagentStart context outputs in the replay. The
// Windows Cursor settings capture exercises the same change as the original 16.
var replay482PeerOutputs = map[string]struct{}{
	"start":                                            {},
	"subagent_start":                                   {},
	"start_after_end":                                  {},
	"outside_start":                                    {},
	"antigravity/session_start.json":                   {},
	"claude/SessionStart.json":                         {},
	"claude/SubagentStart.json":                        {},
	"codex/SessionStart-resume.json":                   {},
	"codex/SessionStart.json":                          {},
	"codex/SubagentStart.json":                         {},
	"copilot/sessionStart.json":                        {},
	"cursor/claude-plugin-SessionStart.json":           {},
	"cursor/claude-settings-SessionStart-windows.json": {},
	"cursor/sessionStart.json":                         {},
	"grok/SessionStart.json":                           {},
	"kimi/sessionstart.json":                           {},
	"kimi/sessionstart_clear.json":                     {},
}

// Derive the exact OFF stdout from the live v0.1.15 stdout. In these fixtures
// every listed peer is active and the list fits. #482 removes the active row
// already named by the handle, keeps the remaining rows in their original
// order, and says "Peers: none active." if that leaves the list empty.
func expectReplay482Peers(t *testing.T, client, stdout string) string {
	t.Helper()
	newline := `\n`
	if client == "kimi" {
		newline = "\n"
	}
	prefix, section, hasPeers := strings.Cut(stdout, newline+"Peers:"+newline)
	rows, claims, hasClaims := strings.Cut(section, newline+"Claims:")
	_, handle, hasHandle := strings.Cut(prefix, "Iris handle: ")
	handle, _, _ = strings.Cut(handle, newline)
	_, name, hasName := strings.Cut(handle, " (")
	name, hasEnd := strings.CutSuffix(name, ").")
	if !hasPeers || !hasClaims || !hasHandle || !hasName || !hasEnd || name == "" {
		t.Fatalf("#482 fixture needs a handle and a complete legacy peer section: %q", stdout)
	}

	var peers []string
	selfRows := 0
	for row := range strings.SplitSeq(rows, newline) {
		label, details, ok := strings.Cut(row, " (")
		if !ok || !strings.HasPrefix(label, "- ") || !strings.Contains(details, ", active, branch ") || !strings.HasSuffix(details, ")") {
			t.Fatalf("#482 fixture needs an untruncated list of active peers, got row %q", row)
		}
		if label == "- "+name {
			selfRows++
			continue
		}
		peers = append(peers, row)
	}
	if selfRows != 1 {
		t.Fatalf("#482 fixture needs one active row for %q, got %d", name, selfRows)
	}

	peerText := "Peers: none active."
	if len(peers) > 0 {
		peerText = "Peers:" + newline + strings.Join(peers, newline)
	}
	return prefix + newline + peerText + newline + "Claims:" + claims
}

const (
	replay487ExpiryPrefix = ". The claim expires at "
	replay487ExpirySuffix = ` and may end sooner if the holder stops renewing.\n`
)

// The reviewed claim wording change (#487, 4955031) applies to the automatic
// claim shown in start_after_end. Compare the rest of the output byte for byte.
func expectReplay487ClaimExpiry(t *testing.T, stdout string) string {
	t.Helper()
	const old = `(auto) until <claim expiry>\n`
	const updated = "(auto)" + replay487ExpiryPrefix + "<claim expiry>" + replay487ExpirySuffix
	if strings.Count(stdout, old) != 1 {
		t.Fatalf("#487 fixture needs one legacy automatic claim with a hub expiry: %q", stdout)
	}
	return strings.Replace(stdout, old, updated, 1)
}

func assertReplayRegistrationParent(t *testing.T, event string, trace []compatExchange, parent proc.Snapshot) {
	t.Helper()
	if len(trace) != 1 || trace[0].method != http.MethodPost || trace[0].uri != "/v1/sessions" || trace[0].status != http.StatusOK {
		t.Fatalf("%s should register once: %+v", event, trace)
	}
	var req hubclient.SessionRequest
	if err := json.Unmarshal([]byte(trace[0].body), &req); err != nil || req.ClientPID != parent.PID || req.ClientPIDStartMS != parent.StartMS {
		t.Fatalf("%s recorded process (%d, %d), want parent (%d, %d): %v", event, req.ClientPID, req.ClientPIDStartMS, parent.PID, parent.StartMS, err)
	}
}

func checkReplayCounts(client string, results []replayHookResult, wantEvents, wantRequests int) error {
	requests := 0
	for _, result := range results {
		requests += len(result.requests)
	}
	if len(results) != wantEvents || requests != wantRequests {
		return fmt.Errorf("%s recorded %d invocations and %d requests, want %d and %d", client, len(results), requests, wantEvents, wantRequests)
	}
	return nil
}

// Only captures identified in the independent built-in classification changes may differ in
// stderr. Each entry checks the exact legacy warning and its removal.
var replayV0115UnknownTools = map[string]string{
	"claude/PreToolUse-askuserquestion-2.1.339.json":          "AskUserQuestion",
	"codex/PreToolUse-request_user_input_async-0.174.0.json":  "request_user_input_async",
	"codex/PostToolUse-request_user_input_async-0.174.0.json": "request_user_input_async",

	"antigravity/pre_tool_use_call_mcp_tool.json":                "call_mcp_tool",
	"antigravity/post_tool_use_call_mcp_tool.json":               "call_mcp_tool",
	"antigravity/pre_tool_use_mcp_iris_wait_for_attention.json":  "mcp_iris_wait_for_attention",
	"antigravity/post_tool_use_mcp_iris_wait_for_attention.json": "mcp_iris_wait_for_attention",
	"antigravity/pre_tool_use_read_file.json":                    "read_file",
	"antigravity/post_tool_use_read_file.json":                   "read_file",
	"antigravity/pre_tool_use_schedule.json":                     "schedule",
	"antigravity/post_tool_use_schedule.json":                    "schedule",
	"antigravity/pre_tool_use_search_web.json":                   "search_web",
	"antigravity/post_tool_use_search_web.json":                  "search_web",
	"antigravity/pre_tool_use_update_steps.json":                 "update_steps",
	"antigravity/post_tool_use_update_steps.json":                "update_steps",
	"antigravity/pre_tool_use_update_steps_done.json":            "update_steps",
	"antigravity/post_tool_use_update_steps_done.json":           "update_steps",
	"grok/PreToolUse-iris__send.json":                            "iris__send",
	"grok/PostToolUse-iris__send.json":                           "iris__send",
	"grok/PreToolUse-list_dir.json":                              "list_dir",
	"grok/PostToolUse-list_dir.json":                             "list_dir",
	"grok/PreToolUse-read_file.json":                             "read_file",
	"grok/PostToolUse-read_file.json":                            "read_file",
	"grok/PreToolUse-search_tool.json":                           "search_tool",
	"grok/PostToolUse-search_tool.json":                          "search_tool",
	"kimi/pre_tool_use_fetchurl.json":                            "FetchURL",
	"kimi/posttooluse_fetchurl.json":                             "FetchURL",
	"kimi/pre_tool_use_todolist_done.json":                       "TodoList",
	"kimi/posttooluse_todolist_done.json":                        "TodoList",
	"kimi/pre_tool_use_todolist_fetching.json":                   "TodoList",
	"kimi/posttooluse_todolist_fetching.json":                    "TodoList",
	"kimi/pre_tool_use_todolist_reading.json":                    "TodoList",
	"kimi/posttooluse_todolist_reading.json":                     "TodoList",
}

func assertReplayRoutes(t *testing.T, requests []compatExchange, routes []string) {
	t.Helper()
	if len(requests) != len(routes) {
		t.Fatalf("baseline requests = %+v, want %v", requests, routes)
	}
	for i, want := range routes {
		got := requests[i]
		if want == "/end" && strings.HasPrefix(got.uri, "/v1/executions/") && strings.HasSuffix(got.uri, "/end") {
			got.uri = "/end"
		}
		if got.uri != want || got.method != http.MethodPost || got.status != http.StatusOK {
			t.Fatalf("baseline request #%d = %+v, want POST %s 200", i+1, got, want)
		}
	}
}

// replayHookPlayer returns the first pass of one binary in which no hook was late. Such passes can be
// compared request for request. Both binaries follow the same rule, because either can be late.
func replayHookPlayer(t *testing.T, label, bin string, hub *liveCompatHub, proxy *compatTrace, direct *hubclient.Client, db *sql.DB, events []replayHookEvent) []replayHookResult {
	t.Helper()
	var results []replayHookResult
	compattest.InTime(t, func() (late string) {
		// The hub can go on with a request after its hook has ended, so remove what a discarded pass
		// left only now, after the pause.
		resetReplayHub(t, direct, db)
		if results, late = replayHookBinary(t, label, bin, hub, proxy, db, events); late != "" {
			late = label + ": " + late
		}
		return late
	})
	return results
}

// replayHookBinary stops at a late hook and describes it, because what follows depends on it.
func replayHookBinary(t *testing.T, label, bin string, hub *liveCompatHub, proxy *compatTrace, db *sql.DB, events []replayHookEvent) (results []replayHookResult, late string) {
	t.Helper()
	config := compatWakeConfig(t, hub, proxy.url, false)
	offset := len(proxy.snapshot())
	for _, event := range events {
		wantReqs := event.expectedRequests(label)
		result := runReplayHook(t, bin, config, event)
		trace := proxy.settledSnapshot()
		result.requests = trace[offset:]
		canceled := proxy.clientCanceled(offset)
		offset = len(trace)
		wrong := canceled || len(result.requests) != wantReqs
		run := fmt.Sprintf("the hook for %s ran for %v, sent %d of %d requests (canceled one: %v) and logged %q",
			event.name, result.Took, len(result.requests), wantReqs, canceled, result.Logged)
		if result.Late(wrong) {
			return nil, run
		}
		if wrong {
			t.Error(run)
		}
		if event.name == "start_after_end" {
			if strings.Contains(result.stdout, "<claim expiry>") {
				t.Fatalf("#487 fixture must print a hub expiry timestamp: %q", result.stdout)
			}
			if strings.Contains(result.stdout, replay487ExpiryPrefix) {
				expiries := replayClaimExpiries(t, db, "(auto)"+replay487ExpiryPrefix, replay487ExpirySuffix)
				result.stdout = expiries.Replace(result.stdout)
			}
		}
		if strings.Contains(result.stdout, " until ") || strings.Contains(result.stderr, " until ") {
			result.expiries = replayClaimExpiries(t, db, " until ", "")
		}
		results = append(results, result)
	}
	return results, ""
}

func replayClientCanceled(err error) bool {
	return err != nil && (errors.Is(err, context.Canceled) || strings.Contains(err.Error(), "context canceled"))
}

func runReplayHook(t *testing.T, bin, config string, event replayHookEvent) replayHookResult {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), bin, "hook", "--client", event.client, "--event", event.event)
	cmd.Dir, cmd.Env, cmd.Stdin = event.cwd, replayHookEnv(config), strings.NewReader(event.payload)
	var stdout, stderr strings.Builder
	cmd.Stdout, cmd.Stderr = &stdout, &stderr
	exit := 0
	run, err := compattest.RunHook(cmd, filepath.Join(config, "hub.token"))
	if err != nil {
		var status *exec.ExitError
		if !errors.As(err, &status) {
			t.Fatalf("run %s hook %s: %v", bin, event.name, err)
		}
		exit = status.ExitCode()
	}
	return replayHookResult{HookRun: run, stdout: stdout.String(), stderr: stderr.String(), exit: exit}
}

func replayHookText(result replayHookResult, ids *strings.Replacer, output string) string {
	output = ids.Replace(output)
	if result.expiries != nil {
		output = result.expiries.Replace(output)
	}
	return output
}

// Compare the claim path, holder and policy verbatim. Absolute expiry times
// can differ across the two passes, and each displayed value must come from
// a claim the same live hub actually created in that pass.
func replayClaimExpiries(t *testing.T, db *sql.DB, prefix, suffix string) *strings.Replacer {
	t.Helper()
	rows, err := db.QueryContext(t.Context(), "SELECT DISTINCT expires_ms FROM Claim WHERE expires_ms IS NOT NULL")
	if err != nil {
		t.Fatal(err)
	}
	defer rows.Close()
	var expiries []string
	for rows.Next() {
		var ms int64
		if err := rows.Scan(&ms); err != nil {
			t.Fatal(err)
		}
		expiries = append(expiries, prefix+time.UnixMilli(ms).UTC().Format(time.RFC3339Nano)+suffix, prefix+"<claim expiry>"+suffix)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	return strings.NewReplacer(expiries...)
}

func replayHookEnv(config string) []string {
	var env []string
	for _, pair := range os.Environ() {
		key, _, _ := strings.Cut(pair, "=")
		switch key {
		case "HOME", "USERPROFILE", "APPDATA", "LOCALAPPDATA", "XDG_CONFIG_HOME":
			continue
		}
		clientVars := []string{"IRIS_", "GIT_", "CLAUDE_", "CODEX_", "COPILOT_", "CURSOR_", "ANTIGRAVITY_", "GROK_", "KIMI_"}
		if !slices.ContainsFunc(clientVars, func(prefix string) bool { return strings.HasPrefix(key, prefix) }) {
			env = append(env, pair)
		}
	}
	return append(env, "IRIS_TOKEN_FILE="+filepath.Join(config, "hub.token"),
		"HOME="+config, "USERPROFILE="+config, "APPDATA="+config, "LOCALAPPDATA="+config, "XDG_CONFIG_HOME="+config,
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1")
}

func resetReplayHub(t *testing.T, hub *hubclient.Client, db *sql.DB) *strings.Replacer {
	t.Helper()
	rows, err := db.Query("SELECT id, repository_id, client, session_id, generation, state FROM Execution ORDER BY id")
	if err != nil {
		t.Fatal(err)
	}
	type execution struct {
		id, repo, client, session, state string
		gen                              int
	}
	var executions []execution
	for rows.Next() {
		var row execution
		if err := rows.Scan(&row.id, &row.repo, &row.client, &row.session, &row.gen, &row.state); err != nil {
			_ = rows.Close()
			t.Fatal(err)
		}
		executions = append(executions, row)
	}
	if err := rows.Err(); err != nil {
		t.Fatal(err)
	}
	if err := rows.Close(); err != nil {
		t.Fatal(err)
	}

	var ids []string
	repos := map[string]bool{}
	for _, e := range executions {
		ids = append(ids, e.id, fmt.Sprintf("<execution:%s/%s/%d>", e.client, e.session, e.gen))
		if e.state == "active" {
			if err := hub.EndExecution(t.Context(), e.id, e.gen); err != nil {
				t.Fatalf("end replay execution %s: %v", e.id, err)
			}
		}
		repos[e.repo] = true
	}
	for repo := range repos {
		if err := hub.Do(t.Context(), http.MethodPost, "/v1/admin/forget", map[string]string{"repository_id": repo}, nil); err != nil {
			t.Fatalf("forget replay repository %s: %v", repo, err)
		}
	}
	return strings.NewReplacer(ids...)
}

// The reviewed pre-M2 change 62564a0 namespaced claim retry keys. The
// historical key still comes from the live trace. Check its one prescribed
// translation rather than hiding the field or allowing any wire change.
func expectReplayRetryKey(t *testing.T, event replayHookEvent, req compatExchange) string {
	t.Helper()
	if req.uri != "/v1/claims/touch" && req.uri != "/v1/claims/touch/files" {
		return req.body
	}
	var body struct {
		ToolCallID string `json:"tool_call_id"`
	}
	if err := json.Unmarshal([]byte(req.body), &body); err != nil || body.ToolCallID == "" {
		t.Fatalf("v0.1.15 claim trace has no valid retry key: %q, %v", req.body, err)
	}
	if event.conversation == "" {
		t.Fatal("claim fixture does not identify a conversation")
	}
	input := "iris.hook.claim-retry.v1\x00"
	for _, part := range []string{event.client, event.conversation, body.ToolCallID} {
		input += fmt.Sprintf("%d:%s", len(part), part)
	}
	namespaced := fmt.Sprintf("%x", sha256.Sum256([]byte(input)))
	return strings.Replace(req.body, `"tool_call_id":`+quote(body.ToolCallID), `"tool_call_id":`+quote(namespaced), 1)
}

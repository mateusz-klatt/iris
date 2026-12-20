package store

import (
	"database/sql"
	"errors"
	"testing"
	"time"
)

// A recovering MCP fallback may hand its unacknowledged mail over to a live same-process
// Execution and end immediately without resuming, while plain end, mismatched or recovering
// destinations, non-fallback rows, and expired recovery windows are still refused (#776).
func TestRecoveringMCPFallbackHandsOverToLiveSameProcessTarget(t *testing.T) {
	s, clock, file := testStore(t)
	sender, _ := session(t, s, 9)
	base := Request{
		Client: "claude", Host: "host", Cwd: "/repo/w", Worktree: "/repo/w",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
		ClientPID: 4242, ClientPIDStartMS: 77,
	}
	fallbackReq := base
	fallbackReq.SessionID, fallbackReq.Source, fallbackReq.SingleSession, fallbackReq.SuccessionProof = "mcp-4242-77", "mcp", true, true
	fallback := call(t, s, "sessions", fallbackReq)
	fallbackID := fallback["execution_id"].(string)
	fallbackRef := Request{ExecutionID: fallbackID, Generation: 1}
	call(t, s, "claim", claimRequest(fallbackRef, "hold", "held.go", "exact"))
	mail := sender
	mail.Key, mail.To, mail.Subject, mail.Body = "m1", []string{fallback["agent"].(map[string]any)["name"].(string)}, "stray", "before restart"
	call(t, s, "messages", mail)

	hookReq := base
	hookReq.SessionID, hookReq.Source = "real", "hook"
	hook := call(t, s, "sessions", hookReq)
	hookID := hook["execution_id"].(string)

	s = restart(t, s, file, clock)

	// Plain end without hand_over still returns lost and leaves the recovering fallback untouched.
	before := databaseState(t, s)
	expectError(t, s, "end", fallbackRef, "lost")
	if databaseState(t, s) != before {
		t.Fatal("refused plain end changed database state")
	}

	// Handing over to a destination that is still recovering fails with bad_request and never resumes from.
	handOver := fallbackRef
	handOver.HandOver = hookID
	expectError(t, s, "end", handOver, "bad_request")
	if databaseState(t, s) != before {
		t.Fatal("refused handover to recovering destination changed database state")
	}
	expectError(t, s, "validate", fallbackRef, "lost")

	// Live mismatched process and subagent destinations are refused without changing from.
	otherReq := base
	otherReq.SessionID, otherReq.Source, otherReq.ClientPID, otherReq.ClientPIDStartMS = "other", "hook", 5151, 99
	other := call(t, s, "sessions", otherReq)
	hookLiveReq := hookReq
	hookLiveReq.Generation = 1
	call(t, s, "sessions", hookLiveReq)
	subReq := base
	subReq.SessionID, subReq.ParentSessionID, subReq.Source = "sub", "real", "hook"
	sub := call(t, s, "sessions", subReq)
	beforeMismatch := databaseState(t, s)
	for _, target := range []string{other["execution_id"].(string), sub["execution_id"].(string)} {
		bad := fallbackRef
		bad.HandOver = target
		expectError(t, s, "end", bad, "bad_request")
	}
	if databaseState(t, s) != beforeMismatch {
		t.Fatal("refused handover to mismatched target changed database state")
	}

	// Recovering non-Claude (Cursor) and non-synthetic-session MCP rows cannot end with hand_over either.
	cursorReq := base
	cursorReq.Client, cursorReq.SessionID, cursorReq.Source, cursorReq.SingleSession, cursorReq.ClientPID, cursorReq.ClientPIDStartMS = "cursor", "mcp-8181-55", "mcp", true, 8181, 55
	cursorFallback := call(t, s, "sessions", cursorReq)
	nonSynthReq := base
	nonSynthReq.SessionID, nonSynthReq.Source, nonSynthReq.SingleSession, nonSynthReq.ClientPID, nonSynthReq.ClientPIDStartMS = "custom-session", "mcp", true, 9191, 44
	nonSynthFallback := call(t, s, "sessions", nonSynthReq)

	// A recovering hook Execution cannot end with hand_over either.
	hookedReq := base
	hookedReq.SessionID, hookedReq.Source, hookedReq.ClientPID, hookedReq.ClientPIDStartMS = "hooked", "hook", 6161, 88
	hooked := call(t, s, "sessions", hookedReq)
	s = restart(t, s, file, clock)
	call(t, s, "sessions", hookLiveReq)
	hookedPeerReq := hookedReq
	hookedPeerReq.SessionID = "hooked-peer"
	hookedPeer := call(t, s, "sessions", hookedPeerReq)
	cursorHookReq := cursorReq
	cursorHookReq.SessionID, cursorHookReq.Source = "cursor-hook", "hook"
	cursorHook := call(t, s, "sessions", cursorHookReq)
	nonSynthHookReq := nonSynthReq
	nonSynthHookReq.SessionID, nonSynthHookReq.Source, nonSynthHookReq.SingleSession = "nonsynth-hook", "hook", false
	nonSynthHook := call(t, s, "sessions", nonSynthHookReq)
	beforeHooked := databaseState(t, s)
	for _, tc := range []struct {
		name string
		from string
		to   string
	}{
		{"hooked execution", hooked["execution_id"].(string), hookedPeer["execution_id"].(string)},
		{"cursor fallback", cursorFallback["execution_id"].(string), cursorHook["execution_id"].(string)},
		{"non-synthetic session", nonSynthFallback["execution_id"].(string), nonSynthHook["execution_id"].(string)},
	} {
		expectError(t, s, "end", Request{ExecutionID: tc.from, Generation: 1, HandOver: tc.to}, "lost")
		if databaseState(t, s) != beforeHooked {
			t.Fatalf("%s: refused recovering handover changed database state", tc.name)
		}
	}

	// Positive path: recovering MCP fallback hands its mail over to the live same-process hook
	// Execution, ends with recovery_deadline cleared, and releases its claims.
	call(t, s, "end", handOver)
	var state string
	var recovery sql.NullInt64
	if err := s.db.QueryRow("SELECT state,recovery_deadline FROM Execution WHERE id=?", fallbackID).Scan(&state, &recovery); err != nil {
		t.Fatal(err)
	}
	if state != "ended" || recovery.Valid {
		t.Fatalf("ended recovering fallback = state %q, recovery %+v", state, recovery)
	}
	expectError(t, s, "validate", fallbackRef, "lost")
	got := call(t, s, "inbox", Request{ExecutionID: hookID})["deliveries"].([]map[string]any)
	if len(got) != 1 || got[0]["subject"] != "stray" {
		t.Fatalf("hook inbox = %+v, want stray mail", got)
	}
	if claims := liveClaims(t, s, fallback["repository_id"].(string)); len(claims) != 0 {
		t.Fatalf("claims left live after recovering fallback ended: %+v", claims)
	}

	// Past recovery_deadline, end with hand_over returns lost even for an MCP fallback.
	lateReq := base
	lateReq.SessionID, lateReq.Source, lateReq.SingleSession, lateReq.ClientPID, lateReq.ClientPIDStartMS = "mcp-7171-66", "mcp", true, 7171, 66
	late := call(t, s, "sessions", lateReq)
	lateHookReq := lateReq
	lateHookReq.SessionID, lateHookReq.Source, lateHookReq.SingleSession = "late-hook", "hook", false
	s = restart(t, s, file, clock)
	clock.advance(121 * time.Second)
	lateHook := call(t, s, "sessions", lateHookReq)
	expectError(t, s, "end", Request{
		ExecutionID: late["execution_id"].(string), Generation: 1, HandOver: lateHook["execution_id"].(string),
	}, "lost")
}

// Under succession_proof, an unhooked top-level MCP fallback may resume by heartbeat before its
// recovery deadline even when a hook row exists for the same process, while hooked Executions,
// subagent MCP rows, and expired fallbacks stay refused (#776).
func TestRecoveringMCPFallbackResumesByOptedProcessBoundHeartbeat(t *testing.T) {
	s, clock, file := testStore(t)
	base := Request{
		Client: "claude", Host: "host", Cwd: "/repo/w", Worktree: "/repo/w",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
		ClientPID: 4242, ClientPIDStartMS: 77,
	}
	fallbackReq := base
	fallbackReq.SessionID, fallbackReq.Source, fallbackReq.SingleSession, fallbackReq.SuccessionProof = "mcp-4242-77", "mcp", true, true
	fallback := call(t, s, "sessions", fallbackReq)
	fallbackHB := Request{
		ExecutionID: fallback["execution_id"].(string), Generation: 1,
		Source: "shim", SuccessionProof: true, ProcessBound: true,
	}

	subReq := base
	subReq.SessionID, subReq.ParentSessionID, subReq.Source, subReq.SingleSession = "mcp-sub", "mcp-4242-77", "mcp", true
	sub := call(t, s, "sessions", subReq)
	subHB := Request{
		ExecutionID: sub["execution_id"].(string), Generation: 1,
		Source: "shim", SuccessionProof: true, ProcessBound: true,
	}

	hookReq := base
	hookReq.SessionID, hookReq.Source = "real", "hook"
	hook := call(t, s, "sessions", hookReq)
	hookHB := Request{
		ExecutionID: hook["execution_id"].(string), Generation: 1,
		Source: "shim", SuccessionProof: true, ProcessBound: true,
	}

	cursorReq := base
	cursorReq.Client, cursorReq.SessionID, cursorReq.Source, cursorReq.SingleSession, cursorReq.ClientPID, cursorReq.ClientPIDStartMS = "cursor", "mcp-8181-55", "mcp", true, 8181, 55
	cursorFallback := call(t, s, "sessions", cursorReq)
	cursorHB := Request{
		ExecutionID: cursorFallback["execution_id"].(string), Generation: 1,
		Source: "shim", SuccessionProof: true, ProcessBound: true,
	}

	nonSynthReq := base
	nonSynthReq.SessionID, nonSynthReq.Source, nonSynthReq.SingleSession, nonSynthReq.ClientPID, nonSynthReq.ClientPIDStartMS = "custom-session", "mcp", true, 9191, 44
	nonSynthFallback := call(t, s, "sessions", nonSynthReq)
	nonSynthHB := Request{
		ExecutionID: nonSynthFallback["execution_id"].(string), Generation: 1,
		Source: "shim", SuccessionProof: true, ProcessBound: true,
	}

	watchHB := fallbackHB
	watchHB.Source = "watch"

	s = restart(t, s, file, clock)

	// Hooked Execution, MCP subagent, watch heartbeats, non-Claude fallbacks, and non-synthetic
	// Claude MCP sessions remain blocked from process-bound heartbeat recovery.
	for _, tc := range []struct {
		name string
		req  Request
	}{
		{"hooked execution", hookHB},
		{"mcp subagent", subHB},
		{"watch source on claude fallback", watchHB},
		{"cursor fallback", cursorHB},
		{"non-synthetic claude session", nonSynthHB},
	} {
		before := databaseState(t, s)
		out, err := s.Call(t.Context(), "heartbeat", tc.req)
		var lost *Error
		if out != nil || !errors.As(err, &lost) || lost.Code != "lost" ||
			lost.Message != "process-bound recovery requires positive-generation shim registration" {
			t.Fatalf("%s: got (%+v, %v), want process-bound refusal", tc.name, out, err)
		}
		if databaseState(t, s) != before {
			t.Fatalf("%s: refused heartbeat changed database state", tc.name)
		}
	}

	// Top-level unhooked MCP fallback resumes cleanly even while the same-process hook row exists.
	resumed := call(t, s, "heartbeat", fallbackHB)
	assertHeartbeatResumed(t, s, fallbackHB, resumed)
	assertClassifiedReply(t, resumed, nil, "mcp", "initial", false)

	// Past recovery_deadline, the fallback still returns lost.
	s = restart(t, s, file, clock)
	clock.advance(121 * time.Second)
	expectError(t, s, "heartbeat", fallbackHB, "lost")
}

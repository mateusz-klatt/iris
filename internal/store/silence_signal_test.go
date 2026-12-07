package store

import (
	"testing"
	"time"
)

// An execution has no wall-clock start column. client_pid_start_ms identifies a
// process, and it is often not the moment the session began, so the console
// does not treat it as the silence clock. An active session with no hook_seen
// and no last_sent stays off the quiet list until one of those is observed.
// A shim heartbeat renews the lease and last_seen only. Past the threshold,
// the session is still active and its work signals are old enough to alert.
func TestActiveSessionAgesIntoSilenceWhileAShimHeartbeats(t *testing.T) {
	s, clock, _ := testStore(t)
	hooked, hookedOut := session(t, s, 1)
	hookedName := agentName(hookedOut)
	call(t, s, "messages", sendTo(hooked, "once", "body", "human"))
	workedAt := clock.Now().UTC().Format(time.RFC3339Nano)

	unobservedReq := Request{
		Client: "codex", Host: "host", SessionID: "shim-only", Source: "mcp",
		Cwd: "/repo/w9", Worktree: "/repo/w9",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
	}
	unobservedOut := call(t, s, "sessions", unobservedReq)
	unobserved := Request{ExecutionID: unobservedOut["execution_id"].(string), Generation: unobservedOut["generation"].(int64)}
	unobservedName := agentName(unobservedOut)

	// The first shim heartbeat switches the hook session onto the short lease.
	// Later steps stay inside that lease, so the session cannot be expired
	// into lost before the silence threshold.
	call(t, s, "heartbeat", Request{ExecutionID: hooked.ExecutionID, Generation: hooked.Generation, Source: "shim"})
	call(t, s, "heartbeat", Request{ExecutionID: unobserved.ExecutionID, Generation: unobserved.Generation, Source: "shim"})
	const step = 45 * time.Second
	for advanced := time.Duration(0); advanced < 31*time.Minute; advanced += step {
		clock.advance(step)
		call(t, s, "heartbeat", Request{ExecutionID: hooked.ExecutionID, Generation: hooked.Generation, Source: "shim"})
		call(t, s, "heartbeat", Request{ExecutionID: unobserved.ExecutionID, Generation: unobserved.Generation, Source: "shim"})
	}

	agents := agentsByName(t, call(t, s, "ui_overview", Request{}))
	quiet := agents[hookedName]
	if quiet["state"] != "active" {
		t.Fatalf("shim heartbeats did not keep the session active: %v", quiet["state"])
	}
	if quiet["hook_seen"] != workedAt || quiet["last_sent"] != workedAt {
		t.Fatalf("work signals moved while only the shim heartbeat ran: hook_seen=%v last_sent=%v want %s", quiet["hook_seen"], quiet["last_sent"], workedAt)
	}
	if quiet["watch_seen"] != nil {
		t.Fatalf("a shim heartbeat recorded a watch: %v", quiet["watch_seen"])
	}
	lastSeen, ok := quiet["last_seen"].(string)
	if !ok {
		t.Fatalf("last_seen was not refreshed: %v", quiet["last_seen"])
	}
	heard, err := time.Parse(time.RFC3339Nano, workedAt)
	if err != nil {
		t.Fatal(err)
	}
	seen, err := time.Parse(time.RFC3339Nano, lastSeen)
	if err != nil {
		t.Fatal(err)
	}
	if seen.Sub(heard) < 30*time.Minute {
		t.Fatalf("last_seen is only %s after the work signal; the session did not age past 30 min", seen.Sub(heard))
	}

	fresh := agents[unobservedName]
	if fresh["state"] != "active" || fresh["hook_seen"] != nil || fresh["last_sent"] != nil || fresh["last_seen"] == nil {
		t.Fatalf("a session with no work signal should stay active and unmeasured: %v", fresh)
	}
}

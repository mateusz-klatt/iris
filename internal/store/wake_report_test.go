package store

import (
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestWakeDiagnosticsFollowTheExactExecution(t *testing.T) {
	s, clock, _ := testStore(t)
	reg := Request{Client: "codex", Host: "host", SessionID: "thread", Cwd: "/repo/w", Worktree: "/repo/w", Source: "hook"}
	succeed, prior := successionFixture(t, s, clock, reg)
	out := call(t, s, "succeed", succeed)
	agent := out["agent"].(map[string]any)["name"].(string)
	repo := out["repository_id"].(string)
	beat := Request{ExecutionID: out["execution_id"].(string), Generation: out["generation"].(int64), Source: "shim", SuccessionProof: true}
	assertPeers := func(want hubclient.WakeReason) {
		t.Helper()
		for _, route := range []struct {
			op string
			r  Request
		}{
			{"agents", Request{RepositoryID: repo}},
			{"agents", Request{All: true}},
			{"agents_page", Request{RepositoryID: repo, Agent: agent}},
		} {
			for _, row := range call(t, s, route.op, route.r)["agents"].([]map[string]any) {
				if row["name"] == agent {
					got, _ := row["wake"].(string)
					if got != string(want) {
						t.Fatalf("%s peers wake %q, want %q", route.op, got, want)
					}
					goto found
				}
			}
			t.Fatalf("%s omitted the active session", route.op)
		found:
		}
	}
	doctor := Request{Host: "host", Platform: "linux", ShowWake: true}
	assertDoctor := func(r Request, want hubclient.WakeReason) {
		t.Helper()
		got, _ := call(t, s, "hooks_seen", r)["wake"].(map[string]hubclient.WakeReason)
		if got[agent] != want {
			t.Fatalf("doctor wake %v, want %q", got, want)
		}
	}
	assertPeers(hubclient.WakeWaitingForHook)
	assertDoctor(doctor, hubclient.WakeWaitingForHook)
	assertDoctor(Request{Host: "host"}, "")
	assertDoctor(Request{Host: "host", Platform: "windows", ShowWake: true}, "")
	assertDoctor(Request{Host: "another-host", ShowWake: true}, "")

	beat.Wake = hubclient.WakeOff
	call(t, s, "heartbeat", beat)
	assertPeers(hubclient.WakeOff)
	assertDoctor(doctor, hubclient.WakeOff)
	if seen := readHookSeenMS(t, s, beat.ExecutionID); seen != 0 {
		t.Fatalf("diagnostic heartbeat claimed hook evidence: %d", seen)
	}

	beat.Wake = hubclient.WakeWaitingForHook
	call(t, s, "heartbeat", beat)
	reg.Generation = beat.Generation
	hooked := call(t, s, "sessions", reg)
	if hooked["execution_id"] != beat.ExecutionID || readHookSeenMS(t, s, beat.ExecutionID) <= 0 {
		t.Fatalf("hook did not reach the successor: %+v", hooked)
	}
	assertPeers(hubclient.WakeUnknown)

	beat.Wake = hubclient.WakeLastTurnFailed
	call(t, s, "heartbeat", beat)
	assertPeers(hubclient.WakeLastTurnFailed)
	assertDoctor(doctor, hubclient.WakeLastTurnFailed)
	beat.Wake = "arbitrary-client-text"
	call(t, s, "heartbeat", beat)
	assertPeers(hubclient.WakeLastTurnFailed)
	watch := beat
	watch.Wake, watch.Source = hubclient.WakeOff, "watch"
	call(t, s, "heartbeat", watch)
	assertPeers(hubclient.WakeLastTurnFailed)

	clock.advance(30 * time.Second)
	beat.Wake = ""
	call(t, s, "heartbeat", beat)
	clock.advance(30 * time.Second)
	assertPeers("")
	assertDoctor(doctor, "")
	beat.Wake = hubclient.WakeEarlierOpen
	call(t, s, "heartbeat", beat)
	assertPeers(hubclient.WakeEarlierOpen)
	assertDoctor(doctor, hubclient.WakeEarlierOpen)

	call(t, s, "end", beat)
	assertPeers("")
	assertDoctor(doctor, "")
	otherID := prior["execution_id"].(string)
	if _, ok := s.wakeReports[otherID]; ok {
		t.Fatal("report was attached to the ancestor")
	}
}

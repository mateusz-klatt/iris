package hook

import (
	"context"
	"errors"
	"os"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

func TestEditAfterLostShimSuccessionReply(t *testing.T) {
	clock := &hookCompatClock{wall: time.Unix(1800000000, 0), tick: 1000}
	h, _ := newRestoredHook(t, clock)
	successionProfile(t, h.getenv, true)
	m := pinnedSessions(h.getenv)
	h.prompt()
	parent, ok := m2cReadExact(t, m, "claude", "s1")
	if !ok || parent.Generation != 1 || parent.ExecutionID != h.registered.ExecutionID {
		t.Fatalf("initial hook record = %+v", parent)
	}
	clock.Advance(16 * time.Minute)
	client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: h.getenv}}
	// Keep the committed reply only in the test. The shim never publishes it.
	child, err := client.Succeed(t.Context(), hubclient.SucceedRequest{
		Client: "claude", Host: "testhost", SessionID: "s1", Source: "shim",
		PriorGeneration: 1, PriorExecutionID: parent.ExecutionID,
	})
	if err != nil || child.Generation != 2 || child.HookSeen.Value || child.PriorExecutionID.Value != parent.ExecutionID {
		t.Fatalf("shim child = %+v, err = %v", child, err)
	}
	if out := h.run("PreToolUse", writeCall(h.root, "s2", callID(1), "a.go")); refused(out) || h.registered.Agent.Name == "" {
		t.Fatalf("holder: %s", out)
	}

	holder := h.registered.Agent.Name

	// Run past the original 60 s lease. Each registration must still reach TouchFiles.
	clock.Advance(5 * time.Second)
	for i := 1; i <= 4; i++ {
		trace := &m2cHub{filesFunc: client.TouchFiles, touchFunc: client.Touch}
		trace.regFunc = func(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
			sess, err := client.RegisterSession(ctx, req)
			t.Logf("generation=%d retry=%d -> generation=%d hook_seen=%t lease=%dms err=%v", req.Generation, req.RetryGeneration, sess.Generation, sess.HookSeen.Value, sess.LeaseMS, err)
			var lost *hubclient.Error
			if errors.As(err, &lost) && lost.Code == "lost" {
				if highest, valid, _ := lost.HighestGeneration(); !valid || highest != 2 {
					t.Errorf("highest generation = %d, valid = %t", highest, valid)
				}
			} else if err != nil || sess.ExecutionID != child.ExecutionID || !sess.HookSeen.Value || sess.LeaseMS != 60000 {
				t.Errorf("expected the same live child: %+v, %v", sess, err)
			}
			return sess, err
		}
		runner := h.runner("PreToolUse", writeCall(h.root, "s1", callID(i+1), "a.go"), trace)
		runner.Memory = m
		out := runner.Run()
		fails, err := ReadRecentFailures(h.getenv("IRIS_TOKEN_FILE"), 1)
		rec, _ := m2cReadExact(t, m, "claude", "s1")
		want := []string{"register:gen=2:retry=0:end=0:opt=true"}
		if i == 1 {
			want = []string{"register:gen=1:retry=0:end=0:opt=true", "register:gen=0:retry=1:end=0:opt=true"}
		}
		want = append(want, "touch_files:id="+child.ExecutionID+":gen=2")
		if !slices.Equal(trace.trace, want) {
			t.Errorf("edit %d: want %v, got %v", i, want, trace.trace)
		}
		t.Logf("edit %d at +%ds: %s latest failure=%+v local generation=%d", i, 5+45*(i-1), out.Stdout, fails, rec.Generation)
		if err != nil || len(fails) != 0 || out.Exit != 0 || !refused(string(out.Stdout)) || !strings.Contains(string(out.Stdout), "is held by "+holder) {
			obs, obsErr := ReadRecentObservations(h.getenv("IRIS_TOKEN_FILE"), 1)
			t.Errorf("edit %d missed the conflict, observation=%+v, log errors=%v, %v", i, obs, err, obsErr)
		}
		if rec.Origin != sessionproof.OriginHook || rec.Generation != 2 || rec.ExecutionID != child.ExecutionID || m.Recall("claude", "s1") != 2 {
			t.Errorf("edit %d did not publish the hook registration: %+v", i, rec)
		}
		clock.Advance(45 * time.Second)
	}
}

func TestLostShimReplyAdmission(t *testing.T) {
	root := gitRepo(t)
	parent := sessionproof.Record{Version: 1, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: m2cExecID(1)}
	for _, tc := range []struct {
		name     string
		wantNote string
	}{
		{"foreign session", ""},
		{"wrong predecessor", BindingGenerationRefused},
		{"not hook registered", ""},
		{"changed predecessor", BindingGenerationRefused},
		{"pruned predecessor", BindingGenerationRefused},
		{"forked child", BindingGenerationRefused},
		{"generation ahead", BindingGenerationRefused},
		{"restored below floor", RestoreFloorRefused},
		{"ended predecessor", EndedGenerationRefused},
		{"ended child", EndedGenerationRefused},
		{"ended before the edit", EndedGenerationRefused},
		{"ended before the lock", EndedGenerationRefused},
		{"changed before the lock", BindingGenerationRefused},
		{"damaged exact proof", DamagedGenerationProof},
		{"optional write failed", SessionEvidenceWriteFailed},
	} {
		t.Run(tc.name, func(t *testing.T) {
			env := successionProfile(t, failureEnv(t), true)
			m := pinnedSessions(env)
			m.Remember("claude", "s1", 1)
			m2cWriteExact(t, m, "claude", "s1", parent)
			prefix := m.name("claude", "s1")
			wantRecord, wantGen := parent, 1
			if tc.name == "optional write failed" {
				// Fail only the exact record. A bare generation write would block a later repair.
				restrict := m.restrict
				m.restrict = func(path string) error {
					if path != m.dir {
						if raw, err := os.ReadFile(path); err == nil && strings.HasPrefix(string(raw), "{") {
							return os.ErrPermission
						}
					}
					return restrict(path)
				}
			}
			// A real SessionEnd writes the marker and deletes the exact record.
			end := func() {
				if left := m.forgetEvidenceObserved("claude", "s1", 1, time.Time{}, true, nil); left != "" {
					t.Errorf("session end left %s", left)
				}
				wantRecord, wantGen = sessionproof.Record{}, 0
			}
			switch tc.name {
			case "ended before the edit":
				end()
			case "ended before the lock", "changed before the lock":
				// The temporary record is prepared between the retry's recheck and the lock.
				restrict := m.restrict
				m.restrict = func(path string) error {
					if raw, err := os.ReadFile(path); err == nil && strings.HasPrefix(string(raw), "{") && wantRecord == parent {
						if tc.name == "ended before the lock" {
							end()
						} else {
							wantRecord.ExecutionID = m2cExecID(3)
							m2cWriteExact(t, m, "claude", "s1", wantRecord)
						}
					}
					return restrict(path)
				}
			}
			h := &m2cHub{}
			h.regFunc = func(_ context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				if req.Generation == 1 {
					if tc.name == "restored below floor" {
						return hubclient.SessionResponse{}, lostWithHighest(0)
					}
					return hubclient.SessionResponse{}, lostWithHighest(2)
				}
				resp := m2cClassifiedSession(m2cExecID(2), 2, parent.ExecutionID, "shim", "shim_succession", true)
				switch tc.name {
				case "foreign session":
					resp.SessionID = "s2"
				case "wrong predecessor":
					resp.PriorExecutionID.Value = m2cExecID(3)
				case "not hook registered":
					resp.HookSeen.Value = false
				case "changed predecessor", "forked child":
					wantRecord.ExecutionID = m2cExecID(3)
					if tc.name == "forked child" {
						wantRecord.Generation = 2
					} else {
						// Even a reply naming the replacement cannot use it for this retry.
						resp.PriorExecutionID.Value = wantRecord.ExecutionID
					}
					m2cWriteExact(t, m, "claude", "s1", wantRecord)
				case "pruned predecessor":
					if err := os.Remove(executionPath(prefix)); err != nil {
						return hubclient.SessionResponse{}, err
					}
					wantRecord = sessionproof.Record{}
				case "generation ahead":
					wantGen = 2
					m.Remember("claude", "s1", wantGen)
				case "ended predecessor", "ended child":
					floor := "1"
					if tc.name == "ended child" {
						floor = "2"
					}
					if err := os.WriteFile(endedMarkerPath(prefix), []byte(floor), 0o600); err != nil {
						return hubclient.SessionResponse{}, err
					}
				case "damaged exact proof":
					if err := os.WriteFile(executionPath(prefix), []byte("damaged"), 0o600); err != nil {
						return hubclient.SessionResponse{}, err
					}
				}
				return resp, nil
			}
			out := Runner{
				ClientName: "claude", EventName: "PreToolUse", Stdin: strings.NewReader(editPayload(ClientClaude, root)),
				Hub: h, Memory: m, Getenv: env, after: never, logAfter: never,
			}.Run()
			want := []string{"register:gen=1:retry=0:end=0:opt=true"}
			if tc.name != "restored below floor" {
				want = append(want, "register:gen=0:retry=1:end=0:opt=true")
			}
			if tc.name == "ended before the edit" {
				want = []string{"register:gen=0:retry=1:end=1:opt=true"}
			}
			if tc.name == "optional write failed" {
				want = append(want, "touch_files:id="+m2cExecID(2)+":gen=2")
			}
			if !slices.Equal(h.trace, want) || m.Recall("claude", "s1") != wantGen {
				t.Fatalf("trace %v, generation %d", h.trace, m.Recall("claude", "s1"))
			}
			if tc.wantNote == EndedGenerationRefused {
				if !refused(string(out.Stdout)) || !strings.Contains(string(out.Stdout), endedSessionRefused) {
					t.Fatalf("expected ended denial: %s", out.Stdout)
				}
			} else {
				assertAllow(t, ClientClaude, out)
			}
			if tc.name == "damaged exact proof" {
				if raw, err := os.ReadFile(executionPath(prefix)); err != nil || string(raw) != "damaged" {
					t.Fatalf("damaged proof overwritten: %q, %v", raw, err)
				}
			} else if rec, _ := m2cReadExact(t, m, "claude", "s1"); rec != wantRecord {
				t.Fatalf("record=%+v want %+v", rec, wantRecord)
			}
			if tc.wantNote != "" {
				obs, err := ReadRecentObservations(env("IRIS_TOKEN_FILE"), 10)
				if err != nil || !slices.ContainsFunc(obs, func(f Failure) bool { return strings.HasPrefix(f.Error, tc.wantNote) }) {
					t.Fatalf("expected %q observation, got %+v, %v", tc.wantNote, obs, err)
				}
			}
		})
	}
}

func TestWakeReviewEditAfterLostSecondSuccessionReply(t *testing.T) {
	for _, mode := range []string{"intact", "forked record", "different process", "older hub omits proof", "late ancestor end", "late aged ancestor end"} {
		t.Run(mode, func(t *testing.T) {
			clock := &hookCompatClock{wall: time.Unix(1800000000, 0), tick: 1000}
			h, _ := newRestoredHook(t, clock)
			successionProfile(t, h.getenv, true)
			m := pinnedSessions(h.getenv)
			client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: h.getenv}}
			ancestor := proc.Ancestor{PID: 24, StartMS: 200, Name: "claude"}
			reg := h.runner("UserPromptSubmit", `{"session_id":"s1","cwd":`+quote(h.root)+`,"hook_event_name":"UserPromptSubmit","prompt":"go"}`, client)
			reg.Ancestor, reg.Memory = func() (proc.Ancestor, error) { return ancestor, nil }, m
			reg.Run()
			parent, ok := m2cReadExact(t, m, "claude", "s1")
			if !ok || parent.Generation != 1 {
				t.Fatalf("missing initial proof: %+v", parent)
			}
			clock.Advance(16 * time.Minute)
			req := hubclient.SucceedRequest{Client: "claude", Host: "testhost", SessionID: "s1", Source: "shim", PriorGeneration: 1, PriorExecutionID: parent.ExecutionID, ClientPID: 24, ClientPIDStartMS: 200}
			second, err := client.Succeed(t.Context(), req)
			if err != nil {
				t.Fatal(err)
			}
			rec := sessionproof.Record{Version: 1, Origin: sessionproof.OriginShim, Generation: 2, ExecutionID: second.ExecutionID, PriorGeneration: 1, PriorExecutionID: parent.ExecutionID}
			if mode == "forked record" {
				rec.PriorExecutionID = m2cExecID(7)
			}
			m2cWriteExact(t, m, "claude", "s1", rec)
			m.Remember("claude", "s1", 2)
			clock.Advance(61 * time.Second)
			req.PriorGeneration, req.PriorExecutionID, req.PriorShimPredecessorID = 2, second.ExecutionID, parent.ExecutionID
			third, err := client.Succeed(t.Context(), req)
			if err != nil || third.Generation != 3 {
				t.Fatalf("second succession: %+v %v", third, err)
			}
			if out := h.run("PreToolUse", writeCall(h.root, "s2", callID(1), "a.go")); refused(out) {
				t.Fatalf("holder: %s", out)
			}
			trace := &m2cHub{filesFunc: client.TouchFiles, touchFunc: client.Touch}
			trace.regFunc = func(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				sess, err := client.RegisterSession(ctx, req)
				if mode == "older hub omits proof" {
					sess.HookAncestorGeneration = 0
				}
				if strings.HasPrefix(mode, "late ") && err == nil {
					marker := endedMarkerPath(m.name("claude", "s1"))
					if err := os.WriteFile(marker, []byte("1\n"), 0600); err != nil {
						t.Fatal(err)
					}
					if mode == "late aged ancestor end" {
						aged := time.Now().Add(-40 * 24 * time.Hour)
						if err := os.Chtimes(marker, aged, aged); err != nil {
							t.Fatal(err)
						}
					}
				}
				return sess, err
			}
			r := h.runner("PreToolUse", writeCall(h.root, "s1", callID(2), "a.go"), trace)
			if mode == "different process" {
				ancestor.StartMS++
			}
			r.Ancestor, r.Memory = func() (proc.Ancestor, error) { return ancestor, nil }, m
			out := r.Run()
			got, _ := m2cReadExact(t, m, "claude", "s1")
			if mode == "intact" {
				if !strings.Contains(string(out.Stdout), "is held by") || got.Origin != sessionproof.OriginHook || got.ExecutionID != third.ExecutionID {
					t.Fatalf("edit missed its live conflict or did not publish G3: %s record=%+v calls=%v", out.Stdout, got, trace.trace)
				}
			} else if got != rec || slices.Contains(trace.trace, "touch_files:id="+third.ExecutionID+":gen=3") {
				t.Fatalf("broken proof admitted: record=%+v calls=%v", got, trace.trace)
			}
		})
	}
}

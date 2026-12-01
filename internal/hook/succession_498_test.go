package hook

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

func hasTempSessionFile(t *testing.T, dir string) []string {
	t.Helper()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return nil
		}
		t.Fatal(err)
	}
	var temps []string
	for _, e := range entries {
		if strings.HasPrefix(e.Name(), ".tmp-") {
			temps = append(temps, e.Name())
		}
	}
	return temps
}

func TestFinalInspectAndPublishON_PreparesTempsOutsideLockHold(t *testing.T) {
	t.Run("slow directory and temp prep run outside lock hold and full hold still bounds rename", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		base := sessionsFor(getenv)
		baseRestrict := base.restrict
		// Probe another fileMemory on the same sessions directory to assert
		// non-blocking lock acquisition succeeds while directory/temp prep runs.
		probe := fileMemory{dir: base.dir, now: time.Now, restrict: baseRestrict}

		var clock atomic.Int64
		start := time.Unix(1_700_000_000, 0)
		clock.Store(start.UnixNano())
		mono := func() time.Time { return time.Unix(0, clock.Load()) }
		advance := func(d time.Duration) { clock.Add(int64(d)) }

		var dirPreps, tempPreps atomic.Int32
		mf := fileMemory{
			dir:   base.dir,
			now:   mono,
			mono:  mono,
			pause: advance,
			restrict: func(p string) error {
				if p == base.dir {
					dirPreps.Add(1)
					// Lock must NOT be held while preparing directory.
					unlock, err := probe.lockAcquire(lockHoldMode{tryOnce: true})
					if err != nil {
						t.Errorf("sessions lock was already held during directory() prep: %v", err)
					} else {
						unlock()
					}
					advance(hookLockBudget + 20*time.Millisecond)
				} else if strings.HasPrefix(filepath.Base(p), ".tmp-") {
					tempPreps.Add(1)
					// Lock must NOT be held while preparing optional evidence temps.
					unlock, err := probe.lockAcquire(lockHoldMode{tryOnce: true})
					if err != nil {
						t.Errorf("sessions lock was already held during prepareSessionFile(%s): %v", filepath.Base(p), err)
					} else {
						unlock()
					}
					advance(hookLockBudget + 20*time.Millisecond)
				}
				return baseRestrict(p)
			},
		}

		// Ensure the directory exists before preInspect so preInspect succeeds cleanly;
		// finalInspectAndPublishON still runs directory() + prepareSessionFile(exec) + prepareSessionFile(gen)
		// outside its lock hold, advancing the pinned clock by >3x hookLockBudget total.
		if err := base.directory(); err != nil {
			t.Fatal(err)
		}
		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				return m2cClassifiedSession(m2cExecID(50), 2, m2cExecID(49), "hook", "stale_retry", true), nil
			},
		}
		out := Runner{
			ClientName: "claude", EventName: "PreToolUse",
			Stdin: strings.NewReader(editPayload(ClientClaude, root)),
			Hub:   h, Memory: mf, Getenv: getenv,
			SuccessionEnabled: func(context.Context) bool { return true },
			Find:              func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:               mono, Deadline: DefaultDeadline, after: never, logAfter: never,
		}.Run()
		assertAllow(t, ClientClaude, out)

		if dirPreps.Load() == 0 || tempPreps.Load() < 2 {
			t.Fatalf("expected directory and both temp preps to run outside hold: dirPreps=%d tempPreps=%d", dirPreps.Load(), tempPreps.Load())
		}
		if !slices.Contains(h.trace, fmt.Sprintf("touch_files:id=%s:gen=2", m2cExecID(50))) {
			t.Fatalf("slow prep blocked TouchFiles: %v", h.trace)
		}
		rec, ok := m2cReadExact(t, base, "claude", "s1")
		if !ok || rec.Origin != sessionproof.OriginHook || rec.Generation != 2 || rec.ExecutionID != m2cExecID(50) {
			t.Fatalf("expected published .execution after slow prep, got ok=%t rec=%+v", ok, rec)
		}
		if got := base.Recall("claude", "s1"); got != 2 {
			t.Fatalf("expected published <hash>=2 after slow prep, got G%d", got)
		}
		if obs, err := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10); err != nil || len(obs) != 0 {
			t.Fatalf("unexpected observations after slow prep: obs=%+v err=%v", obs, err)
		}
		if fails, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10); err != nil || len(fails) != 0 {
			t.Fatalf("unexpected failures after slow prep: fails=%+v err=%v", fails, err)
		}
		if temps := hasTempSessionFile(t, base.dir); len(temps) != 0 {
			t.Fatalf("leftover temp files after publication: %v", temps)
		}
	})

	t.Run("prep failure still runs mandatory checks, admits operation, and observes write failure", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		base := sessionsFor(getenv)
		if err := base.directory(); err != nil {
			t.Fatal(err)
		}
		frozen := time.Unix(1_700_000_000, 0)
		mono := func() time.Time { return frozen }
		mf := fileMemory{
			dir:  base.dir,
			now:  mono,
			mono: mono,
			restrict: func(p string) error {
				if strings.HasPrefix(filepath.Base(p), ".tmp-") {
					if raw, err := os.ReadFile(p); err == nil && (strings.Contains(string(raw), `"origin":"hook"`) || strings.TrimSpace(string(raw)) == "2") {
						return errors.New("temp ACL refused")
					}
				}
				return base.restrict(p)
			},
		}
		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				return m2cClassifiedSession(m2cExecID(51), 2, m2cExecID(50), "hook", "stale_retry", true), nil
			},
		}
		out := Runner{
			ClientName: "claude", EventName: "PreToolUse",
			Stdin: strings.NewReader(editPayload(ClientClaude, root)),
			Hub:   h, Memory: mf, Getenv: getenv,
			SuccessionEnabled: func(context.Context) bool { return true },
			Find:              func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:               mono, Deadline: DefaultDeadline, after: never, logAfter: never,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if !slices.Contains(h.trace, fmt.Sprintf("touch_files:id=%s:gen=2", m2cExecID(51))) {
			t.Fatalf("optional temp prep failure blocked TouchFiles: %v", h.trace)
		}
		if fails, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10); err != nil || len(fails) != 0 {
			t.Fatalf("optional temp prep failure must not grade silent: fails=%+v err=%v", fails, err)
		}
		prefix := base.name("claude", "s1")
		obs, err := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10)
		if err != nil {
			t.Fatal(err)
		}
		var sawExec, sawGen bool
		for _, o := range obs {
			if o.Error == SessionEvidenceWriteFailed+" at "+executionPath(prefix) {
				sawExec = true
			}
			if o.Error == SessionEvidenceWriteFailed+" at "+prefix {
				sawGen = true
			}
		}
		if !sawExec || !sawGen {
			t.Fatalf("expected SessionEvidenceWriteFailed for both files, got %+v", obs)
		}
		if temps := hasTempSessionFile(t, base.dir); len(temps) != 0 {
			t.Fatalf("leftover temp files after prep failure: %v", temps)
		}
	})

	t.Run("tight caller deadline skips pre-lock optional prep so mandatory checks still run", func(t *testing.T) {
		for _, scenario := range []string{"tight_at_entry", "slow_dir_leaves_tight"} {
			t.Run(scenario, func(t *testing.T) {
				getenv := failureEnv(t)
				base := sessionsFor(getenv)
				if err := base.directory(); err != nil {
					t.Fatal(err)
				}
				var clock atomic.Int64
				start := time.Unix(1_700_000_000, 0)
				clock.Store(start.UnixNano())
				mono := func() time.Time { return time.Unix(0, clock.Load()) }
				advance := func(d time.Duration) { clock.Add(int64(d)) }

				var dirPreps, tempPreps atomic.Int32
				mf := fileMemory{
					dir:   base.dir,
					now:   mono,
					mono:  mono,
					pause: advance,
					restrict: func(p string) error {
						if p == base.dir {
							dirPreps.Add(1)
							if scenario == "slow_dir_leaves_tight" {
								// Leave 30ms (<= hookLockBudget) for mandatory checks so temp prep is skipped.
								advance(70 * time.Millisecond)
							}
						} else if strings.HasPrefix(filepath.Base(p), ".tmp-") {
							tempPreps.Add(1)
						}
						return base.restrict(p)
					},
				}

				state := &runState{}
				a := &registrationAttempt{
					state:             state,
					ev:                Event{Client: ClientClaude, Kind: KindPreTool, SessionID: "s1"},
					mem:               mf,
					files:             mf,
					hasFiles:          true,
					client:            "claude",
					session:           "s1",
					stage:             "session",
					successionEnabled: true,
					admitted:          true,
					executionID:       m2cExecID(53),
					admittedGen:       2,
					classification:    hubclient.Classification{Kind: hubclient.CandidateOrdinary, HookSeen: true},
				}
				callerDeadline := start.Add(40 * time.Millisecond)
				if scenario == "slow_dir_leaves_tight" {
					callerDeadline = start.Add(100 * time.Millisecond)
				}
				ok, err := a.finalInspectAndPublishON(callerDeadline)
				if !ok || err != nil {
					t.Fatalf("%s: mandatory checks should succeed when optional prep is skipped: ok=%t err=%v", scenario, ok, err)
				}
				if scenario == "tight_at_entry" && dirPreps.Load() != 0 {
					t.Fatalf("expected directory() prep skipped when remaining budget <= hookLockBudget, got dirPreps=%d", dirPreps.Load())
				}
				if scenario == "slow_dir_leaves_tight" && dirPreps.Load() != 1 {
					t.Fatalf("expected directory() to run once before budget dropped, got dirPreps=%d", dirPreps.Load())
				}
				if tempPreps.Load() != 0 {
					t.Fatalf("%s: expected temp prep skipped when remaining budget <= hookLockBudget, got tempPreps=%d", scenario, tempPreps.Load())
				}
				prefix := base.name("claude", "s1")
				obs := state.observations()
				wantExec := SessionEvidenceWriteFailed + " at " + executionPath(prefix)
				wantGen := SessionEvidenceWriteFailed + " at " + prefix
				if !slices.Contains(obs, wantExec) || !slices.Contains(obs, wantGen) {
					t.Fatalf("%s: expected SessionEvidenceWriteFailed observations (%q, %q), got %v", scenario, wantExec, wantGen, obs)
				}
			})
		}
	})

	t.Run("concurrent proof removal after matching preSnap does not emit false write failure", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		base := sessionsFor(getenv)
		frozen := time.Unix(1_700_000_000, 0)
		mono := func() time.Time { return frozen }
		mf := fileMemory{dir: base.dir, now: mono, mono: mono, restrict: base.restrict}

		// Seed matching evidence so preInspect sees a valid match and skips pre-lock prep.
		base.Remember("claude", "s1", 2)
		m2cWriteExact(t, base, "claude", "s1", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(54),
		})
		prefix := base.name("claude", "s1")
		execPath := executionPath(prefix)

		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				// Simulate concurrent removal of both files between preInspect and finalInspectAndPublishON.
				if err := os.Remove(prefix); err != nil {
					t.Fatal(err)
				}
				if err := os.Remove(execPath); err != nil {
					t.Fatal(err)
				}
				return m2cClassifiedSession(m2cExecID(54), 2, m2cExecID(53), "hook", "stale_retry", true), nil
			},
		}
		out := Runner{
			ClientName: "claude", EventName: "PreToolUse",
			Stdin: strings.NewReader(editPayload(ClientClaude, root)),
			Hub:   h, Memory: mf, Getenv: getenv,
			SuccessionEnabled: func(context.Context) bool { return true },
			Find:              func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:               mono, Deadline: DefaultDeadline, after: never, logAfter: never,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if !slices.Contains(h.trace, fmt.Sprintf("touch_files:id=%s:gen=2", m2cExecID(54))) {
			t.Fatalf("expected TouchFiles to proceed: %v", h.trace)
		}
		if obs, err := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10); err != nil || len(obs) != 0 {
			t.Fatalf("concurrent removal after matching preSnap must not emit false SessionEvidenceWriteFailed: obs=%+v err=%v", obs, err)
		}
	})

	t.Run("mandatory veto cleans up prepared temps after unlocking", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		base := sessionsFor(getenv)
		if err := base.directory(); err != nil {
			t.Fatal(err)
		}
		frozen := time.Unix(1_700_000_000, 0)
		mono := func() time.Time { return frozen }
		mf := fileMemory{dir: base.dir, now: mono, mono: mono, restrict: base.restrict}
		prefix := base.name("claude", "s1")

		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				// Race: SessionEnd writes .ended=2 while registration HTTP is in flight.
				if err := os.WriteFile(endedMarkerPath(prefix), []byte("2\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return m2cClassifiedSession(m2cExecID(52), 2, m2cExecID(51), "hook", "stale_retry", true), nil
			},
		}
		out := Runner{
			ClientName: "claude", EventName: "PreToolUse",
			Stdin: strings.NewReader(editPayload(ClientClaude, root)),
			Hub:   h, Memory: mf, Getenv: getenv,
			SuccessionEnabled: func(context.Context) bool { return true },
			Find:              func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:               mono, Deadline: DefaultDeadline, after: never, logAfter: never,
		}.Run()
		if out.Exit != 0 || !json.Valid(out.Stdout) || !strings.Contains(string(out.Stdout), `"permissionDecision":"deny"`) {
			t.Fatalf("expected D9 deny on ended veto, got %+v", out)
		}
		if slices.Contains(h.trace, fmt.Sprintf("touch_files:id=%s:gen=2", m2cExecID(52))) {
			t.Fatalf("ended veto did not block TouchFiles: %v", h.trace)
		}
		if temps := hasTempSessionFile(t, base.dir); len(temps) != 0 {
			t.Fatalf("mandatory veto leaked prepared temps: %v", temps)
		}
		// Lock must be released.
		unlock, err := base.lockAcquire(lockHoldMode{tryOnce: true})
		if err != nil {
			t.Fatalf("sessions lock still held after veto: %v", err)
		}
		unlock()
	})
}

func TestSessionEndON_ReportsPostMarkerCleanupLeftovers(t *testing.T) {
	t.Run("remove failure on hash removes exec independently and emits leftover without payload", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		base := sessionsFor(getenv)
		frozen := time.Unix(1_700_000_000, 0)
		mono := func() time.Time { return frozen }
		mf := fileMemory{dir: base.dir, now: mono, mono: mono, restrict: base.restrict}

		const secretSession = "secret-session-id-498"
		prefix := base.name("claude", secretSession)
		execPath := executionPath(prefix)
		endedPath := endedMarkerPath(prefix)

		base.Remember("claude", secretSession, 2)
		m2cWriteExact(t, base, "claude", secretSession, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(60),
		})

		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		removeSessionFile = func(p string) error {
			if p == prefix {
				return errors.New("file held by scanner")
			}
			return origRemove(p)
		}

		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				return m2cClassifiedSession(m2cExecID(60), 2, m2cExecID(59), "hook", "stale_retry", true), nil
			},
		}
		out := Runner{
			ClientName: "claude", EventName: "SessionEnd",
			Stdin: strings.NewReader(fmt.Sprintf(`{"session_id":%q,"cwd":%q,"hook_event_name":"SessionEnd"}`, secretSession, root)),
			Hub:   h, Memory: mf, Getenv: getenv,
			SuccessionEnabled: func(context.Context) bool { return true },
			Find:              func(string) (gitinfo.Repo, error) { return gitinfo.Repo{Worktree: root}, nil },
			Now:               mono, Deadline: DefaultDeadline, after: never, logAfter: never,
		}.Run()
		if out.Exit != 0 || !json.Valid(out.Stdout) {
			t.Fatalf("bad SessionEnd output: %+v", out)
		}
		if ended, err := readGeneration(endedPath); err != nil || ended != 2 {
			t.Fatalf("expected .ended=2, got ended=%d err=%v", ended, err)
		}
		if _, err := os.Lstat(execPath); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected .execution removed independently when <hash> failed, err=%v", err)
		}
		if _, err := os.Lstat(prefix); err != nil {
			t.Fatalf("expected <hash> still present, err=%v", err)
		}
		if fails, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10); err != nil || len(fails) != 0 {
			t.Fatalf("post-marker cleanup failure must not record silent failure: fails=%+v err=%v", fails, err)
		}
		obs, err := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10)
		if err != nil {
			t.Fatal(err)
		}
		if len(obs) != 1 || obs[0].Error != SessionEvidenceCleanupFailed+" at "+prefix {
			t.Fatalf("unexpected observations: %+v", obs)
		}
		if strings.Contains(obs[0].Error, secretSession) {
			t.Fatalf("observation leaked session id: %q", obs[0].Error)
		}
	})

	t.Run("remove failure on shim-origin .execution removes hash and reports .execution leftover", func(t *testing.T) {
		base := newFileMemory(t)
		frozen := time.Unix(1_700_000_000, 0)
		mono := func() time.Time { return frozen }
		mf := fileMemory{dir: base.dir, now: mono, mono: mono, restrict: base.restrict}
		prefix := base.name("claude", "shim-s1")
		execPath := executionPath(prefix)

		base.Remember("claude", "shim-s1", 2)
		m2cWriteExact(t, base, "claude", "shim-s1", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim,
			Generation: 3, ExecutionID: m2cExecID(62),
			PriorGeneration: 2, PriorExecutionID: m2cExecID(61),
		})

		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		removeSessionFile = func(p string) error {
			if p == execPath {
				return errors.New("sharing violation")
			}
			return origRemove(p)
		}

		var observed []string
		failed := mf.forgetEvidenceObserved("claude", "shim-s1", 2, frozen.Add(DefaultDeadline), true, func(leftover string) {
			// Callback must run after .lock is released.
			unlock, err := base.lockAcquire(lockHoldMode{tryOnce: true})
			if err != nil {
				t.Errorf("sessions lock still held during observeLeftover: %v", err)
			} else {
				unlock()
			}
			observed = append(observed, leftover)
		})
		if failed != "" {
			t.Fatalf("expected marker write success, got failed=%q", failed)
		}
		if _, err := os.Lstat(prefix); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected <hash> removed, err=%v", err)
		}
		if _, err := os.Lstat(execPath); err != nil {
			t.Fatalf("expected vetoed shim .execution still present, err=%v", err)
		}
		if !slices.Equal(observed, []string{execPath}) {
			t.Fatalf("unexpected leftovers observed: %v, want [%s]", observed, execPath)
		}
	})

	t.Run("hold deadline after marker verifies vetoed leftovers lock-free without flagging newer live proof", func(t *testing.T) {
		cases := []struct {
			name       string
			hashGen    int
			execGen    int
			postOffset time.Duration
			wantHash   bool
			wantExec   bool
		}{
			// Hold budget (50ms) expires at +60ms while callerDeadline (1.5s) remains open:
			// post-unlock bounded lock-free reads verify each file's generation before reporting.
			{name: "both_vetoed", hashGen: 2, execGen: 2, postOffset: hookLockBudget + 10*time.Millisecond, wantHash: true, wantExec: true},
			{name: "only_hash_vetoed", hashGen: 2, execGen: 0, postOffset: hookLockBudget + 10*time.Millisecond, wantHash: true, wantExec: false},
			// Live newer-generation proof files must NEVER be reported as vetoed leftovers to delete.
			{name: "newer_live_proof_safe", hashGen: 3, execGen: 3, postOffset: hookLockBudget + 10*time.Millisecond, wantHash: false, wantExec: false},
			// If callerDeadline is also exhausted (+2s), post-unlock bounded read cannot verify
			// generation and must not falsely advise deleting a potentially live file.
			{name: "caller_deadline_exhausted_no_false_report", hashGen: 2, execGen: 2, postOffset: DefaultDeadline + time.Second, wantHash: false, wantExec: false},
		}

		for _, tc := range cases {
			t.Run(tc.name, func(t *testing.T) {
				base := newFileMemory(t)
				start := time.Unix(1_700_000_000, 0)
				sess := "deadline-" + tc.name
				prefix := base.name("claude", sess)
				execPath := executionPath(prefix)
				marker := endedMarkerPath(prefix)

				if tc.hashGen > 0 {
					base.Remember("claude", sess, tc.hashGen)
				}
				if tc.execGen > 0 {
					m2cWriteExact(t, base, "claude", sess, sessionproof.Record{
						Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
						Generation: tc.execGen, ExecutionID: m2cExecID(63),
					})
				}

				mf := fileMemory{
					dir:      base.dir,
					now:      func() time.Time { return start },
					restrict: base.restrict,
					// Expire the 50ms hold once .ended is durably placed on disk.
					mono: func() time.Time {
						if _, err := os.Lstat(marker); err == nil {
							return start.Add(tc.postOffset)
						}
						return start
					},
				}

				var observed []string
				failed := mf.forgetEvidenceObserved("claude", sess, 2, start.Add(DefaultDeadline), true, func(leftover string) {
					unlock, err := base.lockAcquire(lockHoldMode{tryOnce: true})
					if err != nil {
						t.Errorf("sessions lock still held during observeLeftover: %v", err)
					} else {
						unlock()
					}
					observed = append(observed, leftover)
				})
				if failed != "" {
					t.Fatalf("expected marker write success, got failed=%q", failed)
				}
				var want []string
				if tc.wantHash {
					want = append(want, prefix)
				}
				if tc.wantExec {
					want = append(want, execPath)
				}
				if !slices.Equal(observed, want) {
					t.Fatalf("observed leftovers=%v, want %v", observed, want)
				}
			})
		}
	})

	t.Run("removeVetoedSessionFile respects expired deadline without calling remove", func(t *testing.T) {
		dir := t.TempDir()
		p := filepath.Join(dir, "proof")
		if err := os.WriteFile(p, []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		start := time.Unix(1_700_000_000, 0)
		expiredMono := func() time.Time { return start.Add(time.Second) }

		var removeCalled atomic.Bool
		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		removeSessionFile = func(target string) error {
			removeCalled.Store(true)
			return origRemove(target)
		}

		if removeVetoedSessionFile(p, expiredMono, start) {
			t.Fatal("expected removeVetoedSessionFile to return false when deadline expired")
		}
		if removeCalled.Load() {
			t.Fatal("expired deadline still invoked removeSessionFile")
		}
		if _, err := os.Lstat(p); err != nil {
			t.Fatalf("file removed despite expired deadline: %v", err)
		}

		// When clock advances past holdDeadline during <hash> removal, .execution is
		// skipped inside the expired hold and verified lock-free after unlock.
		base := newFileMemory(t)
		var clock atomic.Int64
		clock.Store(start.UnixNano())
		mono := func() time.Time { return time.Unix(0, clock.Load()) }
		prefix := base.name("claude", "slow-hash-remove")
		execPath := executionPath(prefix)
		base.Remember("claude", "slow-hash-remove", 2)
		m2cWriteExact(t, base, "claude", "slow-hash-remove", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 2, ExecutionID: m2cExecID(64),
		})
		var execRemoveCalled atomic.Bool
		removeSessionFile = func(target string) error {
			if target == prefix {
				err := origRemove(target)
				clock.Store(start.Add(hookLockBudget + 10*time.Millisecond).UnixNano())
				return err
			}
			if target == execPath {
				execRemoveCalled.Store(true)
			}
			return origRemove(target)
		}
		mf := fileMemory{dir: base.dir, now: mono, mono: mono, restrict: base.restrict}
		var observed []string
		if failed := mf.forgetEvidenceObserved("claude", "slow-hash-remove", 2, start.Add(DefaultDeadline), true, func(leftover string) {
			observed = append(observed, leftover)
		}); failed != "" {
			t.Fatalf("expected marker write success, got failed=%q", failed)
		}
		if execRemoveCalled.Load() {
			t.Fatal("expired hold still attempted removeSessionFile on .execution")
		}
		if !slices.Equal(observed, []string{execPath}) {
			t.Fatalf("observed=%v, want [%s]", observed, execPath)
		}
	})

	t.Run("newer generation preserved with zero leftover and OFF unaffected", func(t *testing.T) {
		base := newFileMemory(t)
		frozen := time.Unix(1_700_000_000, 0)
		mono := func() time.Time { return frozen }
		mf := fileMemory{dir: base.dir, now: mono, mono: mono, restrict: base.restrict}

		// Newer generation G3 must not be removed or reported when ending G2.
		base.Remember("claude", "newer", 3)
		m2cWriteExact(t, base, "claude", "newer", sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook,
			Generation: 3, ExecutionID: m2cExecID(65),
		})
		var observed []string
		if failed := mf.forgetEvidenceObserved("claude", "newer", 2, frozen.Add(DefaultDeadline), true, func(p string) {
			observed = append(observed, p)
		}); failed != "" {
			t.Fatalf("unexpected marker failure: %q", failed)
		}
		if len(observed) != 0 {
			t.Fatalf("newer generation must not emit cleanup leftover: %v", observed)
		}
		if got := base.Recall("claude", "newer"); got != 3 {
			t.Fatalf("newer <hash> was removed: got G%d", got)
		}
		if rec, ok := m2cReadExact(t, base, "claude", "newer"); !ok || rec.Generation != 3 {
			t.Fatalf("newer .execution was removed: ok=%t rec=%+v", ok, rec)
		}

		// Succession OFF emits zero leftover observations even when remove fails.
		base.Remember("claude", "off-s", 2)
		origRemove := removeSessionFile
		t.Cleanup(func() { removeSessionFile = origRemove })
		removeSessionFile = func(string) error { return errors.New("remove failed") }
		observed = nil
		if failed := mf.forgetEvidenceObserved("claude", "off-s", 2, frozen.Add(DefaultDeadline), false, func(p string) {
			observed = append(observed, p)
		}); failed != "" {
			t.Fatalf("unexpected OFF marker failure: %q", failed)
		}
		if len(observed) != 0 {
			t.Fatalf("OFF mode must not emit cleanup leftovers: %v", observed)
		}
	})
}

func TestHookFailureTimeoutInterface(t *testing.T) {
	var timeout interface{ Timeout() bool }
	if !errors.As(ErrSessionsLocked, &timeout) || !timeout.Timeout() {
		t.Fatalf("ErrSessionsLocked must satisfy Timeout() == true")
	}
	if failNoPaths.Timeout() {
		t.Fatalf("non-lock hookFailure must satisfy Timeout() == false")
	}
	if got := failureText(failSessionsLock); got != string(failSessionsLock) {
		t.Fatalf("failureText(failSessionsLock) = %q, want %q (not generic timeout)", got, string(failSessionsLock))
	}
}

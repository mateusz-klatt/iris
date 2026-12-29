package hook

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"testing/synctest"
	"time"

	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// M2e transition rows for the shim CAS. The full table, one test per row, is in
// internal/binding/succession_test.go.
//
//	Row 3 competing writers and OriginHook mismatch: TestAdvanceShimEvidenceAdmitsMatchingChild.
//	Row 4 local veto, including an exact-record rename failure: TestAdvanceShimEvidenceKeepsPredecessor.
//	Row 6 late end markers and safe cleanup: TestAdvanceShimEvidenceHonorsEndedFloor.

const shimClient = "claude"
const shimSession = "native-session"

type shimClock struct{ at time.Time }

func (c *shimClock) now() time.Time { return c.at }

func newShimPublisher(t *testing.T) (*Sessions, *shimClock) {
	t.Helper()
	return newShimPublisherWith(t, nil, nil)
}

func newShimPublisherWith(t *testing.T, evidenceClock func() time.Time, recordWait func(time.Duration) <-chan time.Time) (*Sessions, *shimClock) {
	t.Helper()
	clock := &shimClock{at: time.Unix(1_800_000_000, 0).UTC()}
	if evidenceClock == nil {
		evidenceClock = clock.now
	}
	s := NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), evidenceClock, recordWait)
	s.memory.now = clock.now
	s.memory.pause = func(d time.Duration) { clock.at = clock.at.Add(d) }
	s.SetPublicationGuards(func(context.Context) bool { return true }, func() bool { return true })
	if err := s.Protect(); err != nil {
		t.Fatal(err)
	}
	return s, clock
}

func shimPair(gen int, id string) sessionproof.Pair {
	return sessionproof.Pair{Generation: gen, ExecutionID: id}
}

func hookShimRecord(prior sessionproof.Pair) sessionproof.Record {
	return sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: prior.Generation, ExecutionID: prior.ExecutionID}
}

func advanceHookSuccessor(s *Sessions, ctx context.Context, client, session string, prior, child sessionproof.Pair, genFloor, endedFloor int, hookWinner bool) (bool, bool, bool, int, int, error) {
	return s.AdvanceShimEvidence(ctx, client, session, hookShimRecord(prior), child, genFloor, endedFloor, prior.Generation, hookWinner)
}

func writeShimPredecessor(t *testing.T, s *Sessions, gen int, id string) string {
	t.Helper()
	rec := sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: gen, ExecutionID: id}
	path := writeTestExecutionRecord(t, s.memory, shimClient, shimSession, rec)
	if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte(strconv.Itoa(gen)+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	return path
}

func writeShimRecord(t *testing.T, s *Sessions, rec sessionproof.Record) {
	t.Helper()
	writeTestExecutionRecord(t, s.memory, shimClient, shimSession, rec)
}

func ageShimFile(t *testing.T, clock *shimClock, path string) {
	t.Helper()
	old := clock.at.Add(-memoryAge - time.Hour)
	if err := os.Chtimes(path, old, old); err != nil {
		t.Fatal(err)
	}
}

func readShimRecord(t *testing.T, path string) sessionproof.Record {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	rec, err := sessionproof.DecodeRecord(raw)
	if err != nil {
		t.Fatal(err)
	}
	return rec
}

func assertShimVeto(t *testing.T, admitted, veto, observed bool, err error) {
	t.Helper()
	if admitted || !veto || observed || err != nil {
		t.Fatalf("got admitted %t veto %t observed %t err %v, want a local veto", admitted, veto, observed, err)
	}
}

func TestAdvanceShimEvidenceRejectsBeforeLock(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	cases := []struct {
		name    string
		client  string
		session string
		prior   sessionproof.Pair
		child   sessionproof.Pair
		hook    bool
		enabled func(context.Context) bool
		parent  func() bool
	}{
		{name: "empty session", client: shimClient, prior: shimPair(2, prior), child: shimPair(3, child)},
		{name: "empty client", client: "", session: shimSession, prior: shimPair(2, prior), child: shimPair(3, child)},
		{name: "bad predecessor", client: shimClient, session: shimSession, prior: shimPair(0, prior), child: shimPair(3, child)},
		{name: "bad successor", client: shimClient, session: shimSession, prior: shimPair(2, prior), child: shimPair(3, "ex_no")},
		{name: "generation gap", client: shimClient, session: shimSession, prior: shimPair(2, prior), child: shimPair(4, child)},
		{name: "hook winner reuses the predecessor", client: shimClient, session: shimSession, prior: shimPair(2, prior), child: shimPair(3, prior), hook: true},
		{name: "succession off", client: shimClient, session: shimSession, prior: shimPair(2, prior), child: shimPair(3, child), enabled: func(context.Context) bool { return false }, parent: func() bool { return true }},
		{name: "parent dead", client: shimClient, session: shimSession, prior: shimPair(2, prior), child: shimPair(3, child), enabled: func(context.Context) bool { return true }, parent: func() bool { return false }},
		{name: "succession guard unset", client: shimClient, session: shimSession, prior: shimPair(2, prior), child: shimPair(3, child), parent: func() bool { return true }},
		{name: "parent guard unset", client: shimClient, session: shimSession, prior: shimPair(2, prior), child: shimPair(3, child), enabled: func(context.Context) bool { return true }},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			s := NewSessions(filepath.Join(t.TempDir(), "hub.token"))
			s.SetPublicationGuards(tc.enabled, tc.parent)
			admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), tc.client, tc.session, tc.prior, tc.child, 0, 0, tc.hook)
			assertShimVeto(t, admitted, veto, observed, err)
			if _, statErr := os.Stat(s.memory.dir); !os.IsNotExist(statErr) {
				t.Fatalf("veto created the sessions directory: %v", statErr)
			}
		})
	}
	t.Run("cancelled context", func(t *testing.T) {
		s := NewSessions(filepath.Join(t.TempDir(), "hub.token"))
		s.SetPublicationGuards(func(context.Context) bool { return true }, func() bool { return true })
		ctx, cancel := context.WithCancel(context.Background())
		cancel()
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, ctx, shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if _, statErr := os.Stat(s.memory.dir); !os.IsNotExist(statErr) {
			t.Fatalf("cancelled publication created the directory: %v", statErr)
		}
	})
	t.Run("same execution id", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, prior), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if _, statErr := os.Stat(executionPath(s.memory.name(shimClient, shimSession))); !os.IsNotExist(statErr) {
			t.Fatalf("rejected successor wrote an exact record: %v", statErr)
		}
	})
	t.Run("directory failure", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		blocker := filepath.Join(t.TempDir(), "not-dir")
		if err := os.WriteFile(blocker, []byte("x"), 0o600); err != nil {
			t.Fatal(err)
		}
		s.memory.dir = blocker
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if err == nil || admitted || veto || observed {
			t.Fatalf("directory failure = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
	})
	t.Run("exact-record temp cannot be protected", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		n := 0
		s.memory.restrict = func(string) error {
			n++
			if n == 1 {
				return nil
			}
			return errors.New("protect")
		}
		_, _, _, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if err == nil || !strings.Contains(err.Error(), "protect") {
			t.Fatalf("protect error = %v", err)
		}
	})
	t.Run("generation temp cannot be protected", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		n := 0
		s.memory.restrict = func(string) error {
			n++
			if n < 3 {
				return nil
			}
			return errors.New("protect hash")
		}
		_, _, _, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if err == nil || !strings.Contains(err.Error(), "protect hash") {
			t.Fatalf("second protect error = %v", err)
		}
	})
}

func TestAdvanceShimEvidencePublishesPredecessor(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	t.Run("hookless child", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 2, 0, false)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("publish = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		rec := readShimRecord(t, executionPath(s.memory.name(shimClient, shimSession)))
		if rec.Origin != sessionproof.OriginShim || rec.Generation != 3 || rec.ExecutionID != child || rec.PriorGeneration != 2 || rec.PriorExecutionID != prior {
			t.Fatalf("published record = %+v", rec)
		}
		gen, err := ReadGeneration(s.memory.name(shimClient, shimSession))
		if err != nil || gen != 3 {
			t.Fatalf("generation = %d, %v", gen, err)
		}
	})
	t.Run("hook winner", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, true)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("hook winner = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		rec := readShimRecord(t, executionPath(s.memory.name(shimClient, shimSession)))
		if rec.Origin != sessionproof.OriginHook || rec.Generation != 3 || rec.ExecutionID != child || rec.PriorExecutionID != "" || rec.PriorGeneration != 0 {
			t.Fatalf("hook winner record = %+v", rec)
		}
	})
	t.Run("absent generation file", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeTestExecutionRecord(t, s.memory, shimClient, shimSession, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: prior,
		})
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("absent hash = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		if gen, err := ReadGeneration(s.memory.name(shimClient, shimSession)); err != nil || gen != 3 {
			t.Fatalf("generation = %d, %v", gen, err)
		}
	})
}

func TestAdvanceShimEvidenceAdmitsMatchingChild(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	other := testExecutionID("c")
	orig := publishSessionFile
	t.Cleanup(func() { publishSessionFile = orig })
	publishSessionFile = func(string, string, time.Time, bool, func() time.Time, func(time.Duration)) error {
		t.Fatal("matching evidence was rewritten")
		return nil
	}
	t.Run("origin shim", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child,
			PriorGeneration: 2, PriorExecutionID: prior,
		})
		if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		before, err := os.ReadFile(executionPath(s.memory.name(shimClient, shimSession)))
		if err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 3, 0, false)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("admit = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		after, err := os.ReadFile(executionPath(s.memory.name(shimClient, shimSession)))
		if err != nil || string(after) != string(before) {
			t.Fatalf("record changed: %s", after)
		}
	})
	t.Run("origin hook winner", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 3, ExecutionID: child})
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, true)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("hook admit = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
	})
	t.Run("hookless origin hook", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		path := writeTestExecutionRecord(t, s.memory, shimClient, shimSession, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 3, ExecutionID: child,
		})
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		after, err := os.ReadFile(path)
		if err != nil || string(after) != string(before) {
			t.Fatalf("hookless origin hook was rewritten: %s", after)
		}
	})
	t.Run("same generation different id", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: other,
			PriorGeneration: 2, PriorExecutionID: prior,
		})
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("shim lineage names another predecessor", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child,
			PriorGeneration: 2, PriorExecutionID: other,
		})
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("generation file is ahead of the child", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child,
			PriorGeneration: 2, PriorExecutionID: prior,
		})
		if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("4\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("attempt floor is ahead of the child", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child,
			PriorGeneration: 2, PriorExecutionID: prior,
		})
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 4, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
}

func TestAdvanceShimEvidenceKeepsPredecessor(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	t.Run("exact record rename fails", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		path := writeShimPredecessor(t, s, 2, prior)
		before, err := os.ReadFile(path)
		if err != nil {
			t.Fatal(err)
		}
		hashBefore, err := os.ReadFile(s.memory.name(shimClient, shimSession))
		if err != nil {
			t.Fatal(err)
		}
		orig := publishSessionFile
		t.Cleanup(func() { publishSessionFile = orig })
		publishSessionFile = func(oldpath, newpath string, deadline time.Time, required bool, now func() time.Time, pause func(time.Duration)) error {
			if strings.HasSuffix(newpath, ".execution") {
				return errors.New("sharing")
			}
			t.Fatal("generation file was replaced after the exact record failed")
			return orig(oldpath, newpath, deadline, required, now, pause)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		after, err := os.ReadFile(path)
		if err != nil || string(after) != string(before) {
			t.Fatalf("predecessor record = %s, %v", after, err)
		}
		hashAfter, err := os.ReadFile(s.memory.name(shimClient, shimSession))
		if err != nil || string(hashAfter) != string(hashBefore) {
			t.Fatalf("generation file = %s, %v", hashAfter, err)
		}
	})
	t.Run("no predecessor record", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("2\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("generation file is ahead of the predecessor", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if gen, err := ReadGeneration(s.memory.name(shimClient, shimSession)); err != nil || gen != 3 {
			t.Fatalf("ahead generation changed: %d %v", gen, err)
		}
	})
	t.Run("attempt floor is ahead of the predecessor", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 3, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("damaged exact record", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		path := executionPath(s.memory.name(shimClient, shimSession))
		if err := os.WriteFile(path, []byte("{"), 0o600); err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		raw, err := os.ReadFile(path)
		if err != nil || string(raw) != "{" {
			t.Fatalf("damaged record = %s, %v", raw, err)
		}
	})
	t.Run("damaged generation file", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("nope\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("damaged end marker", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		if err := os.WriteFile(s.memory.name(shimClient, shimSession)+".ended", []byte("nope\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("lock held past the budget", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		unlock, err := s.Lock(time.Minute)
		if err != nil {
			t.Fatal(err)
		}
		defer unlock()
		// The holder already has the lock. Retries advance the pinned clock, so the
		// budget ends without a wall-clock sleep.
		start := clock.at
		_, _, _, _, _, err = advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if !errors.Is(err, ErrSessionsLocked) {
			t.Fatalf("contended lock = %v", err)
		}
		if !clock.at.After(start) {
			t.Fatal("contended lock did not spend the pinned budget")
		}
	})
}

func TestAdvanceShimEvidenceAdmitsWhenGenerationFileStays(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	s, _ := newShimPublisherWith(t, nil, func(time.Duration) <-chan time.Time { return nil })
	writeShimPredecessor(t, s, 2, prior)
	orig := publishSessionFile
	t.Cleanup(func() { publishSessionFile = orig })
	publishSessionFile = func(oldpath, newpath string, deadline time.Time, required bool, now func() time.Time, pause func(time.Duration)) error {
		if strings.HasSuffix(newpath, ".execution") {
			return orig(oldpath, newpath, deadline, required, now, pause)
		}
		return errors.New("sharing")
	}
	admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	if !admitted || veto || !observed || err != nil {
		t.Fatalf("hash failure = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
	}
	rec := readShimRecord(t, executionPath(s.memory.name(shimClient, shimSession)))
	if rec.Origin != sessionproof.OriginShim || rec.ExecutionID != child || rec.Generation != 3 {
		t.Fatalf("exact record was not kept: %+v", rec)
	}
	if gen, err := ReadGeneration(s.memory.name(shimClient, shimSession)); err != nil || gen != 2 {
		t.Fatalf("generation file = %d, %v", gen, err)
	}
	obs, err := ReadRecentObservations(s.tokenPath, 10)
	if err != nil || len(obs) != 1 || obs[0].Error != SessionEvidenceWriteFailed+" at "+s.memory.name(shimClient, shimSession) {
		t.Fatalf("observations = %+v, %v", obs, err)
	}
}

func TestAdvanceShimEvidenceHonorsEndedFloor(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	writeEnded := func(t *testing.T, s *Sessions, gen int) string {
		t.Helper()
		path := s.memory.name(shimClient, shimSession) + ".ended"
		if err := os.WriteFile(path, []byte(strconv.Itoa(gen)+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		return path
	}
	t.Run("marker at the predecessor", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		path := writeEnded(t, s, 2)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("end marker = %v", statErr)
		}
	})
	t.Run("marker at the successor", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		writeEnded(t, s, 3)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("attempt floor", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 2, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("fresh marker below the predecessor stays", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		path := writeEnded(t, s, 1)
		// The sessions clock sits ahead of the wall clock, so a new file looks aged
		// until its mtime is the sessions clock.
		if err := os.Chtimes(path, clock.at, clock.at); err != nil {
			t.Fatal(err)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("fresh marker = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "1\n" {
			t.Fatalf("fresh marker = %s, %v", raw, err)
		}
	})
	t.Run("aged marker below the predecessor is removed", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		path := writeEnded(t, s, 1)
		ageShimFile(t, clock, path)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("cleanup = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		if _, statErr := os.Stat(path); !os.IsNotExist(statErr) {
			t.Fatalf("aged marker = %v", statErr)
		}
		rec := readShimRecord(t, executionPath(s.memory.name(shimClient, shimSession)))
		if rec.ExecutionID != child {
			t.Fatalf("record after cleanup = %+v", rec)
		}
	})
	t.Run("aged marker stays when the generation file is inside it", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		writeTestExecutionRecord(t, s.memory, shimClient, shimSession, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 4, ExecutionID: prior,
		})
		hash := s.memory.name(shimClient, shimSession)
		if err := os.WriteFile(hash, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		path := writeEnded(t, s, 1)
		ageShimFile(t, clock, path)
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(4, prior), shimPair(5, child), 0, 0, false)
		if !admitted || veto || observed || err != nil {
			t.Fatalf("kept marker = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "1\n" {
			t.Fatalf("marker inside the generation = %s, %v", raw, err)
		}
	})
	t.Run("aged marker stays when the record is already ended", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child,
			PriorGeneration: 2, PriorExecutionID: prior,
		})
		path := writeEnded(t, s, 2)
		ageShimFile(t, clock, path)
		// The attempt's predecessor is generation 4, so the marker is below it, but the
		// stored shim record names a predecessor the marker already ended.
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(4, testExecutionID("d")), shimPair(5, testExecutionID("e")), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if _, statErr := os.Stat(path); statErr != nil {
			t.Fatalf("ended record lost its marker: %v", statErr)
		}
	})
	t.Run("cleanup error leaves the predecessor", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		exec := writeShimPredecessor(t, s, 2, prior)
		before, err := os.ReadFile(exec)
		if err != nil {
			t.Fatal(err)
		}
		path := writeEnded(t, s, 1)
		ageShimFile(t, clock, path)
		orig := removeSessionFile
		t.Cleanup(func() { removeSessionFile = orig })
		removeSessionFile = func(name string) error {
			if strings.HasSuffix(name, ".ended") {
				return errors.New("busy marker")
			}
			return orig(name)
		}
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		if err == nil || !strings.Contains(err.Error(), "busy marker") || !admitted || veto || observed {
			t.Fatalf("cleanup = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
		}
		rec := readShimRecord(t, exec)
		if rec.ExecutionID != child || rec.Generation != 3 {
			t.Fatalf("publication did not finish before cleanup: %+v", rec)
		}
		if raw, err := os.ReadFile(path); err != nil || string(raw) != "1\n" {
			t.Fatalf("marker = %s %v", raw, err)
		}
		if string(before) == "" {
			t.Fatal("predecessor fixture was empty")
		}
	})
}

func TestAdvanceShimEvidenceRechecksGuardsUnderTheLock(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	t.Run("succession turns off", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		n := 0
		s.SetPublicationGuards(func(context.Context) bool {
			n++
			return n == 1
		}, func() bool { return true })
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		rec := readShimRecord(t, executionPath(s.memory.name(shimClient, shimSession)))
		if rec.ExecutionID != prior || rec.Origin != sessionproof.OriginHook {
			t.Fatalf("off under the lock published %+v", rec)
		}
	})
	t.Run("parent dies", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		n := 0
		s.SetPublicationGuards(func(context.Context) bool { return true }, func() bool {
			n++
			return n == 1
		})
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
	t.Run("context cancelled while the parent is checked", func(t *testing.T) {
		s, _ := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		ctx, cancel := context.WithCancel(t.Context())
		n := 0
		s.SetPublicationGuards(func(context.Context) bool { return true }, func() bool {
			n++
			if n >= 2 {
				cancel()
			}
			return true
		})
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, ctx, shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
	})
}

func TestAdvanceShimEvidenceDeadlineDuringRead(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	for _, tc := range []struct {
		name   string
		suffix string
	}{
		{name: "end marker", suffix: ".ended"},
		{name: "generation file"},
		{name: "exact record", suffix: ".execution"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock := newShimPublisher(t)
			path := writeShimPredecessor(t, s, 2, prior)
			before, err := os.ReadFile(path)
			if err != nil {
				t.Fatal(err)
			}
			prefix := s.memory.name(shimClient, shimSession)
			if err := os.WriteFile(prefix+".ended", []byte("1\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			expireShimOnEvidenceOpen(t, clock, prefix+tc.suffix)
			admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
			if !errors.Is(err, os.ErrDeadlineExceeded) || admitted || veto || observed {
				t.Fatalf("%s read = admitted %t veto %t observed %t err %v", tc.name, admitted, veto, observed, err)
			}
			after, err := os.ReadFile(path)
			if err != nil || string(after) != string(before) {
				t.Fatalf("%s rewrote the predecessor: %s", tc.name, after)
			}
		})
	}
}

// expireShimOnEvidenceOpen advances the hold clock when the selected open returns.
func expireShimOnEvidenceOpen(t *testing.T, clock *shimClock, path string) {
	t.Helper()
	if strings.HasSuffix(path, ".execution") {
		open := exactRecordOpen
		t.Cleanup(func() { exactRecordOpen = open })
		exactRecordOpen = func(name string, id exactRecordID) (*os.File, error) {
			f, err := open(name, id)
			if name == path && err == nil {
				clock.at = clock.at.Add(time.Second)
			}
			return f, err
		}
		return
	}
	open := generationFileOpen
	t.Cleanup(func() { generationFileOpen = open })
	generationFileOpen = func(name string) (*os.File, error) {
		f, err := open(name)
		if name == path && err == nil {
			clock.at = clock.at.Add(time.Second)
		}
		return f, err
	}
}

func TestAdvanceShimEvidenceMatchingChildCleanupErrorDoesNotAdmit(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	s, clock := newShimPublisher(t)
	writeShimRecord(t, s, sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child,
		PriorGeneration: 2, PriorExecutionID: prior,
	})
	if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ended := s.memory.name(shimClient, shimSession) + ".ended"
	if err := os.WriteFile(ended, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageShimFile(t, clock, ended)
	orig := removeSessionFile
	t.Cleanup(func() { removeSessionFile = orig })
	removeSessionFile = func(name string) error {
		if strings.HasSuffix(name, ".ended") {
			return errors.New("busy marker")
		}
		return orig(name)
	}
	admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	if err == nil || !strings.Contains(err.Error(), "busy marker") || admitted || veto || observed {
		t.Fatalf("matching cleanup = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
	}
	if raw, err := os.ReadFile(ended); err != nil || string(raw) != "1\n" {
		t.Fatalf("marker = %s %v", raw, err)
	}
}

func TestAdvanceShimEvidencePartialReadKeepsFloors(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	s, clock := newShimPublisher(t)
	path := writeShimPredecessor(t, s, 2, prior)
	if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("3\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(s.memory.name(shimClient, shimSession)+".ended", []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	expireShimOnEvidenceOpen(t, clock, path)
	admitted, veto, observed, gen, end, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	if !errors.Is(err, os.ErrDeadlineExceeded) || admitted || veto || observed || gen != 3 || end != 1 {
		t.Fatalf("partial read = admitted %t veto %t observed %t gen %d end %d err %v", admitted, veto, observed, gen, end, err)
	}
}

func TestAdvanceShimEvidenceSharingVetoKeepsAgedEnd(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	s, clock := newShimPublisher(t)
	exec := writeShimPredecessor(t, s, 2, prior)
	before, err := os.ReadFile(exec)
	if err != nil {
		t.Fatal(err)
	}
	ended := s.memory.name(shimClient, shimSession) + ".ended"
	if err := os.WriteFile(ended, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	ageShimFile(t, clock, ended)
	orig := publishSessionFile
	t.Cleanup(func() { publishSessionFile = orig })
	publishSessionFile = func(oldpath, newpath string, deadline time.Time, required bool, now func() time.Time, pause func(time.Duration)) error {
		if strings.HasSuffix(newpath, ".execution") {
			return errors.New("sharing violation")
		}
		return orig(oldpath, newpath, deadline, required, now, pause)
	}
	admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	assertShimVeto(t, admitted, veto, observed, err)
	raw, readErr := os.ReadFile(ended)
	if readErr != nil || string(raw) != "1\n" {
		t.Fatalf("sharing veto removed the end marker: %s %v", raw, readErr)
	}
	after, err := os.ReadFile(exec)
	if err != nil || string(after) != string(before) {
		t.Fatalf("sharing veto published the successor: %s", after)
	}
}

func TestAdvanceShimEvidenceVetoReturnsFloorsAndKeepsEnded(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	other := testExecutionID("c")
	writeAgedEnd := func(t *testing.T, s *Sessions, clock *shimClock) string {
		t.Helper()
		path := s.memory.name(shimClient, shimSession) + ".ended"
		if err := os.WriteFile(path, []byte("1\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ageShimFile(t, clock, path)
		return path
	}
	t.Run("generation moved during the attempt", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		writeShimPredecessor(t, s, 2, prior)
		if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ended := writeAgedEnd(t, s, clock)
		admitted, veto, observed, gen, end, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if gen != 3 || end != 1 {
			t.Fatalf("floors = generation %d ended %d, want 3 and 1", gen, end)
		}
		if raw, err := os.ReadFile(ended); err != nil || string(raw) != "1\n" {
			t.Fatalf("veto removed the end marker: %s %v", raw, err)
		}
	})
	t.Run("unrelated fork", func(t *testing.T) {
		s, clock := newShimPublisher(t)
		writeShimRecord(t, s, sessionproof.Record{
			Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: other,
			PriorGeneration: 2, PriorExecutionID: prior,
		})
		if err := os.WriteFile(s.memory.name(shimClient, shimSession), []byte("3\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		ended := writeAgedEnd(t, s, clock)
		admitted, veto, observed, gen, end, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if gen != 3 || end != 1 {
			t.Fatalf("fork floors = generation %d ended %d", gen, end)
		}
		if _, statErr := os.Stat(ended); statErr != nil {
			t.Fatalf("fork veto removed the end marker: %v", statErr)
		}
	})
}

func TestAdvanceShimEvidenceBoundsTheGuardToTheHold(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		prior := testExecutionID("a")
		child := testExecutionID("b")
		frozen := time.Now()
		s, _ := newShimPublisherWith(t, func() time.Time { return frozen }, nil)
		writeShimPredecessor(t, s, 2, prior)
		var calls int
		s.SetPublicationGuards(func(ctx context.Context) bool {
			calls++
			if calls == 1 {
				return true
			}
			deadline, ok := ctx.Deadline()
			if !ok || !deadline.Equal(frozen.Add(hookLockBudget)) {
				t.Errorf("under-lock guard deadline = %s (present %t), want %s", deadline, ok, frozen.Add(hookLockBudget))
			}
			return false
		}, func() bool { return true })
		ctx, cancel := context.WithTimeout(t.Context(), time.Hour)
		defer cancel()
		admitted, veto, observed, _, _, err := advanceHookSuccessor(s, ctx, shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
		assertShimVeto(t, admitted, veto, observed, err)
		if calls != 2 {
			t.Fatalf("publication guard called %d times, want before and during the hold", calls)
		}
	})
}

func TestAdvanceShimEvidenceGuardDeadlineBeforeRead(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	s, clock := newShimPublisher(t)
	path := writeShimPredecessor(t, s, 2, prior)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	// lockAcquire reads the wall clock to timestamp the granted lock after its
	// last acquisition check. Expire the hold there, before the second guard.
	s.memory.now = func() time.Time {
		stamp := clock.at
		clock.at = stamp.Add(time.Second)
		return stamp
	}
	s.memory.pause = nil
	read := readShimPublication
	t.Cleanup(func() { readShimPublication = read })
	readShimPublication = func(m fileMemory, prefix string, deadline time.Time) (sessionproof.Snapshot, bool, error) {
		t.Error("read evidence after the guard deadline")
		return read(m, prefix, deadline)
	}
	var guards int
	s.SetPublicationGuards(func(context.Context) bool {
		guards++
		return true
	}, func() bool { return true })
	admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	if !errors.Is(err, os.ErrDeadlineExceeded) || admitted || veto || observed || guards != 1 {
		t.Fatalf("guard deadline = admitted %t veto %t observed %t err %v guards %d", admitted, veto, observed, err, guards)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("predecessor = %s %v", after, err)
	}
}

func TestAdvanceShimEvidenceMatchingChildHonorsDeadline(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	const (
		duringExact = "during exact record"
		atAdmission = "at admission check"
		atReturn    = "at the return"
		afterReturn = "after the return"
	)
	for _, phase := range []string{duringExact, atAdmission, atReturn, afterReturn} {
		t.Run(phase, func(t *testing.T) {
			s, clock := newShimPublisher(t)
			writeShimRecord(t, s, sessionproof.Record{
				Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3, ExecutionID: child,
				PriorGeneration: 2, PriorExecutionID: prior,
			})
			prefix := s.memory.name(shimClient, shimSession)
			if err := os.WriteFile(prefix, []byte("3\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			ended := prefix + ".ended"
			switch phase {
			case duringExact:
				expireShimOnEvidenceOpen(t, clock, executionPath(prefix))
			case atAdmission:
				read := readShimPublication
				t.Cleanup(func() { readShimPublication = read })
				readShimPublication = func(m fileMemory, prefix string, deadline time.Time) (sessionproof.Snapshot, bool, error) {
					snap, expired, err := read(m, prefix, deadline)
					if err == nil {
						clock.at = clock.at.Add(time.Second)
					}
					return snap, expired, err
				}
			case atReturn:
				if err := os.WriteFile(ended, []byte("1\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				ageShimFile(t, clock, ended)
				remove := removeSessionFile
				t.Cleanup(func() { removeSessionFile = remove })
				removeSessionFile = func(name string) error {
					err := remove(name)
					if name == ended && err == nil {
						clock.at = clock.at.Add(time.Second)
					}
					return err
				}
			}
			admitted, veto, observed, gen, end, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
			if phase == afterReturn {
				clock.at = clock.at.Add(time.Second)
				if !admitted || veto || observed || err != nil {
					t.Fatalf("admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
				}
				return
			}
			if !errors.Is(err, os.ErrDeadlineExceeded) || admitted || veto || observed || gen != 3 {
				t.Fatalf("admitted %t veto %t observed %t gen %d end %d err %v", admitted, veto, observed, gen, end, err)
			}
			if phase == atReturn {
				if _, err := os.Stat(ended); end != 1 || !errors.Is(err, os.ErrNotExist) {
					t.Fatalf("marker cleanup end floor = %d, stat error %v", end, err)
				}
			}
		})
	}
}

func TestDecideShimAdvanceRejectsUnusableEvidence(t *testing.T) {
	prior := shimPair(2, testExecutionID("a"))
	child := shimPair(3, testExecutionID("b"))
	base := sessionproof.Snapshot{
		GenerationState: sessionproof.FileAbsent,
		RecordState:     sessionproof.FileValid,
		EndedState:      sessionproof.FileAbsent,
		Record:          sessionproof.Record{Origin: sessionproof.OriginHook, Generation: 2, ExecutionID: prior.ExecutionID},
	}
	skipped := base
	skipped.GenerationState = sessionproof.FileSkipped
	if publish, admit := decideShimAdvance(skipped, hookShimRecord(prior), child, 0, 0, prior.Generation, false); publish || admit {
		t.Fatalf("skipped generation = publish %t admit %t", publish, admit)
	}
	hookWithPrior := sessionproof.Snapshot{
		GenerationState: sessionproof.FileAbsent,
		RecordState:     sessionproof.FileValid,
		EndedState:      sessionproof.FileAbsent,
		Record: sessionproof.Record{
			Origin: sessionproof.OriginHook, Generation: 3, ExecutionID: child.ExecutionID, PriorGeneration: 2, PriorExecutionID: prior.ExecutionID,
		},
	}
	if publish, admit := decideShimAdvance(hookWithPrior, hookShimRecord(prior), child, 0, 0, prior.Generation, true); publish || admit {
		t.Fatalf("hook record with a predecessor = publish %t admit %t", publish, admit)
	}
	priorOnly := hookWithPrior
	priorOnly.Record.PriorGeneration = 0
	if publish, admit := decideShimAdvance(priorOnly, hookShimRecord(prior), child, 0, 0, prior.Generation, true); publish || admit {
		t.Fatalf("hook record with a prior id = publish %t admit %t", publish, admit)
	}
	endedOnly := base
	endedOnly.Record.PriorExecutionID = prior.ExecutionID
	if publish, admit := decideShimAdvance(endedOnly, hookShimRecord(prior), child, 0, 0, prior.Generation, false); publish || admit {
		t.Fatalf("predecessor with a prior id = publish %t admit %t", publish, admit)
	}
	if shimCleanupAllowed(sessionproof.Snapshot{Ended: 1, EndedState: sessionproof.FileValid, RecordState: sessionproof.FileValid, Record: base.Record}, false, 2) {
		t.Fatal("a fresh marker was eligible for cleanup")
	}
	genOnly := base
	genOnly.Record.PriorGeneration = 1
	if publish, admit := decideShimAdvance(genOnly, hookShimRecord(prior), child, 0, 0, prior.Generation, false); publish || admit {
		t.Fatalf("predecessor with a prior generation = publish %t admit %t", publish, admit)
	}
	aged := sessionproof.Snapshot{
		Ended: 1, EndedState: sessionproof.FileValid, Generation: 1, GenerationState: sessionproof.FileValid,
		RecordState: sessionproof.FileValid, Record: base.Record,
	}
	if shimCleanupAllowed(aged, true, 4) {
		t.Fatal("cleanup would delete a generation inside the end marker")
	}
}

// A hook that runs on HookMemory leaves its proof where the Sessions reads it, and measures the
// evidence budget on the Sessions' clock: one that has already run out leaves no proof.
func TestHookMemorySharesTheSessionsDirectoryAndClock(t *testing.T) {
	now := time.Now()
	s := NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), func() time.Time { return now }, nil)
	s.HookMemory().Remember("claude", "s", 3)
	if generation, ended, err := s.RecallBindingGeneration("claude", "s"); err != nil || generation != 3 || ended != 0 {
		t.Fatalf("recalled G%d ended=%d err=%v, want G3", generation, ended, err)
	}
	start := now
	step := NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), func() time.Time { now = now.Add(time.Second); return now }, nil)
	memory := step.HookMemory().(fileMemory)
	unlock, err := memory.lockAcquire(memory.fullHold(time.Time{}))
	if err == nil {
		unlock()
	}
	if !errors.Is(err, failSessionsLock) || !now.After(start) {
		t.Fatalf("lock past its budget on the Sessions' clock: %v, clock moved %v", err, now.Sub(start))
	}
}

func TestAdvanceShimEvidenceKeepsEarlierLineageAndEndFloor(t *testing.T) {
	prior := sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 2,
		ExecutionID: testExecutionID("b"), PriorGeneration: 1, PriorExecutionID: testExecutionID("a"),
	}
	child := shimPair(3, testExecutionID("c"))
	for _, name := range []string{"advance", "conflicting earlier link", "late ancestor end"} {
		t.Run(name, func(t *testing.T) {
			s, _ := newShimPublisher(t)
			record := prior
			if name == "conflicting earlier link" {
				record.PriorExecutionID = testExecutionID("d")
			}
			writeShimRecord(t, s, record)
			prefix := s.memory.name(shimClient, shimSession)
			if name == "late ancestor end" {
				if err := os.WriteFile(prefix+".ended", []byte("1\n"), 0600); err != nil {
					t.Fatal(err)
				}
			}
			admitted, veto, obs, _, ended, err := s.AdvanceShimEvidence(t.Context(), shimClient, shimSession, prior, child, 0, 0, 1, false)
			got := readShimRecord(t, executionPath(prefix))
			if name == "advance" {
				if !admitted || veto || obs || err != nil || got != shimChildRecord(prior.Pair(), child, false) {
					t.Fatalf("advance from shim evidence %+v: admitted %t, veto %t, observed %t, error %v", got, admitted, veto, obs, err)
				}
				return
			}
			assertShimVeto(t, admitted, veto, obs, err)
			if got != record || (name == "late ancestor end" && ended != 1) {
				t.Fatalf("veto did not retain evidence: %+v and end floor %d", got, ended)
			}
		})
	}
}

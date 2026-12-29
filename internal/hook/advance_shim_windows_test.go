//go:build windows

package hook

import (
	"os"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"golang.org/x/sys/windows"
)

// holdSessionFile keeps path open without FILE_SHARE_DELETE. A POSIX rename of
// that path fails immediately when the publication is optional.
func holdSessionFile(t *testing.T, path string) *os.File {
	t.Helper()
	ptr, err := windows.UTF16PtrFromString(path)
	if err != nil {
		t.Fatal(err)
	}
	handle, err := windows.CreateFile(ptr, windows.GENERIC_READ, windows.FILE_SHARE_READ|windows.FILE_SHARE_WRITE, nil, windows.OPEN_EXISTING, windows.FILE_ATTRIBUTE_NORMAL, 0)
	if err != nil {
		t.Fatal(err)
	}
	return os.NewFile(uintptr(handle), path)
}

func TestAdvanceShimEvidenceWindowsHeldExecutionVetoesWithoutSleep(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	s, clock := newShimPublisher(t)
	var pauses []time.Duration
	s.memory.pause = func(d time.Duration) {
		pauses = append(pauses, d)
		clock.at = clock.at.Add(d)
	}
	path := writeShimPredecessor(t, s, 2, prior)
	before, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	held := holdSessionFile(t, path)
	admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	assertShimVeto(t, admitted, veto, observed, err)
	if len(pauses) != 0 {
		t.Fatalf("optional rename slept: %v", pauses)
	}
	after, err := os.ReadFile(path)
	if err != nil || string(after) != string(before) {
		t.Fatalf("held record = %s, %v", after, err)
	}
	if err := held.Close(); err != nil {
		t.Fatal(err)
	}
	admitted, veto, observed, _, _, err = advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	if !admitted || veto || observed || err != nil {
		t.Fatalf("retry after close = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
	}
	rec := readShimRecord(t, path)
	if rec.Origin != sessionproof.OriginShim || rec.ExecutionID != child || rec.Generation != 3 {
		t.Fatalf("retry record = %+v", rec)
	}
}

func TestAdvanceShimEvidenceWindowsHeldGenerationStillAdmits(t *testing.T) {
	prior := testExecutionID("a")
	child := testExecutionID("b")
	s, clock := newShimPublisherWith(t, nil, func(time.Duration) <-chan time.Time { return nil })
	var pauses []time.Duration
	s.memory.pause = func(d time.Duration) {
		pauses = append(pauses, d)
		clock.at = clock.at.Add(d)
	}
	writeShimPredecessor(t, s, 2, prior)
	hash := s.memory.name(shimClient, shimSession)
	held := holdSessionFile(t, hash)
	defer func() { _ = held.Close() }()
	admitted, veto, observed, _, _, err := advanceHookSuccessor(s, t.Context(), shimClient, shimSession, shimPair(2, prior), shimPair(3, child), 0, 0, false)
	if !admitted || veto || !observed || err != nil {
		t.Fatalf("held generation = admitted %t veto %t observed %t err %v", admitted, veto, observed, err)
	}
	if len(pauses) != 0 {
		t.Fatalf("optional generation rename slept: %v", pauses)
	}
	rec := readShimRecord(t, executionPath(hash))
	if rec.Origin != sessionproof.OriginShim || rec.ExecutionID != child || rec.Generation != 3 || rec.PriorExecutionID != prior {
		t.Fatalf("exact record = %+v", rec)
	}
	if gen, err := ReadGeneration(hash); err != nil || gen != 2 {
		t.Fatalf("generation file = %d, %v", gen, err)
	}
	obs, err := ReadRecentObservations(s.tokenPath, 10)
	if err != nil || len(obs) != 1 || obs[0].Error != SessionEvidenceWriteFailed+" at "+hash {
		t.Fatalf("observations = %+v, %v", obs, err)
	}
}

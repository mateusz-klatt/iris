package hook

import (
	"sync"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

// shellRun is what the reconcile's worker shares with the hook while it runs: the worktree, when it
// chose a full status, whether a receipt pinned it, the index in which it found no submodule, and
// its status's Attempt. The hook reads them for the worktree's breaker (ADR 018) when the
// deadline passes, as the worker may still be waiting for git.
type shellRun struct {
	mu           sync.Mutex
	repo         gitinfo.Repo
	full         time.Time // by the Runner's clock; zero while the status is not a full one
	fullPinned   bool
	noSubmodules string // names the index that it listed, if that has no submodule
	attempt      gitinfo.Attempt
	// aside takes a write from the worker. The hook makes it while the worker goes on, so a slow
	// disk does not hold the snapshot.
	aside chan func()
}

func (s *shellRun) setRepo(repo gitinfo.Repo) { s.mu.Lock(); s.repo = repo; s.mu.Unlock() }

// setFull keeps the time and reason of the first choice to run a full status.
func (s *shellRun) setFull(at time.Time, pinned bool) {
	s.mu.Lock()
	if s.full.IsZero() {
		s.full, s.fullPinned = at, pinned
	}
	s.mu.Unlock()
}

// shellScopeUnknown is what a reduced reconcile records when it sends nothing because the index
// changed between its reads, or it or its gitlinks could not be read whole. Like a status past
// its budget, it only skips that one reconciliation; once the budget has passed, settle records
// shellOverBudget instead. The text names only the index and stays as written, because saved
// failures in hook-failures.log are graded by this exact text.
const shellScopeUnknown = "reduced snapshot not taken: the index could not be read as one generation"

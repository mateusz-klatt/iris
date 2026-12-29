package hook

import (
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"sort"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// A worktree's breaker (ADR 018 decision 4) is a hint for which status a shell reconcile runs:
// full, or reduced, which leaves tracked edits inside submodules out. It trips when a full
// status that started with at least half the budget is still running at the reconcile's own
// deadline. The worktree then runs reduced. After a cooldown a full status is due again. tryFull
// runs it beside a reduced one. Where no hook has time for that, reducedDue lets a hook before a command
// run it in place of a reduced one. Either is booked before it starts, with twice the cooldown up to
// breakerCap, as if it had failed. If the booking cannot be written, neither starts. A success
// ends the trip.
//
// It is a scheduling hint, not a ledger. Hooks that run at once read and replace it in no
// particular order, so two failures can count as one doubling and a late writer can replace a
// newer result. Neither changes what a snapshot says, because each states the scope it ran with.
type breaker struct {
	V            int    `json:"v"`
	Worktree     string `json:"worktree"`
	Scope        string `json:"scope"`
	Reason       string `json:"reason"`
	TrippedMS    int64  `json:"tripped_ms"`
	NextFullMS   int64  `json:"next_full_ms"`
	CooldownMS   int64  `json:"cooldown_ms"`
	LastFullOKMS int64  `json:"last_full_ok_ms"`
	// WaitingMS is since when hooks after a command have found a full status due and not tried it.
	// New notes are written separately. Keep reading the inline field left by older hooks.
	WaitingMS int64 `json:"waiting_ms,omitempty"`
	// NoSubmodules names the index that a hook listed last without finding a submodule in it.
	NoSubmodules string `json:"no_submodules,omitempty"`
}

const (
	scopeFull    = "full"
	scopeReduced = "reduced"
	breakerFirst = 60 * time.Second
	breakerCap   = 10 * time.Minute
)

// scopeMemory keeps what a reduced reconcile needs between hook processes: whether a hub takes
// reduced snapshots, and each worktree's breaker. fileMemory has it. Without it a hook runs
// full scope, as before.
type scopeMemory interface {
	Capable(hub string) bool
	SetCapable(hub string, capable bool)
	Breaker(worktree string) (breaker, bool)
	SetBreaker(worktree string, b breaker) error
	FullDueSince(worktree string, b breaker) int64
	NoteFullDue(worktree string, b breaker, at time.Time)
}

// capability and breakerFile are the files beside the session entries, named by a digest of
// the hub URL or the worktree so that neither appears in a file name.
func (m fileMemory) capability(hub string) string {
	return filepath.Join(m.dir, "capability-"+digest(hub))
}
func (m fileMemory) breakerFile(worktree string) string {
	return filepath.Join(m.dir, "breaker-"+digest(worktree))
}

func digest(s string) string {
	sum := sha256.Sum256([]byte(s))
	return hex.EncodeToString(sum[:16])
}

func (m fileMemory) Capable(hub string) bool { return m.read(m.capability(hub)) == "shell_scope" }

// SetCapable is best effort: a lost write costs one registration before the next reduced
// snapshot, or one refused request after a rollback. A hub that is known to take them is not written
// down again, because every hook that registers comes here, and on Windows a write takes about a
// millisecond.
func (m fileMemory) SetCapable(hub string, capable bool) {
	m.timings.BeginLocal(hubclient.LocalState)
	defer m.timings.EndLocal(hubclient.LocalState)
	switch {
	case !capable:
		_ = os.Remove(m.capability(hub))
	case !m.Capable(hub):
		_ = m.write(m.capability(hub), "shell_scope")
	}
}

// Breaker reads a worktree's breaker. A file that is missing, unreadable or not this version's
// is no breaker: the worktree runs full, as before.
func (m fileMemory) Breaker(worktree string) (breaker, bool) {
	m.timings.BeginLocal(hubclient.LocalState)
	defer m.timings.EndLocal(hubclient.LocalState)
	return readBreaker(m.breakerFile(worktree))
}

// breakerReadLimit bounds a breaker's file. Most of it is the worktree's path.
const breakerReadLimit = 64 << 10

// readBreaker does not keep another hook from replacing the file meanwhile, which os.ReadFile
// would on Windows.
func readBreaker(path string) (breaker, bool) {
	raw, err := readRegularBoundedBytesDeadline(path, breakerReadLimit, nil, time.Time{})
	var b breaker
	if err != nil || json.Unmarshal(raw, &b) != nil || b.V != 1 || (b.Scope != scopeFull && b.Scope != scopeReduced) {
		return breaker{}, false
	}
	return b, true
}

const waitingNoteSuffix = ".waiting"

// fullDueNote belongs to one trip and booking. A slow note can reach the disk after a reset
// or another booking, so it must have its own file and only count for the breaker it read.
type fullDueNote struct {
	TrippedMS    int64 `json:"tripped_ms"`
	NextFullMS   int64 `json:"next_full_ms"`
	CooldownMS   int64 `json:"cooldown_ms"`
	LastFullOKMS int64 `json:"last_full_ok_ms"`
	WaitingMS    int64 `json:"waiting_ms"`
}

func fullDueNoteFor(b breaker, waitingMS int64) fullDueNote {
	return fullDueNote{
		TrippedMS: b.TrippedMS, NextFullMS: b.NextFullMS, CooldownMS: b.CooldownMS,
		LastFullOKMS: b.LastFullOKMS, WaitingMS: waitingMS,
	}
}

func readFullDueSince(path string, b breaker) int64 {
	var note fullDueNote
	raw, err := readRegularBoundedBytesDeadline(path+waitingNoteSuffix, breakerReadLimit, nil, time.Time{})
	if err == nil && json.Unmarshal(raw, &note) == nil && note.WaitingMS != 0 && fullDueNoteFor(b, note.WaitingMS) == note {
		return note.WaitingMS
	}
	return b.WaitingMS
}

func (m fileMemory) FullDueSince(worktree string, b breaker) int64 {
	m.timings.BeginLocal(hubclient.LocalState)
	defer m.timings.EndLocal(hubclient.LocalState)
	return readFullDueSince(m.breakerFile(worktree), b)
}

func (m fileMemory) NoteFullDue(worktree string, b breaker, at time.Time) {
	m.timings.BeginLocal(hubclient.LocalState)
	defer m.timings.EndLocal(hubclient.LocalState)
	note := fullDueNoteFor(b, at.UnixMilli())
	raw, _ := json.Marshal(note)
	_ = m.write(m.breakerFile(worktree)+waitingNoteSuffix, string(raw))
}

// reducedAt is whether the breaker suggests reduced scope at now. A next try more than breakerCap
// away can only come from a clock that moved, and is not trusted.
func (b breaker) reducedAt(now time.Time) bool {
	return b.Scope == scopeReduced && b.NextFullMS <= now.Add(breakerCap).UnixMilli()
}

// indexName names one generation of an index in the breaker's file.
func indexName(id gitinfo.IndexID) string { return digest(fmt.Sprint(id)) }

// dueAt is whether the cooldown is over at now, so that the full status may be tried again.
func (b breaker) dueAt(now time.Time) bool {
	return b.Scope == scopeReduced && b.NextFullMS <= now.UnixMilli()
}

// insteadAt is whether a command that starts at now begins with the full status in place of the
// reduced one: hooks have found it due for breakerCap, and none had the time to try it.
func (b breaker) insteadAt(now time.Time) bool {
	return b.WaitingMS != 0 && b.WaitingMS <= now.Add(-breakerCap).UnixMilli()
}

// longer is the cooldown that follows one more full status that did not finish.
func (b breaker) longer() time.Duration {
	if b.Scope != scopeReduced || b.CooldownMS <= 0 {
		return breakerFirst
	}
	return min(2*time.Duration(b.CooldownMS)*time.Millisecond, breakerCap)
}

// booked is the breaker of a reduced worktree where a full status starts at now, as if it had failed
// already. Hooks that read it run reduced meanwhile, and no kind of failure needs a write.
func (b breaker) booked(now time.Time) breaker {
	cooldown := b.longer()
	b.CooldownMS, b.NextFullMS, b.WaitingMS = cooldown.Milliseconds(), now.Add(cooldown).UnixMilli(), 0
	return b
}

// ScopeHint is one worktree's breaker, as doctor reports it (ADR 018 decision 6).
type ScopeHint struct {
	Worktree string
	// Reduced says the breaker tripped and no full status has finished since. Suggested says a
	// command that starts now begins with a reduced status: always then, unless it is to run the full
	// one in its place or a clock that moved put the next try too far away. Due says the cooldown is
	// over, so the full status may be tried.
	Reduced, Suggested, Due bool
	// NoSubmodules says the index named no submodule when a hook listed it last. While it is the
	// same index, hooks run full there, even if reduced scope is suggested.
	NoSubmodules bool
	Reason       string
	// NextFull is when the full status of a reduced worktree may be tried again; zero when it is
	// full.
	NextFull time.Time
	// LastFullOK is when a full status that ended a trip finished; zero when none has. It is
	// written only then, so later full statuses do not move it.
	LastFullOK time.Time
}

// ScopeHints reads every worktree's breaker in the session memory beside the token file at
// tokenPath, sorted by worktree. A file a hook would not read is left out. A hook takes the
// suggestion only where its hub takes reduced snapshots, nothing in its environment points git
// elsewhere and the index exists, which only that hook can see.
func ScopeHints(tokenPath string, now time.Time) []ScopeHint {
	dir := filepath.Join(filepath.Dir(tokenPath), "sessions")
	entries, _ := os.ReadDir(dir) // a missing directory has no breakers
	var hints []ScopeHint
	for _, e := range entries {
		if !strings.HasPrefix(e.Name(), "breaker-") || strings.HasSuffix(e.Name(), waitingNoteSuffix) {
			continue
		}
		path := filepath.Join(dir, e.Name())
		b, ok := readBreaker(path)
		if !ok {
			continue
		}
		if b.dueAt(now) {
			b.WaitingMS = readFullDueSince(path, b)
		}
		hint := ScopeHint{Worktree: b.Worktree, Reduced: b.Scope == scopeReduced, Suggested: b.reducedAt(now) && !b.insteadAt(now), Due: b.dueAt(now), NoSubmodules: b.NoSubmodules != "", Reason: b.Reason}
		if hint.Reduced {
			hint.NextFull = time.UnixMilli(b.NextFullMS).UTC()
		}
		if b.LastFullOKMS > 0 {
			hint.LastFullOK = time.UnixMilli(b.LastFullOKMS).UTC()
		}
		hints = append(hints, hint)
	}
	sort.Slice(hints, func(i, j int) bool { return hints[i].Worktree < hints[j].Worktree })
	return hints
}

// SetBreaker replaces the breaker whole, through a temporary file and a rename, never in place.
// A caller booking a full try needs to know whether the write succeeded.
func (m fileMemory) SetBreaker(worktree string, b breaker) error {
	m.timings.BeginLocal(hubclient.LocalState)
	defer m.timings.EndLocal(hubclient.LocalState)
	raw, _ := json.Marshal(b) // strings and integers always encode
	return m.write(m.breakerFile(worktree), string(raw))
}

func (s *shellRun) read() (gitinfo.Repo, time.Time, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repo, s.full, s.fullPinned
}

func (s *shellRun) setNoSubmodules(index string) {
	s.mu.Lock()
	s.noSubmodules = index
	s.mu.Unlock()
}
func (s *shellRun) foundNoSubmodules() (index string) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.noSubmodules
}

// worktreeKey names a worktree for its breaker, by device and inode where they could be read.
func worktreeKey(repo gitinfo.Repo) string {
	if repo.WorktreeID != "" {
		return repo.WorktreeID
	}
	return repo.Worktree
}

func (r Runner) scopeMemory() (scopeMemory, bool) {
	m, ok := r.memory().(scopeMemory)
	return m, ok
}

// learnScope keeps what a registration answer says about reduced snapshots, for this hub.
func (r Runner) learnScope(capabilities []string) {
	if m, ok := r.scopeMemory(); ok {
		m.SetCapable(r.hubURL(), hubclient.ShellScopeCapable(capabilities))
	}
}

// gitOverride is whether the hook's environment points git at another repository or index than
// the one gitinfo found. Then the reads of a reduced snapshot would not be of that index, so the
// reconcile stays full. Only reducedDue asks, after scopeMemory found a memory, and the hook's
// memory comes from its environment, so Getenv is set here.
func (r Runner) gitOverride() bool {
	for _, key := range []string{"GIT_DIR", "GIT_WORK_TREE", "GIT_COMMON_DIR", "GIT_INDEX_FILE"} {
		if r.Getenv(key) != "" {
			return true
		}
	}
	return false
}

// reducedDue is whether this reconcile runs reduced: nothing overrides git's repository, the
// index exists, and either the receipt pins reduced scope or the breaker suggests it.
// If the index was known to have no submodules, only a receipt can make us check again.
//
// Where a full status is due, a hook after a command notes since when. It then tries the status when
// it has its answer, if there is time (tryFull). Once hooks have waited for that time for breakerCap,
// the next command begins with the full status in place of the reduced one. That costs a snapshot if
// the status doesn't fit. Without it, a worktree whose reduced reconcile leaves no time for a try
// would stay reduced for good. A hook after a command never does this: the hub compares only
// snapshots of one scope, so it would claim nothing for that command.
func (r Runner) reducedDue(ctx context.Context, ev Event, repo gitinfo.Repo, state *runState, run *shellRun, pinned bool) bool {
	m, ok := r.scopeMemory()
	if !ok || r.gitOverride() || repo.GitDir == "" {
		return false
	}
	// Without an index file there is no generation to read; git would take it as empty, and
	// the reduced snapshot does not rest on that.
	index := filepath.Join(repo.GitDir, "index")
	stat := r.statIndex
	if stat == nil {
		stat = os.Stat
	}
	if _, err := stat(index); err != nil {
		return false
	}
	key := worktreeKey(repo)
	b, _ := m.Breaker(key)
	now := r.now()
	switch {
	case !b.reducedAt(now) || (!pinned && r.withoutSubmodules(b, index)):
		return pinned
	case !b.dueAt(now):
		return true
	}
	if ev.Kind == KindPreTool {
		b.WaitingMS = m.FullDueSince(key, b)
		if !b.insteadAt(now) {
			return true
		}
		state.at("shell scope")
		if m.SetBreaker(key, b.booked(now)) != nil {
			return true
		}
		run.setFull(now, false)
		return false
	}
	// The after snapshot does not need the note. Read and update it beside the request.
	run.writeAside(ctx, func() {
		waiting := m.FullDueSince(key, b)
		// A note from after now can only come from a clock that moved.
		if waiting == 0 || waiting > now.UnixMilli() {
			m.NoteFullDue(key, b, now)
		}
	})
	return true
}

// withoutSubmodules is whether the index is the one that a hook has listed without finding a
// submodule. One that can't be read is not, and the reduced reconcile then runs full.
func (r Runner) withoutSubmodules(b breaker, index string) bool {
	if b.NoSubmodules == "" {
		return false
	}
	id, err := r.indexID(index)
	return err == nil && indexName(id) == b.NoSubmodules
}

// fullSucceeded returns a reduced worktree to full scope once a full status has finished in time.
// Git is done. Both reading the breaker and writing the reset can run beside the request.
func (r Runner) fullSucceeded(ctx context.Context, state *runState, repo gitinfo.Repo, run *shellRun) error {
	state.at("shell scope")
	if m, ok := r.scopeMemory(); ok && ctx.Err() == nil {
		at := r.now()
		run.writeAside(ctx, func() {
			if b, found := m.Breaker(worktreeKey(repo)); found && b.Scope == scopeReduced {
				setFullScope(m, repo, at, cmp.Or(run.foundNoSubmodules(), b.NoSubmodules))
			}
		})
	}
	return ctx.Err()
}

// setFullScope returns a worktree to full scope, where a full status finished at the given time. An
// index known to have no submodule stays named for the next trip.
func setFullScope(m scopeMemory, repo gitinfo.Repo, at time.Time, noSubmodules string) {
	_ = m.SetBreaker(worktreeKey(repo), breaker{V: 1, Worktree: repo.Worktree, Scope: scopeFull, LastFullOKMS: at.UnixMilli(), NoSubmodules: noSubmodules})
}

// tryReserve is what a try leaves of the hook's own deadline, so that its git is gone by then.
const tryReserve = 200 * time.Millisecond

// tryFull runs the full status of a reduced worktree once its cooldown is over, so that the
// worktree returns to full scope when it finishes (ADR 018 decision 4). The hook has its answer by
// now and gives it whatever happens here, at its own deadline at the latest. So a try that fails
// costs a command some time and never its snapshot.
//
// Only a hook after a command tries. Before a command it would be the command that waits, and
// whatever changed in the meantime would be taken for the command's. A hook that already ran a full
// status needs no try, and one that has to end has no time for it.
//
// A try needs at least half of the budget right before git starts, as a trip does. With less it stays
// due.
func (r Runner) tryFull(parent, ctx context.Context, budget time.Duration, ev Event, state *runState, run *shellRun) {
	m, ok := r.scopeMemory()
	repo, full, _ := run.read()
	if !ok || !full.IsZero() || ev.Kind == KindPreTool {
		return
	}
	defer func() {
		if recover() != nil {
			state.observe(string(failPanicShell))
		}
	}()
	end, _ := ctx.Deadline()
	if own, ok := parent.Deadline(); ok && own.Add(-tryReserve).Before(end) {
		end = own.Add(-tryReserve)
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	enough := func() bool { return ctx.Err() == nil && time.Until(end) >= budget/2 }
	if !enough() {
		return
	}
	key := worktreeKey(repo)
	b, _ := m.Breaker(key)
	now := r.now()
	if !b.dueAt(now) || !enough() {
		return
	}
	if m.SetBreaker(key, b.booked(now)) != nil {
		return
	}
	if !enough() {
		_ = m.SetBreaker(key, b) // the booking took the time, so the try is still due
		return
	}
	if _, err := r.status(ctx, repo.Worktree, gitinfo.FullScope, &gitinfo.Attempt{}); err == nil && ctx.Err() == nil {
		setFullScope(m, repo, r.now(), "") // no index is named: this hook found submodules or couldn't list them
	}
}

// tripIfSlow records a trip when the reconcile's own deadline passed, its parent not cancelled,
// while its full status was running, uncapped, with at least half the budget its own. Less than
// half means earlier stages took the budget, and git is then not the evidence. A hook that had listed
// the index itself and found no submodule needs no such half: its trip names that index, so the next
// hook has the whole budget for the status. A trip or a booking since this hook chose full scope
// already counts its failure: full statuses that ran at the same time and all failed are one trip,
// and reducedDue's booking is this hook's own. It runs before the hook returns, because the process
// exits right after. A write that stalls past the hook's own deadline is lost, and the output stays
// valid.
func (r Runner) tripIfSlow(parent, ctx context.Context, budget time.Duration, state *runState, run *shellRun) {
	stage, _ := state.snapshot()
	repo, full, pinned := run.read()
	listed := run.foundNoSubmodules()
	a := &run.attempt
	m, ok := r.scopeMemory()
	if !ok || !errors.Is(ctx.Err(), context.DeadlineExceeded) || parent.Err() != nil ||
		stage != "shell status" || full.IsZero() || !a.Started() || a.Ended() || a.Capped() || (listed == "" && a.Allowance() < budget/2) {
		return
	}
	key := worktreeKey(repo)
	previous, _ := m.Breaker(key)
	now := r.now()
	// A receipt can require a full status before a recovery try is due. Its
	// timeout leaves the existing cooldown in place. A full fallback after
	// listing an index with no submodules was chosen independently of a full receipt.
	if pinned && previous.reducedAt(now) && !previous.dueAt(now) {
		return
	}
	// Both leave their cooldown before NextFullMS. A time after now comes from a clock that moved.
	if at := previous.NextFullMS - previous.CooldownMS; full.UnixMilli() <= at && at <= now.UnixMilli() {
		return
	}
	cooldown := previous.longer()
	_ = m.SetBreaker(key, breaker{
		V: 1, Worktree: repo.Worktree, Scope: scopeReduced,
		Reason:    "a full git status passed its " + budget.String() + " budget",
		TrippedMS: now.UnixMilli(), NextFullMS: now.Add(cooldown).UnixMilli(), CooldownMS: cooldown.Milliseconds(),
		LastFullOKMS: previous.LastFullOKMS, NoSubmodules: cmp.Or(listed, previous.NoSubmodules),
	})
}

// isOlderHub is whether a scoped request was refused as a hub without the route refuses it:
// not_found from Iris, a bare 404 from a proxy in front of it, or bad_request.
func isOlderHub(err error) bool {
	var status *hubclient.StatusError
	return hubclient.IsCode(err, "not_found") || hubclient.IsCode(err, "bad_request") || (errors.As(err, &status) && status.Code == 404)
}

// scopedShellHub sends reduced snapshots on the scoped route (ADR 018). The hub client can; a
// hub from before the route answers not_found.
type scopedShellHub interface {
	ReconcileScoped(context.Context, hubclient.ScopedRequest) (hubclient.CheckResponse, error)
	ReconcileScopedSession(context.Context, hubclient.ScopedSessionRequest) (hubclient.ShellResponse, error)
}

// shell takes a snapshot in the receipt's scope when available. Otherwise the breaker guides
// the choice. The generation and exact Execution proof are checked before the request.
// fromGit says that err came from git rather than the hub.
func (r Runner) shell(ctx context.Context, hub shellHub, ev Event, repo gitinfo.Repo, state *runState, run *shellRun, call shellCall) (out hubclient.CheckResponse, fromGit bool, err error) {
	call.hasWitness = call.hasWitness && call.witness.matchesEvent(ev, repo)
	if scoped, ok := hub.(scopedShellHub); ok && (!call.hasWitness || call.witness.ScopeKey != "") &&
		r.reducedDue(ctx, ev, repo, state, run, call.hasWitness) {
		return r.shellReduced(ctx, scoped, hub, ev, repo, state, run, call)
	}
	return r.shellFull(ctx, hub, ev, repo, state, run, call)
}

// shellReduced reconciles in reduced scope (ADR 018). It sends nothing it cannot vouch for: the
// gitlink set and the status must have read one generation of the index, and a failed scoped
// call is never sent again on the plain route, which would read it as full. Where reduced scope
// cannot be used or would leave nothing out, it goes on in full scope.
func (r Runner) shellReduced(ctx context.Context, hub scopedShellHub, plain shellHub, ev Event, repo gitinfo.Repo, state *runState, run *shellRun, call shellCall) (out hubclient.CheckResponse, fromGit bool, err error) {
	m, _ := r.scopeMemory() // reducedDue found it
	attempt := call.attempt
	if !m.Capable(r.hubURL()) {
		// Whether this hub takes a reduced snapshot is not known yet. One registration says,
		// before anything is read; a worktree whose full status always times out learns it so.
		state.at("shell session")
		registered, _, err := r.registerWithAttempt(ctx, state, ev, repo, "shell session", attempt)
		if err != nil {
			return out, false, err
		}
		call.session = &registered
		if !hubclient.ShellScopeCapable(registered.Capabilities) {
			return r.shellFull(ctx, plain, ev, repo, state, run, call)
		}
	}
	state.at("shell scope")
	index := filepath.Join(repo.GitDir, "index")
	before, err := r.indexID(index)
	if err != nil {
		// Nothing can vouch for a reduced snapshot here, for example on FAT, which keeps no change time.
		return r.shellFull(ctx, plain, ev, repo, state, run, call)
	}
	set, err := r.gitlinks(ctx, repo.Worktree)
	if err != nil {
		return out, true, hookFailure(shellScopeUnknown)
	}
	if len(set) == 0 {
		// Without submodules both statuses look at the same files. The full one keeps this
		// snapshot comparable with the one before it, which a change of scope would not. The next
		// write of the breaker names this index, and while it stays the same, no hook lists it again.
		run.setNoSubmodules(indexName(before))
		return r.shellFull(ctx, plain, ev, repo, state, run, call)
	}
	state.at("shell status")
	taken, err := r.snapshot(ctx, state, &repo, gitinfo.ReducedScope, &run.attempt)
	if err != nil {
		return out, true, err
	}
	state.at("shell scope")
	if after, err := r.indexID(index); err != nil || after != before {
		return out, true, hookFailure(shellScopeUnknown)
	}
	// Up to 500 submodule paths and the status can still pass the hub's body limit. The hub then
	// answers too_large, the snapshot is lost, and the reconcile fails open like any hub error.
	scope := hubclient.Scope{Mode: "dirty", Submodules: set}
	scopeKey := "dirty:" + strings.Join(set, "\x00")
	if call.session == nil {
		state.at("shell session")
		res, callErr := r.reconcileScopedSession(ctx, state, hub, ev, repo, taken, scope, scopeKey, call)
		out, err = res.CheckResponse, callErr
		switch err {
		case nil:
			run.learnScope = func() { r.learnScope(res.Session.Capabilities) }
		case errShellNeedsRegistration:
			registered, _, regErr := r.registerWithAttempt(ctx, state, ev, repo, "shell session", attempt)
			if regErr != nil {
				return out, false, regErr
			}
			call.session = &registered
		}
	}
	if sess := call.session; sess != nil {
		if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
			return out, false, admitErr
		}
		r.learnScope(sess.Capabilities)
		kind, staged := r.shellEvidence(ctx, ev, repo, scopeKey, sess.ExecutionID, sess.Generation, taken, call)
		req := reconcileRequest(sess.ExecutionID, sess.Generation, kind, taken, repo)
		req.StagedVerified, req.StagedChanged = staged.verified, staged.changed
		state.at("shell reconcile")
		out, err = hub.ReconcileScoped(ctx, hubclient.ScopedRequest{ReconcileRequest: req, Scope: scope})
		if err == nil {
			if err = checkEndedRegistration(state, ev, r.memory(), attempt.endedFloor, sess.Generation); err != nil {
				return out, false, err
			}
			r.keepShellReceipt(ctx, state, ev, repo, scopeKey, *sess, taken)
		}
	}
	switch {
	case err == nil:
		return out, false, nil
	case attempt.vetoed:
		return out, false, err
	case isOlderHub(err):
		// The hub was rolled back or never had the route: forget the capability, send nothing.
		m.SetCapable(r.hubURL(), false)
		return out, false, err
	case isSupersededProcess(err):
		return out, false, err
	case hubclient.IsCode(err, "lost"):
		// The session's proof is repaired as a registration repairs it, carrying the same floors
		// and retry budget, and this snapshot is dropped.
		state.at("shell session")
		repairSess, _, rerr := r.registerWithAttempt(ctx, state, ev, repo, "shell session", attempt)
		if rerr != nil {
			return out, false, rerr
		}
		if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
			return out, false, admitErr
		}
		r.learnScope(repairSess.Capabilities)
		return hubclient.CheckResponse{}, false, nil
	}
	return out, false, err
}

// reconcileScopedSession is the one-call form of a reduced snapshot.
func (r Runner) reconcileScopedSession(ctx context.Context, state *runState, hub scopedShellHub, ev Event, repo gitinfo.Repo, snapshot map[string]string, scope hubclient.Scope, scopeKey string, call shellCall) (hubclient.ShellResponse, error) {
	sessionReq, err := r.shellSessionRequest(ctx, ev, repo, scopeKey, snapshot, call)
	if err != nil {
		return hubclient.ShellResponse{}, err
	}
	attempt := call.attempt
	res, err := hub.ReconcileScopedSession(ctx, hubclient.ScopedSessionRequest{ShellSessionRequest: sessionReq, Scope: scope})
	_, err = attempt.admitReply(ctx, res.Session, err, sessionReq.Generation == 0, false)
	if !attempt.vetoed {
		err = checkRestoreFloor(state, ev, attempt.mem, sessionReq.Generation, err)
	}
	if err != nil {
		return hubclient.ShellResponse{}, err
	}
	if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
		return hubclient.ShellResponse{}, admitErr
	}
	r.keepShellReceipt(ctx, state, ev, repo, scopeKey, res.Session, snapshot)
	return res, nil
}

// indexID and gitlinks read the index for a reduced snapshot, or the Runner's stand-ins.
func (r Runner) indexID(path string) (gitinfo.IndexID, error) {
	if r.IndexID != nil {
		return r.IndexID(path)
	}
	return gitinfo.ReadIndexID(path)
}

func (r Runner) gitlinks(ctx context.Context, root string) ([]string, error) {
	r.timings.BeginLocal(hubclient.LocalGitLinks)
	defer r.timings.EndLocal(hubclient.LocalGitLinks)
	if r.Gitlinks != nil {
		return r.Gitlinks(ctx, root)
	}
	return gitinfo.Gitlinks(ctx, root)
}

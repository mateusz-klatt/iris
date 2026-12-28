//go:build !windows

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
// runs it beside a reduced one, or, where there is no time for that, startFull once in place of a
// reduced one. Either is booked before it starts, with twice the cooldown up to breakerCap, as if
// it had failed. A success ends the trip.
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
	// FullNext asks the next hook to run full in place of reduced, once.
	FullNext bool `json:"full_next,omitempty"`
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
	SetBreaker(worktree string, b breaker)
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
// snapshot, or one refused request after a rollback.
func (m fileMemory) SetCapable(hub string, capable bool) {
	if !capable {
		_ = os.Remove(m.capability(hub))
		return
	}
	_ = m.write(m.capability(hub), "shell_scope") // best effort, as before: a lost write asks the hub again
}

// Breaker reads a worktree's breaker. A file that is missing, unreadable or not this version's
// is no breaker: the worktree runs full, as before.
func (m fileMemory) Breaker(worktree string) (breaker, bool) {
	return readBreaker(m.breakerFile(worktree))
}

func readBreaker(path string) (breaker, bool) {
	raw, err := os.ReadFile(path)
	var b breaker
	if err != nil || json.Unmarshal(raw, &b) != nil || b.V != 1 || (b.Scope != scopeFull && b.Scope != scopeReduced) {
		return breaker{}, false
	}
	return b, true
}

// reducedAt is whether a hook starting at now runs reduced by this breaker. A next try more than
// breakerCap away can only come from a clock that moved, and is not trusted.
func (b breaker) reducedAt(now time.Time) bool {
	return b.Scope == scopeReduced && !b.FullNext && b.NextFullMS <= now.Add(breakerCap).UnixMilli()
}

// indexName names one generation of an index in the breaker's file.
func indexName(id gitinfo.IndexID) string { return digest(fmt.Sprint(id)) }

// dueAt is whether the cooldown is over at now, so that the full status may be tried again.
func (b breaker) dueAt(now time.Time) bool {
	return b.Scope == scopeReduced && b.NextFullMS <= now.UnixMilli()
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
	b.CooldownMS, b.NextFullMS, b.FullNext = cooldown.Milliseconds(), now.Add(cooldown).UnixMilli(), false
	return b
}

// ScopeHint is one worktree's breaker, as doctor reports it (ADR 018 decision 6).
type ScopeHint struct {
	Worktree string
	// Reduced says the breaker tripped and no full status has finished since. Suggested says a
	// hook that starts now runs reduced: always then, unless the next one has to run full or a
	// clock that moved put the next try too far away. Due says the cooldown is over, so the full
	// status may be tried.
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
		if !strings.HasPrefix(e.Name(), "breaker-") {
			continue
		}
		b, ok := readBreaker(filepath.Join(dir, e.Name()))
		if !ok {
			continue
		}
		hint := ScopeHint{Worktree: b.Worktree, Reduced: b.Scope == scopeReduced, Suggested: b.reducedAt(now), Due: b.dueAt(now), NoSubmodules: b.NoSubmodules != "", Reason: b.Reason}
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
// It is best effort, as it always was.
func (m fileMemory) SetBreaker(worktree string, b breaker) {
	raw, _ := json.Marshal(b) // strings and integers always encode
	_ = m.write(m.breakerFile(worktree), string(raw))
}

func (s *shellRun) setReduced() { s.mu.Lock(); s.reduced = true; s.mu.Unlock() }
func (s *shellRun) read() (repo gitinfo.Repo, reduced bool, full time.Time) {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.repo, s.reduced, s.full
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
// index exists, and the worktree's breaker says reduced at this moment. Reduced scope leaves nothing
// out where there are no submodules, so an index that a hook has listed without finding one keeps
// the reconcile full.
func (r Runner) reducedDue(repo gitinfo.Repo) bool {
	m, ok := r.scopeMemory()
	if !ok || r.gitOverride() || repo.GitDir == "" {
		return false
	}
	// Without an index file there is no generation to read; git would take it as empty, and
	// the reduced snapshot does not rest on that.
	index := filepath.Join(repo.GitDir, "index")
	if _, err := os.Stat(index); err != nil {
		return false
	}
	b, ok := m.Breaker(worktreeKey(repo))
	if !ok || !b.reducedAt(r.now()) {
		return false
	}
	if b.NoSubmodules == "" {
		return true
	}
	id, _ := r.indexID(index) // one that can't be read matches no name, and the reduced reconcile says why
	return indexName(id) != b.NoSubmodules
}

// startFull notes that this hook runs a full status. When the breaker asked for one in place of a
// reduced status, the hook books it first, at the same moment as its choice of scope.
func (r Runner) startFull(state *runState, repo gitinfo.Repo, run *shellRun) {
	now := r.now()
	run.setFull(now)
	if m, ok := r.scopeMemory(); ok {
		if b, _ := m.Breaker(worktreeKey(repo)); b.FullNext {
			state.at("shell scope")
			m.SetBreaker(worktreeKey(repo), b.booked(now))
		}
	}
}

// fullSucceeded returns a reduced worktree to full scope once a full status has finished in time.
// It leaves the status stage first: git is done, so a deadline that passes during this write is
// not git's and must not trip the breaker again. A stalled reset can still finish, but the
// rest of the reconcile must stop if the budget expired while it was writing.
func (r Runner) fullSucceeded(ctx context.Context, state *runState, repo gitinfo.Repo, run *shellRun) error {
	state.at("shell scope")
	if m, ok := r.scopeMemory(); ok && ctx.Err() == nil {
		if b, found := m.Breaker(worktreeKey(repo)); found && b.Scope == scopeReduced {
			setFullScope(m, repo, r.now(), cmp.Or(run.foundNoSubmodules(), b.NoSubmodules))
		}
	}
	return ctx.Err()
}

// setFullScope returns a worktree to full scope, where a full status finished at the given time. An
// index known to have no submodule stays named for the next trip.
func setFullScope(m scopeMemory, repo gitinfo.Repo, at time.Time, noSubmodules string) {
	m.SetBreaker(worktreeKey(repo), breaker{V: 1, Worktree: repo.Worktree, Scope: scopeFull, LastFullOKMS: at.UnixMilli(), NoSubmodules: noSubmodules})
}

// tryReserve is what a try leaves of the hook's own deadline. At that deadline the hook would
// answer without the reconcile's result.
const tryReserve = 200 * time.Millisecond

// afterReduced is the worktree of a reduced reconcile that has ended after a command, and the
// memory that holds its breaker. Only there is a full status tried or asked for. Before a command it
// would be the command that waits, and whatever changed in the meantime would be taken for the
// command's. A hook that has to end has no time for it either.
func (r Runner) afterReduced(parent context.Context, ev Event, run *shellRun) (scopeMemory, gitinfo.Repo, bool) {
	m, ok := r.scopeMemory()
	repo, reduced, _ := run.read()
	return m, repo, ok && reduced && ev.Kind != KindPreTool && parent.Err() == nil
}

// tryFull runs the full status of a reduced worktree once its cooldown is over, so that the
// worktree returns to full scope when it finishes (ADR 018 decision 4). The caller holds the
// answer of a reconcile that has ended, and returns it whatever happens here. So a try that fails
// costs a command some time and never its snapshot.
//
// The hook waits until the try is over, git's end included. At the end of its time, git is killed.
// If that doesn't end the try either, as when a start of git or a write stalls, the answer goes
// first, tryReserve/2 before the hook's own deadline.
func (r Runner) tryFull(parent, ctx context.Context, budget time.Duration, ev Event, state *runState, run *shellRun, stop func()) {
	m, repo, ok := r.afterReduced(parent, ev, run)
	if !ok {
		return
	}
	after := r.after
	if after == nil {
		after = time.After
	}
	end, _ := ctx.Deadline()
	var answer <-chan time.Time
	if own, ok := parent.Deadline(); ok {
		answer = after(time.Until(own.Add(-tryReserve / 2)))
		if last := own.Add(-tryReserve); last.Before(end) {
			end = last
		}
	}
	ctx, cancel := context.WithDeadline(ctx, end)
	defer cancel()
	over := make(chan struct{})
	go func() {
		defer close(over)
		defer func() {
			if recover() != nil {
				state.observe(string(failPanicShell))
			}
		}()
		r.tryDue(ctx, m, repo, budget)
	}()
	select {
	case <-over:
		return
	case <-ctx.Done():
		go stop() // it waits for a start of git that is under way
	}
	select {
	case <-over:
	case <-answer:
	}
}

// tryDue is tryFull's work on the breaker. A try needs at least half of the budget when git
// starts, as a trip does. With less, git could fail because of what came before it.
func (r Runner) tryDue(ctx context.Context, m scopeMemory, repo gitinfo.Repo, budget time.Duration) {
	key := worktreeKey(repo)
	b, _ := m.Breaker(key)
	now := r.now()
	if !b.dueAt(now) || b.FullNext {
		return
	}
	end, _ := ctx.Deadline()
	enough := func() bool { return ctx.Err() == nil && time.Until(end) >= budget/2 }
	booked := enough()
	if booked {
		m.SetBreaker(key, b.booked(now))
		if enough() {
			if _, err := r.status(ctx, repo.Worktree, gitinfo.FullScope, &gitinfo.Attempt{}); err == nil && ctx.Err() == nil {
				setFullScope(m, repo, r.now(), "") // this hook ran reduced, so the index has submodules
			}
			return
		}
	}
	// Without a try it stays due. After breakerCap without one there may never be enough time here,
	// so the next hook runs the full status in place of the reduced one. That costs a snapshot if
	// the status doesn't fit.
	if overdue := b.dueAt(now.Add(-breakerCap)); overdue || booked {
		b.FullNext = overdue
		m.SetBreaker(key, b)
	}
}

// fullInstead is for a reduced reconcile that ran out of the budget itself. Its snapshot is lost, and
// there was no time for a try. So if one is due, the next hook runs the full status in place of the
// reduced one. A full status needs one git less, so it can fit where the reduced reconcile never
// does, and without this such a worktree would stay reduced for good.
func (r Runner) fullInstead(parent context.Context, ev Event, run *shellRun) {
	m, repo, ok := r.afterReduced(parent, ev, run)
	if !ok {
		return
	}
	if b, _ := m.Breaker(worktreeKey(repo)); b.dueAt(r.now()) {
		b.FullNext = true
		m.SetBreaker(worktreeKey(repo), b)
	}
}

// tripIfSlow records a trip when the reconcile's own deadline passed, its parent not cancelled,
// while its full status was running, uncapped, with at least half the budget its own. Less than
// half means earlier stages took the budget, and git is then not the evidence. A hook that had listed
// the index itself and found no submodule needs no such half: its trip names that index, so the next
// hook has the whole budget for the status. A trip or a booking since this hook chose full scope
// already counts its failure: full statuses that ran at the same time and all failed are one trip,
// and startFull's booking is this hook's own. It runs before the hook returns, because the process
// exits right after. A write that stalls past the hook's own deadline is lost, and the output stays
// valid.
func (r Runner) tripIfSlow(parent, ctx context.Context, budget time.Duration, state *runState, run *shellRun) {
	stage, _ := state.snapshot()
	repo, _, full := run.read()
	listed := run.foundNoSubmodules()
	a := &run.attempt
	m, ok := r.scopeMemory()
	if !ok || !errors.Is(ctx.Err(), context.DeadlineExceeded) || parent.Err() != nil ||
		stage != "shell status" || full.IsZero() || !a.Started() || a.Capped() || (listed == "" && a.Allowance() < budget/2) {
		return
	}
	key := worktreeKey(repo)
	previous, _ := m.Breaker(key)
	now := r.now()
	// Both leave their cooldown before NextFullMS. A time after now comes from a clock that moved.
	if at := previous.NextFullMS - previous.CooldownMS; full.UnixMilli() <= at && at <= now.UnixMilli() {
		return
	}
	cooldown := previous.longer()
	m.SetBreaker(key, breaker{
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

// shell reconciles a shell call with the hub: in reduced scope when the worktree's breaker says
// so and the hub can be sent a reduced snapshot, otherwise in full scope.
// fromGit says that err came from git rather than the hub.
func (r Runner) shell(ctx context.Context, hub shellHub, ev Event, repo gitinfo.Repo, state *runState, run *shellRun) (out hubclient.CheckResponse, fromGit bool, err error) {
	call := r.newShellCall(ctx, state, ev)
	if scoped, ok := hub.(scopedShellHub); ok && r.reducedDue(repo) {
		return r.shellReduced(ctx, scoped, hub, ev, repo, state, run, call)
	}
	return r.shellFull(ctx, hub, ev, repo, state, run, call)
}

// shellReduced reconciles in reduced scope (ADR 018). It sends nothing it cannot vouch for: the
// gitlink set and the status must have read one generation of the index, and a failed scoped
// call is never sent again on the plain route, which would read it as full. Where reduced scope
// cannot be used or would leave nothing out, it goes on in full scope.
func (r Runner) shellReduced(ctx context.Context, hub scopedShellHub, plain shellHub, ev Event, repo gitinfo.Repo, state *runState, run *shellRun, call shellCall) (out hubclient.CheckResponse, fromGit bool, err error) {
	run.setReduced()
	m, _ := r.scopeMemory() // reducedDue found it
	phase, attempt, witness, hasWitness := call.phase, call.attempt, call.witness, call.hasWitness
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
		return out, true, hookFailure(shellScopeUnknown)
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
	if sess := call.session; sess != nil {
		if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
			return out, false, admitErr
		}
		r.learnScope(sess.Capabilities)
		req := reconcileRequest(sess.ExecutionID, sess.Generation, phase, taken, repo)
		if phase == "after" {
			staged := r.verifyStagedAfter(ctx, ev, repo, scopeKey, sess.ExecutionID, sess.Generation, taken, witness, hasWitness)
			req.StagedVerified, req.StagedChanged = staged.verified, staged.changed
		}
		state.at("shell reconcile")
		out, err = hub.ReconcileScoped(ctx, hubclient.ScopedRequest{ReconcileRequest: req, Scope: scope})
		if err == nil {
			if err = checkEndedRegistration(state, ev, r.memory(), attempt.endedFloor, sess.Generation); err != nil {
				return out, false, err
			}
			if phase == "before" {
				r.recordShellWitness(ctx, ev, repo, scopeKey, sess.ExecutionID, sess.Generation, taken)
			}
		}
	} else {
		state.at("shell session")
		out, err = r.reconcileScopedSessionWithAttempt(ctx, state, hub, ev, repo, phase, taken, scope, scopeKey, attempt, witness, hasWitness)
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
func (r Runner) reconcileScopedSession(ctx context.Context, state *runState, hub scopedShellHub, ev Event, repo gitinfo.Repo, phase string, snapshot map[string]string, scope hubclient.Scope) (hubclient.CheckResponse, error) {
	return r.reconcileScopedSessionWithAttempt(ctx, state, hub, ev, repo, phase, snapshot, scope, "", nil, shellWitness{}, false)
}

func (r Runner) reconcileScopedSessionWithAttempt(ctx context.Context, state *runState, hub scopedShellHub, ev Event, repo gitinfo.Repo, phase string, snapshot map[string]string, scope hubclient.Scope, scopeKey string, attempt *registrationAttempt, witness shellWitness, hasWitness bool) (hubclient.CheckResponse, error) {
	if attempt == nil {
		attempt = r.newRegistrationAttempt(ctx, state, ev, "shell session")
	}
	sessionReq, hostErr := r.sessionReq(ev, repo)
	generation, endedThrough, err := attempt.preInspect(ctx, 0)
	if err != nil {
		return hubclient.CheckResponse{}, err
	}
	if hostErr != nil {
		return hubclient.CheckResponse{}, hostErr
	}
	req := hubclient.ScopedSessionRequest{
		ShellSessionRequest: hubclient.ShellSessionRequest{SessionRequest: sessionReq, Kind: phase, Status: snapshot},
		Scope:               scope,
	}
	req.SuccessionProof = attempt.successionEnabled
	attempt.sentGen = generation
	req.Generation = generation
	req.EndedThrough = endedThrough
	if req.Generation <= endedThrough {
		req.Generation = 0
	}
	if req.Generation == 0 {
		req.RetryGeneration = max(attempt.genFloor, endedThrough)
	}
	if phase == "after" {
		staged := r.verifyStagedAfter(ctx, ev, repo, scopeKey, exactExecutionID(attempt), req.Generation, snapshot, witness, hasWitness)
		req.StagedVerified, req.StagedChanged = staged.verified, staged.changed
	}
	res, err := hub.ReconcileScopedSession(ctx, req)
	_, err = attempt.admitReply(ctx, res.Session, err, req.Generation == 0, false)
	if !attempt.vetoed {
		err = checkRestoreFloor(state, ev, attempt.mem, req.Generation, err)
	}
	if err != nil {
		return hubclient.CheckResponse{}, err
	}
	if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
		return hubclient.CheckResponse{}, admitErr
	}
	r.answered(ctx, ev, res)
	if phase == "before" {
		r.recordShellWitness(ctx, ev, repo, scopeKey, res.Session.ExecutionID, res.Session.Generation, snapshot)
	}
	return res.CheckResponse, nil
}

// indexID and gitlinks read the index for a reduced snapshot, or the Runner's stand-ins.
func (r Runner) indexID(path string) (gitinfo.IndexID, error) {
	if r.IndexID != nil {
		return r.IndexID(path)
	}
	return gitinfo.ReadIndexID(path)
}

func (r Runner) gitlinks(ctx context.Context, root string) ([]string, error) {
	if r.Gitlinks != nil {
		return r.Gitlinks(ctx, root)
	}
	return gitinfo.Gitlinks(ctx, root)
}

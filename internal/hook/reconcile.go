package hook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"fmt"
	"net"
	neturl "net/url"
	"slices"
	"strconv"
	"strings"
	"sync/atomic"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// ReconcileDeadline bounds a shell reconcile against a hub on this machine, and
// RemoteReconcileDeadline one against a hub elsewhere. A reconcile makes several hub calls, and
// each hook is a new process that opens its own connection: across a network 300 ms went past
// routinely, leaving those commands' changes unclaimed (D3).
const (
	ReconcileDeadline       = 300 * time.Millisecond
	RemoteReconcileDeadline = time.Second
)

// shellBudget is the reconcile budget for a hub at url. Only a loopback address or localhost
// counts as this machine; a name that resolves to one is not looked up, so it gets the larger
// budget, which costs only time.
func shellBudget(url string) time.Duration {
	u, err := neturl.Parse(url)
	if err != nil || u.Hostname() == "" {
		return ReconcileDeadline
	}
	host := u.Hostname()
	if strings.EqualFold(host, "localhost") {
		return ReconcileDeadline
	}
	if ip := net.ParseIP(host); ip != nil && ip.IsLoopback() {
		return ReconcileDeadline
	}
	return RemoteReconcileDeadline
}

// shellLimit is the Runner's reconcile budget: ShellDeadline when set, else the configured hub's.
func (r Runner) shellLimit() time.Duration {
	if r.ShellDeadline > 0 {
		return r.ShellDeadline
	}
	return shellBudget(r.hubURL())
}

func (r Runner) hubURL() string {
	if r.profile == nil {
		return hubclient.DefaultHubURL
	}
	return r.profile.HubURL()
}

type shellHub interface {
	Reconcile(context.Context, hubclient.ReconcileRequest) (hubclient.CheckResponse, error)
}

// sessionShellHub can register the session and reconcile in one call, one round trip instead
// of two. The hub client always can; a hub from before it answers with an error.
type sessionShellHub interface {
	ReconcileSession(context.Context, hubclient.ShellSessionRequest) (hubclient.ShellResponse, error)
}

func shellEvent(ev Event) bool {
	return ev.ToolClass == ClassShell && (ev.Kind == KindPreTool || ev.Kind == KindPostTool || ev.Kind == KindPostToolFailure)
}

// reconcile checks what a shell or Code Mode call changed. It registers as an edit does, with the
// session's remembered generation, so it reattaches a recovering session with proof (D9, #55),
// and every way it fails open is recorded for doctor (D3, rule 6). Gap review A17.
func (r Runner) reconcile(ctx context.Context, ev Event, state *runState) Output {
	// Set the stage before clearance and the shell worker. Either deadline can
	// expire before the worker starts, and doctor needs to know which check was lost.
	state.at("shell repository")
	allow := Encode(ev, Decision{Action: ActionAllow})
	if ev.Kind == KindPreTool {
		// Invalidate first, in Run's worker and within its outer deadline. The
		// shell budget may be spent before its own worker gets to run.
		r.clearShellWitness(ctx, ev)
	}
	hub, ok := r.Hub.(shellHub)
	if !ok {
		return allow
	}
	parent, budget, run := ctx, r.shellLimit(), &shellRun{aside: make(chan func(), 3)}
	timeout := r.shellTimeout
	if timeout == nil {
		timeout = context.WithTimeout
	}
	ctx, cancel := timeout(ctx, budget)
	defer cancel()
	var git interface{ Stop() }
	if r.shellStopper == nil {
		ctx, git = gitinfo.WithStopper(ctx)
	} else {
		ctx, git = r.shellStopper(ctx)
	}
	// settle records only the first outcome. When the budget runs out, the git status or hub
	// call it interrupts fails too, and that failure is the budget's, not a broken hook's:
	// otherwise it could land first or overwrite the budget's entry, and doctor would call a
	// client silent for one slow git status. A later outcome returns only once the first is
	// recorded: Run reads the state as soon as reconcile returns, and the goroutine that took
	// the slot can be preempted before it records, which would lose doctor's entry.
	var settled atomic.Bool
	recorded := make(chan struct{})
	settle := func(err error, out Output) Output {
		if !settled.CompareAndSwap(false, true) {
			r.settlingAt(false)
			<-recorded
			return out
		}
		defer close(recorded)
		r.settlingAt(true)
		if mstage, merr := state.mandatoryStatus(context.DeadlineExceeded); merr != nil {
			state.at(mstage)
			err = merr
		} else if errors.Is(ctx.Err(), context.DeadlineExceeded) {
			err = hookFailure(shellOverBudget)
		}
		return state.fail(err, out)
	}
	// The worker publishes the output even if an optional write still has to finish.
	answer := state.answered
	writesDone := make(chan struct{})
	go func() {
		defer close(writesDone)
		for {
			var write func()
			select {
			case write = <-run.aside:
			case <-ctx.Done():
			}
			if write == nil || ctx.Err() != nil {
				return
			}
			func() {
				defer func() {
					if recover() != nil {
						state.observe(string(failPanicShell))
					}
				}()
				write()
			}()
		}
	}()
	// Close shellFinished when the snapshot worker returns, even if an optional write is pending
	// or the hook has already answered. Production leaves the field nil.
	finished := r.shellFinished
	if finished == nil {
		finished = make(chan struct{})
	}
	go func() {
		defer close(finished)
		defer close(run.aside)
		// Keep the same fail-open guarantee as the main hook, including dependency panics.
		defer func() {
			if recover() != nil {
				answer(settle(failPanicShell, allow))
			}
		}()
		var call shellCall
		if ev.Kind != KindPreTool {
			var err error
			call.witness, call.hasWitness, err = r.takeShellWitness(ctx, ev)
			if err != nil {
				state.lostShellReceipt(shellReceiptReadFailed)
			}
		}
		repo, err := r.repoFor(ev)
		if errors.Is(err, gitinfo.ErrNotRepo) {
			answer(allow) // outside a worktree there is no shell reconciliation (D3, rule 5)
			return
		}
		if err != nil {
			answer(settle(err, allow))
			return
		}
		run.setRepo(repo)
		// Only a post-tool shell hook on a client whose context reaches the model
		// uses the attention reply, so skip taking the sessions lock otherwise.
		wantAttention := ev.Kind == KindPostTool && carriesToolContext(ev.Client)
		var rev int64
		if wantAttention {
			rev = r.toldRevision(ctx, ev)
		}
		call.attempt = r.newRegistrationAttempt(ctx, state, ev, "shell session")
		out, fromGit, err := r.shell(ctx, hub, ev, repo, state, run, call)
		if fromGit {
			// A failed git status fails open without the hub's context.
			answer(settle(err, allow))
			return
		}
		if err == errEndedGeneration {
			decision := Decision{Action: ActionWarn, Context: endedSessionRefused}
			if ev.Kind == KindPreTool {
				decision = Decision{Action: ActionDeny, Reason: endedSessionRefused}
			}
			answer(settle(err, Encode(ev, decision)))
			return
		}
		if hubclient.IsCode(err, "lost") {
			// A recovering session without its proof or a superseded conversation must not run
			// unclaimed changes past it, as an edit may not. After the call, only a warning is possible.
			if ev.Kind == KindPreTool {
				reason := shellRefused
				if isSupersededProcess(err) {
					reason = shellSuperseded
				}
				answer(Encode(ev, Decision{Action: ActionDeny, Reason: reason}))
				return
			}
			warning := shellRecovering
			if isSupersededProcess(err) {
				warning = shellSupersededWarn
			}
			answer(settle(err, Encode(ev, Decision{Action: ActionWarn, Context: warning})))
			return
		}
		if err != nil {
			answer(settle(err, r.failOpen(state, ev, err, allow)))
			return
		}
		if out.Skipped > 0 {
			state.observe(reconcileSkippedObservation(out.AllowlistedSkipReason(), out.Skipped))
		}
		if n := out.TotalUnchecked(); n > 0 {
			state.observeCause(reconcileSkippedObservation(hubclient.SkipReasonUnusablePath, n), uncheckedCause(repo.Worktree, out.UncheckedPaths))
		}
		// After a command, the answer's attention is said as an edit's is (ADR 017, decision 6).
		note := ""
		if wantAttention && out.Attention != nil {
			note = r.attentionNote(ctx, ev, *out.Attention, false, rev)
		}
		switch {
		case out.Message != "":
			answer(Encode(ev, Decision{Action: ActionWarn, Context: strings.TrimSpace(out.Message + "\n" + note)}))
		case note != "":
			answer(Encode(ev, Decision{Action: ActionAllow, Context: note}))
		default:
			answer(allow)
		}
		if run.learnScope != nil {
			run.writeAside(ctx, run.learnScope)
		}
	}()
	select {
	case <-writesDone:
	case <-ctx.Done():
	}
	// An answer that is there counts, also one that came together with the end of the budget.
	out, answered := state.ready()
	if answered {
		r.tryFull(parent, ctx, budget, ev, state, run)
	} else {
		// The kill is sent from here before this shell path returns: left to os/exec's own
		// goroutine, it could come too late, and git would go on after the hook (ADR 018). This
		// return path does not wait for git to exit, so the hook keeps its deadline unless a start
		// stalls.
		git.Stop()
		var timeoutErr error = hookFailure(shellOverBudget)
		if mstage, merr := state.mandatoryStatus(context.DeadlineExceeded); merr != nil {
			state.at(mstage)
			timeoutErr = merr
		}
		out = settle(timeoutErr, allow)
	}
	r.tripIfSlow(parent, ctx, budget, state, run)
	return out
}

// settlingAt runs the Runner's settling seam, if a test set one.
func (r Runner) settlingAt(first bool) {
	if r.settling != nil {
		r.settling(first)
	}
}

// status runs git status in the given scope, or the Runner's stand-in for it.
func (r Runner) status(ctx context.Context, root string, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
	if r.timings != nil {
		phase := hubclient.LocalGitStatusStart
		active := true
		finish := func() {
			if active {
				r.timings.EndLocal(phase)
				active = false
			}
		}
		defer finish()
		a.ObserveProcess(func() {
			r.timings.SwitchLocal(phase, hubclient.LocalGitStatusRun)
			phase = hubclient.LocalGitStatusRun
		}, finish)
		r.timings.BeginLocal(phase)
	}
	if r.Status != nil {
		return r.Status(ctx, root, scope, a)
	}
	return gitinfo.StatusScope(ctx, root, scope, a)
}

// snapshot runs the status that a reconcile request reports, and makes repo's branch unknown when the
// worktree switched meanwhile. The branch was read before a status that can take seconds, and the
// hub records it for every claim in the checkout. A switch after this read can still be missed.
func (r Runner) snapshot(ctx context.Context, state *runState, repo *gitinfo.Repo, scope gitinfo.Scope, a *gitinfo.Attempt) (map[string]string, error) {
	taken, err := r.status(ctx, repo.Worktree, scope, a)
	if err != nil {
		return nil, err
	}
	// Git is done, so a deadline that passes from here on is not git's and trips no breaker.
	state.at("shell repository")
	find := r.Find
	if find == nil {
		find = gitinfo.Find
	}
	r.timings.BeginLocal(hubclient.LocalRepo)
	now, findErr := find(repo.Worktree)
	r.timings.EndLocal(hubclient.LocalRepo)
	if findErr != nil {
		repo.Branch = ""
		repo.HeadOID = ""
	} else {
		if now.Branch != repo.Branch {
			repo.Branch = ""
		}
		if now.HeadOID != repo.HeadOID {
			repo.HeadOID = ""
		}
	}
	return taken, nil
}

// shellCall is what one hook has for its shell reconcile, whichever scope that runs in.
type shellCall struct {
	attempt *registrationAttempt
	// witness is the receipt for the baseline the hook before the command sent.
	witness    shellWitness
	hasWitness bool
	// session is set once this hook has registered in a call of its own.
	session *hubclient.SessionResponse
}

// shellEvidence decides whether the snapshot can be compared once its scope and registration
// proof are known. A one-call request can use the session's generation when there is no
// exact Execution ID for that generation.
func (r Runner) shellEvidence(ctx context.Context, ev Event, repo gitinfo.Repo, scopeKey, executionID string, generation int, snapshot map[string]string, call shellCall) (string, stagedCheck) {
	if !call.hasWitness || call.witness.ScopeKey != scopeKey || !call.witness.fits(ev, repo, executionID, generation) {
		return "before", stagedCheck{}
	}
	staged := r.verifyStagedAfter(ctx, repo, snapshot, call.witness)
	return "after", staged
}

// keepShellReceipt runs only after a successful snapshot and its local admission checks.
// Shared checkouts can give the same answer as a saved baseline. A named foreign checkout
// can be ruled out when there is no worktree ID for the hub to resolve as an alias.
func (r Runner) keepShellReceipt(ctx context.Context, state *runState, ev Event, repo gitinfo.Repo, scopeKey string, sess hubclient.SessionResponse, snapshot map[string]string) {
	if ev.Kind != KindPreTool {
		return
	}
	if sess.Worktree != "" && repo.WorktreeID == "" && !gitinfo.SameWorktree(sess.Worktree, repo.Worktree) {
		return
	}
	if err := r.recordShellWitness(ctx, ev, repo, scopeKey, sess.ExecutionID, sess.Generation, snapshot); err != nil {
		state.lostShellReceipt(shellReceiptWriteFailed)
	}
}

// shellFull reconciles a shell call in full scope. A hub that can takes the snapshot in one
// call, which registers the session with its remembered generation and reconciles. Otherwise,
// and when that call is refused as an older hub would refuse it, the session registers as an
// edit's does, proof and its retry included, and reconciles in a second call. A hook that has
// registered already goes on with that session.
// fromGit says that err came from git status rather than the hub.
func (r Runner) shellFull(ctx context.Context, hub shellHub, ev Event, repo gitinfo.Repo, state *runState, run *shellRun, call shellCall) (out hubclient.CheckResponse, fromGit bool, err error) {
	run.setFull(r.now(), call.hasWitness && call.witness.ScopeKey == "")
	attempt := call.attempt
	var taken map[string]string
	var tookSnapshot bool
	if combined, ok := hub.(sessionShellHub); ok && call.session == nil {
		state.at("shell status")
		if taken, err = r.snapshot(ctx, state, &repo, gitinfo.FullScope, &run.attempt); err != nil {
			return out, true, err
		}
		tookSnapshot = true
		if err = r.fullSucceeded(ctx, state, repo, run); err != nil {
			return out, false, err
		}
		state.at("shell session")
		res, callErr := r.reconcileSession(ctx, state, combined, ev, repo, taken, call)
		out, err = res.CheckResponse, callErr
		if err == nil {
			run.learnScope = func() { r.learnScope(res.Session.Capabilities) }
		}
		// A lost answer may also be an older hub's to a request with no Execution, so the
		// separate calls decide; they handle a real loss as an edit does. A local veto never falls back.
		if err != errShellNeedsRegistration && (err == nil || attempt.vetoed || isSupersededProcess(err) ||
			(!hubclient.IsCode(err, "lost") && !hubclient.IsCode(err, "bad_request") && !hubclient.IsCode(err, "not_found"))) {
			return out, false, err
		}
	}
	if call.session == nil {
		state.at("shell session")
		registered, _, err := r.registerWithAttempt(ctx, state, ev, repo, "shell session", attempt)
		if err != nil {
			return out, false, err
		}
		call.session = &registered
	}
	sess := call.session
	if !tookSnapshot {
		state.at("shell status")
		if taken, err = r.snapshot(ctx, state, &repo, gitinfo.FullScope, &run.attempt); err != nil {
			return out, true, err
		}
		if err = r.fullSucceeded(ctx, state, repo, run); err != nil {
			return out, false, err
		}
	}
	if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
		return out, false, admitErr
	}
	r.learnScope(sess.Capabilities)
	kind, staged := r.shellEvidence(ctx, ev, repo, "", sess.ExecutionID, sess.Generation, taken, call)
	req := reconcileRequest(sess.ExecutionID, sess.Generation, kind, taken, repo)
	req.StagedVerified, req.StagedChanged = staged.verified, staged.changed
	state.at("shell reconcile")
	out, err = hub.Reconcile(ctx, req)
	if err == nil {
		if err = checkEndedRegistration(state, ev, r.memory(), attempt.endedFloor, sess.Generation); err != nil {
			return out, false, err
		}
		r.keepShellReceipt(ctx, state, ev, repo, "", *sess, taken)
	}
	return out, false, err
}

var errShellNeedsRegistration = errors.New("shell receipt needs separate registration")

// shellSessionRequest builds either combined request. If local proof trails the receipt,
// a separate registration must confirm the Execution ID and generation before comparing.
func (r Runner) shellSessionRequest(ctx context.Context, ev Event, repo gitinfo.Repo, scopeKey string, snapshot map[string]string, call shellCall) (hubclient.ShellSessionRequest, error) {
	attempt := call.attempt
	sessionReq, hostErr := r.sessionReq(ev, repo)
	generation, endedThrough, err := attempt.preInspect(ctx, 0)
	if err != nil {
		return hubclient.ShellSessionRequest{}, err
	}
	if hostErr != nil {
		return hubclient.ShellSessionRequest{}, hostErr
	}
	req := hubclient.ShellSessionRequest{SessionRequest: sessionReq, Status: snapshot}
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
	if call.hasWitness && call.witness.ScopeKey == scopeKey &&
		call.witness.Generation > endedThrough && req.Generation < call.witness.Generation {
		return hubclient.ShellSessionRequest{}, errShellNeedsRegistration
	}
	kind, staged := r.shellEvidence(ctx, ev, repo, scopeKey, exactExecutionID(attempt, req.Generation), req.Generation, snapshot, call)
	req.Kind, req.StagedVerified, req.StagedChanged = kind, staged.verified, staged.changed
	return req, nil
}

// reconcileSession is the one-call form. It remembers the session's next proof and leaves
// the receipt before the caller can publish the answer.
func (r Runner) reconcileSession(ctx context.Context, state *runState, hub sessionShellHub, ev Event, repo gitinfo.Repo, snapshot map[string]string, call shellCall) (hubclient.ShellResponse, error) {
	req, err := r.shellSessionRequest(ctx, ev, repo, "", snapshot, call)
	if err != nil {
		return hubclient.ShellResponse{}, err
	}
	attempt := call.attempt
	res, err := hub.ReconcileSession(ctx, req)
	_, err = attempt.admitReply(ctx, res.Session, err, req.Generation == 0, false)
	if !attempt.vetoed {
		err = checkRestoreFloor(state, ev, attempt.mem, req.Generation, err)
	}
	if err != nil {
		return hubclient.ShellResponse{}, err
	}
	if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
		return hubclient.ShellResponse{}, admitErr
	}
	r.keepShellReceipt(ctx, state, ev, repo, "", res.Session, snapshot)
	return res, nil
}

// shellRefused is the denial of a shell call during recovery. Every command is refused, read-only
// ones too, because the hook cannot tell beforehand which ones change files.
const shellRefused = "Iris: the hub restarted and this session cannot prove it is the same one yet, so the command is refused rather than run unchecked. This lasts at most about two minutes, until the session reattaches; retry shortly."

// shellRecovering is the warning after a shell call that could not be checked during recovery.
const shellRecovering = "Iris: the hub restarted and this session cannot prove it is the same one yet, so the changes this command made were not checked or claimed. Other agents cannot see them until the session reattaches."

// shellSuperseded is the denial of a shell call when another conversation owns this client process.
const shellSuperseded = "Iris: another conversation took over this client process session, so the command is refused rather than run unchecked. Start a new conversation or restart this client to reattach."

// shellSupersededWarn is the warning after a shell call when another conversation owns this client process.
const shellSupersededWarn = "Iris: another conversation took over this client process session, so the changes this command made were not checked or claimed. Start a new conversation or restart this client to reattach."

const (
	// ReconcileSkippedClaimReserve is the observation kind recorded when shell reconcile
	// leaves changed paths unclaimed to preserve live-claim headroom for edits.
	ReconcileSkippedClaimReserve = "shell reconcile skipped (" + hubclient.SkipReasonClaimReserve + ")"
	// ReconcileSkippedUnusablePath is the observation kind recorded when shell reconcile
	// skips status paths whose names cannot be compared or claimed.
	ReconcileSkippedUnusablePath = "shell reconcile skipped (" + hubclient.SkipReasonUnusablePath + ")"
	// ReconcileSkippedUnknown is the observation kind recorded when shell reconcile skips
	// paths without a recognized allowlisted reason.
	ReconcileSkippedUnknown = "shell reconcile skipped (unknown)"
)

// uncheckedCause is the Failure.Key of the paths a status could not be checked for: the same names
// in the same worktree are one cause, however many commands run. The hub names at most 100 paths,
// so a change beyond those shows only in the observation's count. It is empty, and the observation
// written every time, for a hub that names none.
func uncheckedCause(worktree string, paths []string) string {
	if len(paths) == 0 {
		return ""
	}
	sorted := slices.Sorted(slices.Values(paths))
	sum := sha256.Sum256([]byte(worktree + "\x00" + strings.Join(sorted, "\x00")))
	return hex.EncodeToString(sum[:16])
}

func reconcileSkippedObservation(reason string, skipped int) string {
	kind := ReconcileSkippedUnknown
	switch reason {
	case hubclient.SkipReasonClaimReserve:
		kind = ReconcileSkippedClaimReserve
	case hubclient.SkipReasonUnusablePath:
		kind = ReconcileSkippedUnusablePath
	}
	return fmt.Sprintf("%s: %d path(s)", kind, skipped)
}

// ParseReconcileSkipped parses an observation recorded by shell reconcile when it skipped
// claiming or checking paths. It returns the allowlisted kind, skipped path count, and true on match.
func ParseReconcileSkipped(text string) (kind string, skipped int, ok bool) {
	for _, candidate := range []string{ReconcileSkippedClaimReserve, ReconcileSkippedUnusablePath, ReconcileSkippedUnknown} {
		rest, matched := strings.CutPrefix(text, candidate+": ")
		if !matched {
			continue
		}
		rawCount, suffixOK := strings.CutSuffix(rest, " path(s)")
		if !suffixOK {
			continue
		}
		n, err := strconv.Atoi(rawCount)
		if err != nil || n <= 0 {
			continue
		}
		return candidate, n, true
	}
	return "", 0, false
}

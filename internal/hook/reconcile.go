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
	allow := Encode(ev, Decision{Action: ActionAllow})
	hub, ok := r.Hub.(shellHub)
	if !ok {
		return allow
	}
	parent, budget, run := ctx, r.shellLimit(), &shellRun{aside: make(chan func())}
	timeout := r.shellTimeout
	if timeout == nil {
		timeout = context.WithTimeout
	}
	ctx, cancel := timeout(ctx, budget)
	defer cancel()
	ctx, git := gitinfo.WithStopper(ctx)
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
	done := make(chan struct{})
	// The worker puts its output aside before it says that it is done, so no deadline can come in
	// between and lose it.
	answer := func(out Output) { state.answered(out); close(done) }
	// The first stage is set before the goroutine starts. On a loaded machine the budget can run
	// out before the goroutine first runs, and a budget spent at no stage would read as a broken
	// hook instead of a slow one.
	state.at("shell repository")
	// Close shellFinished when the worker returns, including after the parent has already
	// answered. A test waits there so cleanup cannot race a publish that follows a stalled
	// breaker write. Production leaves the field nil.
	finished := r.shellFinished
	if finished == nil {
		finished = make(chan struct{})
	}
	go func() {
		defer close(finished)
		// Keep the same fail-open guarantee as the main hook, including dependency panics.
		defer func() {
			if recover() != nil {
				answer(settle(failPanicShell, allow))
			}
		}()
		repo, err := r.repoFor(ev)
		if errors.Is(err, gitinfo.ErrNotRepo) {
			answer(allow) // outside a worktree the hook does nothing (D3, rule 5)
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
		out, fromGit, err := r.shell(ctx, hub, ev, repo, state, run)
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
			// A recovering session without its proof must not run unclaimed changes past it, as
			// an edit may not. After the call, only a warning is possible.
			if ev.Kind == KindPreTool {
				answer(Encode(ev, Decision{Action: ActionDeny, Reason: shellRefused}))
				return
			}
			answer(settle(err, Encode(ev, Decision{Action: ActionWarn, Context: shellRecovering})))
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
	}()
	write := func() {}
	select {
	case write = <-run.aside:
	case <-done:
	case <-ctx.Done():
	}
	write()
	select {
	case <-done:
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
	if now, err := find(repo.Worktree); err != nil {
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

// shellPhase is a snapshot's kind: a baseline before the command, a comparison after it.
func shellPhase(ev Event) string {
	if ev.Kind == KindPreTool {
		return "before"
	}
	return "after"
}

// shellCall is what one hook has for its shell reconcile, whichever scope that runs in.
type shellCall struct {
	phase   string
	attempt *registrationAttempt
	// witness is what the hook before the command left. It can be taken only once.
	witness    shellWitness
	hasWitness bool
	// session is set once this hook has registered in a call of its own.
	session *hubclient.SessionResponse
}

func (r Runner) newShellCall(ctx context.Context, state *runState, ev Event) shellCall {
	call := shellCall{phase: shellPhase(ev), attempt: r.newRegistrationAttempt(ctx, state, ev, "shell session")}
	if call.phase == "before" {
		r.clearShellWitness(ctx, ev)
	} else {
		call.witness, call.hasWitness = r.takeShellWitness(ctx, ev)
	}
	return call
}

// shellFull reconciles a shell call in full scope. A hub that can takes the snapshot in one
// call, which registers the session with its remembered generation and reconciles. Otherwise,
// and when that call is refused as an older hub would refuse it, the session registers as an
// edit's does, proof and its retry included, and reconciles in a second call. A hook that has
// registered already goes on with that session.
// fromGit says that err came from git status rather than the hub.
func (r Runner) shellFull(ctx context.Context, hub shellHub, ev Event, repo gitinfo.Repo, state *runState, run *shellRun, call shellCall) (out hubclient.CheckResponse, fromGit bool, err error) {
	run.setFull(r.now())
	phase, attempt, witness, hasWitness := call.phase, call.attempt, call.witness, call.hasWitness
	var taken map[string]string
	if combined, ok := hub.(sessionShellHub); ok && call.session == nil {
		state.at("shell status")
		if taken, err = r.snapshot(ctx, state, &repo, gitinfo.FullScope, &run.attempt); err != nil {
			return out, true, err
		}
		if err = r.fullSucceeded(ctx, state, repo, run); err != nil {
			return out, false, err
		}
		state.at("shell session")
		out, err = r.reconcileSessionWithAttempt(ctx, state, combined, ev, repo, phase, taken, attempt, witness, hasWitness)
		// A lost answer may also be an older hub's to a request with no Execution, so the
		// separate calls decide; they handle a real loss as an edit does. A local veto never falls back.
		if err == nil || attempt.vetoed || (!hubclient.IsCode(err, "lost") && !hubclient.IsCode(err, "bad_request") && !hubclient.IsCode(err, "not_found")) {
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
	if taken == nil {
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
	req := reconcileRequest(sess.ExecutionID, sess.Generation, phase, taken, repo)
	if phase == "after" {
		staged := r.verifyStagedAfter(ctx, ev, repo, "", sess.ExecutionID, sess.Generation, taken, witness, hasWitness)
		req.StagedVerified, req.StagedChanged = staged.verified, staged.changed
	}
	state.at("shell reconcile")
	out, err = hub.Reconcile(ctx, req)
	if err == nil {
		if err = checkEndedRegistration(state, ev, r.memory(), attempt.endedFloor, sess.Generation); err != nil {
			return out, false, err
		}
		if phase == "before" {
			r.recordShellWitness(ctx, ev, repo, "", sess.ExecutionID, sess.Generation, taken)
		}
	}
	return out, false, err
}

// reconcileSession is the one-call form. The generation the hub answers with is remembered as
// the session's next proof, as a registration's is, and so is whether the hub takes reduced
// snapshots.
func (r Runner) reconcileSession(ctx context.Context, state *runState, hub sessionShellHub, ev Event, repo gitinfo.Repo, phase string, snapshot map[string]string) (hubclient.CheckResponse, error) {
	return r.reconcileSessionWithAttempt(ctx, state, hub, ev, repo, phase, snapshot, nil, shellWitness{}, false)
}

func (r Runner) reconcileSessionWithAttempt(ctx context.Context, state *runState, hub sessionShellHub, ev Event, repo gitinfo.Repo, phase string, snapshot map[string]string, attempt *registrationAttempt, witness shellWitness, hasWitness bool) (hubclient.CheckResponse, error) {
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
	req := hubclient.ShellSessionRequest{SessionRequest: sessionReq, Kind: phase, Status: snapshot}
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
		staged := r.verifyStagedAfter(ctx, ev, repo, "", exactExecutionID(attempt), req.Generation, snapshot, witness, hasWitness)
		req.StagedVerified, req.StagedChanged = staged.verified, staged.changed
	}
	res, err := hub.ReconcileSession(ctx, req)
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
		r.recordShellWitness(ctx, ev, repo, "", res.Session.ExecutionID, res.Session.Generation, snapshot)
	}
	return res.CheckResponse, nil
}

// answered keeps what a one-call answer says: whether the hub takes reduced snapshots.
func (r Runner) answered(_ context.Context, _ Event, res hubclient.ShellResponse) {
	r.learnScope(res.Session.Capabilities)
}

// shellRefused is the denial of a shell call during recovery. Every command is refused, read-only
// ones too, because the hook cannot tell beforehand which ones change files.
const shellRefused = "Iris: the hub restarted and this session cannot prove it is the same one yet, so the command is refused rather than run unchecked. This lasts at most about two minutes, until the session reattaches; retry shortly."

// shellRecovering is the warning after a shell call that could not be checked during recovery.
const shellRecovering = "Iris: the hub restarted and this session cannot prove it is the same one yet, so the changes this command made were not checked or claimed. Other agents cannot see them until the session reattaches."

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

package hook

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"errors"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/mateusz-klatt/iris/internal/claimpath"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/guard"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// DefaultDeadline is the internal limit from D3. Client timeouts are set longer.
const DefaultDeadline = 1500 * time.Millisecond

// Hub is the subset of the hub API a hook calls.
// outsideHub registers a session outside git, as hubclient.Client does (ADR 034).
type outsideHub interface {
	RegisterOutsideSession(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error)
}

// sessionEndHub ends a session atomically by session identity, as hubclient.Client does (ADR 036).
type sessionEndHub interface {
	EndSession(context.Context, hubclient.SessionEndRequest) (hubclient.SessionEndResponse, error)
}

// errOlderHub is a hub without the outside route. It is no failure: the hook allows the event and
// registers nothing, as a hook did outside git before ADR 034.
var errOlderHub = errors.New("the hub has no route for sessions outside git")

// RestoreFloorRefused is recorded when local proof cannot safely be used or retried.
const RestoreFloorRefused = "restore_floor_refused"

// RestoreFloorHubTooOld records a refusal whose answer omitted the generation detail.
const RestoreFloorHubTooOld = RestoreFloorRefused + ": hub predates restore floor"

// SessionsLockTimeout records a registration that could not read proof within the lock budget.
const SessionsLockTimeout = "sessions_lock_timeout"

const errRestoreFloor hookFailure = RestoreFloorRefused

var errEndedGeneration = errors.New("remembered session generation has ended")
var errDamagedEndMarker = errors.New("session end marker is damaged")

const endedSessionRefused = "Iris: local session proof belongs to an ended session. Start a new client session or run `iris doctor` for recovery details."

type Hub interface {
	RegisterSession(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error)
	Touch(ctx context.Context, req hubclient.TouchRequest) (hubclient.TouchResponse, error)
	EndExecution(ctx context.Context, id string, generation int) error
}

// Runner executes one hook invocation.
type Runner struct {
	// Status, Gitlinks, IndexID and DiffIndexCached stand in for gitinfo's in tests; nil means git itself.
	Status          func(context.Context, string, gitinfo.Scope, *gitinfo.Attempt) (map[string]string, error)
	Gitlinks        func(context.Context, string) ([]string, error)
	IndexID         func(string) (gitinfo.IndexID, error)
	DiffIndexCached func(context.Context, string, string) ([]string, error)
	Now             func() time.Time
	ClientName      string
	EventName       string
	Stdin           io.Reader
	Getenv          func(string) string
	Hub             Hub
	Find            func(dir string) (gitinfo.Repo, error)
	Ancestor        func() (proc.Ancestor, error)
	Host            func() string
	Getwd           func() (string, error)
	GOOS            string
	IrisPath        func() string
	PinnedConfigDir func() (string, error)
	Deadline        time.Duration
	MainAt          time.Time
	ProcessStart    func() (time.Time, bool)
	profile         *hookProfile
	timings         *hubclient.Timings
	// statIndex lets a test check the reduced reconcile without touching the filesystem.
	statIndex func(string) (os.FileInfo, error)
	// Memory keeps each session's generation between hook processes. Nil means a file
	// beside the token.
	Memory Memory
	// ShellDeadline bounds a shell reconcile. Zero means ReconcileDeadline. Tests that are
	// not about the budget give it room, because a real git status is slow under load.
	ShellDeadline time.Duration
	// after starts the deadline. Tests replace it so a deadline fires at a known
	// stage rather than whenever a slow machine gets there.
	after func(time.Duration) <-chan time.Time
	// shellTimeout starts a shell reconcile's budget, as after starts the hook's deadline. Nil
	// means context.WithTimeout. Tests replace it so the budget runs out inside the stand-in
	// that is slow on purpose, rather than wherever a loaded machine happens to be.
	shellTimeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)
	// shellStopper lets tests run a git stand-in that ignores its context and only exits on Stop.
	shellStopper func(context.Context) (context.Context, interface{ Stop() })
	// logAfter starts the failure log budget, as after starts the deadline. Tests that read the
	// log pass one that never fires, so Run returns only once the entry is written.
	logAfter func(time.Duration) <-chan time.Time
	// openLog opens this run's failure and observation logs. Nil uses the process opener.
	// A test sets it on the recorder it builds, so one blocked write cannot catch another's.
	openLog func(string, int, os.FileMode) (logFile, error)
	// configAfter starts the failure recorder's client.json read budget. Nil means time.After.
	configAfter func(time.Duration) <-chan time.Time
	// readConfig reads client.json for a profile taken from the Runner's environment, which the
	// failure recorder shares, and for a recorder outside a run. Nil means the default reader.
	readConfig func(string) ([]byte, error)
	// logged runs once the failure write has finished, even after Run has returned.
	logged func()
	// arming runs as a Kimi prompt's arming decision starts (ADR 030). Tests hold it there to pass
	// the deadline at that stage.
	arming func()
	// settling runs inside a shell reconcile's settle: with true once the first outcome has taken
	// the slot, before it is recorded, and with false before a later outcome waits for that
	// record. Tests hold the first outcome there to pin the order a preemption could produce.
	settling func(first bool)
	// shellFinished is closed when a shell reconcile's worker returns. Nil in production:
	// reconcile closes a private channel. A test sets it and waits so cleanup cannot race a
	// generation publish that follows a stalled breaker write.
	shellFinished chan struct{}
	// runFinished is closed when Run's worker goroutine exits. Nil in production; tests set it
	// to wait for worker exit independently of lock or logging callbacks.
	runFinished chan struct{}
	// lockClock measures the sessions lock wait and hold budgets of the default Memory. Nil
	// means time.Now.
	lockClock func() time.Time
}

// WithTestLockClock returns a copy of r whose sessions lock budgets follow clock, for tests in
// other packages. A clock that stands still keeps a slow machine from ending an uncontended hold.
func (r Runner) WithTestLockClock(clock func() time.Time) Runner {
	r.lockClock = clock
	return r
}

// WithTestShellTimeout returns a copy of r whose shell reconciles start their budget with timeout, for
// tests in other packages that end the budget themselves. Nil leaves it at context.WithTimeout.
func (r Runner) WithTestShellTimeout(timeout func(context.Context, time.Duration) (context.Context, context.CancelFunc)) Runner {
	r.shellTimeout = timeout
	return r
}

// WithTestTimeStopped returns a copy of r that no time limit ends, for tests in other packages that
// read what a real hook leaves behind. On a slow machine the real limits could end it first.
func (r Runner) WithTestTimeStopped() Runner {
	never := func(time.Duration) <-chan time.Time { return nil }
	now := time.Now()
	return r.WithTestWaits(never, never, never).WithTestLockClock(func() time.Time { return now })
}

// WithTestWaits returns a copy of r with its deadline, failure-log, and failure-config waits
// replaced for tests in other packages. Nil leaves each wait at its default (time.After).
func (r Runner) WithTestWaits(deadline, log, config func(time.Duration) <-chan time.Time) Runner {
	r.after = deadline
	r.logAfter = log
	r.configAfter = config
	return r
}

// hookProfile takes one lazy snapshot of the profile used for hub requests and
// the session files beside its token. The token contents can still change.
type hookProfile struct {
	config       hubclient.EnvConfig
	load         func() hubclient.Resolved
	tokenFromEnv func() string
	ready        chan struct{}
	snapshot     hubclient.Resolved // published by closing ready
	timings      *hubclient.Timings
}

// boundedTokenFile is the failure recorder's token path. An explicit path needs no client.json.
// Otherwise it waits up to budget for the snapshot, which a run has usually loaded already, and
// then falls back to the default token path. A load that panics also falls back.
func (p *hookProfile) boundedTokenFile(budget time.Duration, after func(time.Duration) <-chan time.Time) (string, error) {
	fallback, fromEnv, err := p.config.BaseTokenPath()
	if err != nil || fromEnv {
		return fallback, err
	}
	select {
	case <-p.ready:
	default:
		go func() {
			defer func() { _ = recover() }()
			p.load()
		}()
		if after == nil {
			after = time.After
		}
		select {
		case <-p.ready:
		case <-after(budget):
			return fallback, nil
		}
	}
	return p.snapshot.TokenFile, nil
}

func (p *hookProfile) HubURL() string { return p.load().HubURL() }
func (p *hookProfile) Token() (string, error) {
	p.timings.BeginLocal(hubclient.LocalState)
	defer p.timings.EndLocal(hubclient.LocalState)
	return p.load().Token()
}
func (p *hookProfile) EffectiveHost(hostname func() (string, error)) (string, error) {
	return p.load().EffectiveHost(hostname)
}

func (p *hookProfile) TokenPath() (string, error) {
	// An explicit path takes precedence and can be used without opening
	// client.json. In particular, a prompt can consume its wake before it
	// contacts the hub, even when reading that file would stall.
	if path := p.tokenFromEnv(); path != "" {
		return path, nil
	}
	return p.load().TokenPath()
}

// withHubProfile gives the run its one profile snapshot. The hub's own environment profile is
// used when it has one, and the hub then reads that snapshot too. Otherwise the snapshot comes
// from the Runner's environment. Every token path, session file and hub URL of the run reads it,
// so nothing in one run resolves client.json a second time.
func (r Runner) withHubProfile() Runner {
	hub, _ := r.Hub.(*hubclient.Client)
	var config hubclient.EnvConfig
	fromHub := false
	if hub != nil {
		config, fromHub = hub.Config.(hubclient.EnvConfig)
	}
	if !fromHub {
		if r.Getenv == nil {
			return r
		}
		config = hubclient.EnvConfig{Getenv: r.Getenv, ReadFile: r.readConfig}
	}
	getenv := config.Getenv
	if getenv == nil {
		getenv = os.Getenv
	}
	tokenFromEnv := sync.OnceValue(func() string { return strings.TrimSpace(getenv("IRIS_TOKEN_FILE")) })
	config.Getenv = func(key string) string {
		if key == "IRIS_TOKEN_FILE" {
			return tokenFromEnv()
		}
		return getenv(key)
	}
	profile := &hookProfile{config: config, tokenFromEnv: tokenFromEnv, ready: make(chan struct{}), timings: r.timings}
	profile.load = sync.OnceValue(func() hubclient.Resolved {
		profile.timings.BeginLocal(hubclient.LocalState)
		defer profile.timings.EndLocal(hubclient.LocalState)
		profile.snapshot = config.Load()
		close(profile.ready)
		return profile.snapshot
	})
	r.profile = profile
	if !fromHub {
		return r
	}
	client := *hub
	client.Config = r.profile
	r.Hub = &client
	return r
}

// Run catches every failure, including panics, and always returns valid output
// for the named client. A deadline ends the call even if a dependency is stuck.
func (r Runner) Run() Output {
	allow := FallbackAllow(Canonical(r.ClientName))
	state := &runState{stage: "read"}
	timings := hubclient.NewTimings()
	r.timings = timings
	var failure error
	var failureStage string
	var observations []string
	// The run and its failure recorder share one profile snapshot, so a failure is logged beside
	// the token the run used without reading client.json again. Taking it reads nothing.
	r = r.withHubProfile()
	ctx := context.Background()
	defer func() {
		var entries []Failure
		for _, obs := range observations {
			entries = append(entries, Failure{Stage: stageObserved, Error: obs, Key: state.cause(obs)})
		}
		if failure != nil {
			entries = append(entries, Failure{Stage: failureStage, Error: failureText(failure), Shape: state.payloadShape(), Timings: timings.Snapshot()})
		}
		if len(entries) != 0 {
			r.recordEntriesDeadline(ctx, entries...)
		}
	}()
	deadline := r.Deadline
	if deadline <= 0 {
		deadline = DefaultDeadline
	}
	after := r.after
	parent := context.Background()
	var cancel context.CancelFunc
	if after == nil {
		after = time.After
		entryDeadline := time.Now().Add(deadline)
		if r.Now == nil {
			entryDeadline = r.now().Add(deadline)
		}
		ctx, cancel = context.WithDeadline(parent, entryDeadline)
	} else {
		ctx, cancel = context.WithCancel(parent)
	}
	defer cancel()
	runCtx := hubclient.WithTimings(ctx, timings)
	ch := make(chan Output, 1)
	go func() {
		if r.runFinished != nil {
			defer close(r.runFinished)
		}
		defer func() {
			if recover() != nil {
				state.fail(failPanic, allow)
				ch <- allow
			}
		}()
		ch <- r.execute(runCtx, state)
	}()
	var out Output
	select {
	case out = <-ch:
	case <-after(deadline):
		cancel()
		var ready bool
		if out, ready = state.ready(); !ready {
			if mstage, merr := state.mandatoryStatus(context.DeadlineExceeded); merr != nil {
				failureStage, failure = mstage, merr
			} else {
				failureStage, _ = state.snapshot()
				failure = context.DeadlineExceeded
			}
			observations = state.observations()
			return allow
		}
	}
	failureStage, failure = state.snapshot()
	if receiptLoss := state.receiptLoss(); failure == nil && receiptLoss != "" {
		failureStage, failure = stageShellReceipt, hookFailure(receiptLoss)
	}
	out.Stderr = append(out.Stderr, state.receiptLine()...)
	observations = state.observations()
	return out
}

func (r Runner) execute(ctx context.Context, state *runState) Output {
	client := Canonical(r.ClientName)
	allow := FallbackAllow(client)
	r.timings.BeginLocal(hubclient.LocalInput)
	payload, err := readPayload(r.Stdin)
	r.timings.EndLocal(hubclient.LocalInput)
	if err != nil {
		return state.fail(err, allow)
	}
	if client == "" {
		state.at("client")
		return state.fail(failUnknownClient, allow)
	}
	state.at("decode")
	r.timings.BeginLocal(hubclient.LocalInput)
	ev, err := Decode(client, r.EventName, payload)
	r.timings.EndLocal(hubclient.LocalInput)
	if err != nil {
		if out, stop := r.foreignRunner(peekSessionID(payload), client, state); stop {
			return out
		}
		state.shaped(payloadShape(payload))
		return state.fail(err, allow)
	}
	if out, stop := r.foreignRunner(ev.SessionID, client, state); stop {
		return out
	}
	state.received(r.canaryReceipt(ev))
	if ev.Client == ClientAntigravity {
		state.at("antigravity")
	}
	if out, ok := r.antigravityHook(ctx, ev, state.observe); ok {
		return r.finish(state, ev, out)
	}
	if ev.Client == ClientCodex && ev.Kind == KindPrompt {
		r.consumeWake(ev)
	}
	ownID := ownCallID(ev)
	// Some clients supply only a timestamp, not a tool call ID. Hash the raw
	// bytes so a retry stays idempotent while distinct timestamped calls differ.
	if ev.ToolCallID == "" {
		hash := sha256.Sum256(payload)
		ev.ToolCallID = "payload:" + hex.EncodeToString(hash[:])
	}
	ev.ToolCallID = namespaceToolCallID(ev)
	// Stop asks for a monitor before the repository check. A session outside a git checkout
	// still needs the wake, and the ask does not call the hub (ADR 025).
	if out, ok := r.grokMonitorAsk(ev, state.observe); ok {
		return r.finish(state, ev, out)
	}
	if shellEvent(ev) {
		return r.finish(state, ev, r.reconcile(ctx, ev, state))
	}
	state.at("repository")
	repo, err := r.repoFor(ev)
	if err != nil && !errors.Is(err, gitinfo.ErrNotRepo) {
		return state.fail(err, allow)
	}
	// Outside git the hook registers, renews, tells attention and ends the session on the outside
	// route, and an edit there makes no request: it takes no claim (ADR 034). repo is then empty.
	// iris doctor's canary runs in an empty directory so that it reaches no hub, and still does not.
	if !needsNetwork(ev) || (err != nil && (ev.Kind == KindPreTool || ev.SessionID == CanarySession)) {
		return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
	}
	if r.Hub == nil {
		state.at("hub")
		return state.fail(failNoHub, allow)
	}
	switch ev.Kind {
	case KindSessionStart, KindSubagentStart:
		state.at("session")
		// What the session was told is read before the hub answers; see attentionNote.
		// A sub-agent that shares its root session never updates the root's told state.
		recordTold := ev.Kind != KindSubagentStart || ev.ParentSessionID != ""
		var rev int64
		if recordTold {
			rev = r.toldRevision(ctx, ev)
		}
		sess, attempt, err := r.registerWithAttempt(ctx, state, ev, repo, "session", nil)
		if errors.Is(err, errOlderHub) {
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
		}
		if err != nil {
			return state.fail(err, r.failOpen(state, ev, err, allow))
		}
		if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
			return state.fail(admitErr, r.failOpen(state, ev, admitErr, allow))
		}
		r.learnScope(sess.Capabilities)
		if ev.Kind == KindSessionStart {
			if files, ok := r.memory().(fileMemory); ok {
				if err := files.pruneWithSuccession(lockDeadlineFromCtx(ctx), attempt.successionEnabled, state.observe); err != nil {
					r.recordFailureDeadline(ctx, stageSessionFiles, err, nil)
				}
			}
			r.recordGrokSession(ev)
			r.recordKimiSession(ev)
		}
		if !recordTold {
			// A sub-agent that is its root session to Iris, as Claude Code's and Codex's are (ADR
			// 017), reads this context with a model of its own. The root session's model never sees
			// it, so it counts as told for no one. A sub-agent with a session of its own, as Grok's
			// has, keeps its own told state below.
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow, Context: SessionText(sess)}))
		}
		var notes []string
		// Once per session, not per subagent: the hint is about the repository.
		if ev.Kind == KindSessionStart && repo.Worktree != "" && guard.NeedsHint(repo) {
			notes = append(notes, guard.Hint)
		}
		// The session context states the unread count and the freed paths, so those counts count
		// as said.
		r.attentionNote(ctx, ev, sess.Attention, true, rev)
		return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow, Context: SessionText(sess, notes...)}))
	case KindPrompt, KindPreInvocation:
		// One registration per user turn: idempotent, hedged, and within the deadline.
		state.at("session")
		rev := r.toldRevision(ctx, ev)
		sess, attempt, err := r.registerWithAttempt(ctx, state, ev, repo, "session", nil)
		if errors.Is(err, errOlderHub) {
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
		}
		if err != nil {
			return state.fail(err, r.failOpen(state, ev, err, allow))
		}
		if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
			return state.fail(admitErr, r.failOpen(state, ev, admitErr, allow))
		}
		r.learnScope(sess.Capabilities)
		// Kimi's one-shot watcher is asked for at a user prompt whose session the hub accepted
		// (ADR 030): Kimi 2.6.1 never runs Stop hooks. The request is decided before the note,
		// which records what the session was told. Were the deadline to pass while arming waits
		// for its lock, after the note, the note would be lost with its attention recorded as told.
		ask := r.kimiArm(ev, state.observe)
		note := r.attentionNote(ctx, ev, sess.Attention, false, rev)
		if ask != "" {
			note = strings.TrimPrefix(note+"\n"+ask, "\n")
		}
		return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow, Context: note}))
	case KindStop:
		return r.cursorStop(ctx, state, ev, repo)
	case KindSessionEnd:
		return r.sessionEnd(ctx, state, ev, repo, allow)
	default: // needsNetwork leaves only an edit that is about to run.
		state.at("paths")
		if len(ev.Paths) == 0 {
			return state.fail(failNoPaths, allow)
		}
		paths, from, to, ownSkipped := r.claimPaths(repo, ev)
		// Other checkouts are looked for before registering only when the event's own holds none
		// of the paths: then they alone decide whether the edit needs the hub at all.
		var groups []hubclient.ClaimGroup
		var groupSkipped map[string]string
		var groupsResolved bool
		if len(paths) == 0 {
			groups, groupSkipped = r.fileGroups(repo, ev)
			groupsResolved = true
			if len(groups) == 0 {
				observeSkippedPaths(state, groupSkipped)
				return r.allowWithoutClaimPaths(state, ev, allow, groupSkipped)
			}
		}
		// Touch needs an execution id. The hook only has the client session id,
		// so it reattaches through POST /v1/sessions, which is defined as idempotent.
		state.at("session")
		sess, attempt, err := r.registerWithAttempt(ctx, state, ev, repo, "session", nil)
		if err == errEndedGeneration {
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionDeny, Reason: endedSessionRefused}))
		}
		if hubclient.IsCode(err, "lost") {
			// Only a recovering Execution or a superseded process refuses a request that carries no
			// generation. Its claims still block others, so allowing the edit would leave it unclaimed.
			reason := recovering
			if isSupersededProcess(err) {
				reason = supersededProcessRefused
			}
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionDeny, Reason: reason}))
		}
		if err != nil {
			return state.fail(err, r.failOpen(state, ev, err, allow))
		}
		if sess.OutsideGit {
			if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
				if admitErr == errEndedGeneration {
					return r.finish(state, ev, Encode(ev, Decision{Action: ActionDeny, Reason: endedSessionRefused}))
				}
				return state.fail(admitErr, r.failOpen(state, ev, admitErr, allow))
			}
			r.learnScope(sess.Capabilities)
			// The session began outside git and stays attached there, even after a git init:
			// it takes no claim, so nothing is asked of the hub (ADR 034).
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
		}
		files, useFileClaims := r.Hub.(fileTouchHub)
		useFileClaims = useFileClaims && hubclient.FileClaimsCapable(sess.Capabilities)
		if useFileClaims && !groupsResolved {
			// Each file is claimed in the repository of the checkout it lies in (ADR 033).
			// Intervening fileGroups work runs before the final admission check & publication.
			groups, groupSkipped = r.fileGroups(repo, ev)
		}
		skipped := ownSkipped
		if useFileClaims {
			skipped = groupSkipped
		}
		observeSkippedPaths(state, skipped)
		if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
			if admitErr == errEndedGeneration {
				return r.finish(state, ev, Encode(ev, Decision{Action: ActionDeny, Reason: endedSessionRefused}))
			}
			return state.fail(admitErr, r.failOpen(state, ev, admitErr, allow))
		}
		r.learnScope(sess.Capabilities)
		if (useFileClaims && len(groups) == 0) || (!useFileClaims && len(paths) == 0) {
			state.at("paths")
			return r.allowWithoutClaimPaths(state, ev, allow, skipped)
		}
		state.at("touch")
		var touch hubclient.TouchResponse
		if useFileClaims {
			touch, err = files.TouchFiles(ctx, hubclient.TouchFilesRequest{ExecutionID: sess.ExecutionID, Generation: sess.Generation, ToolCallID: ev.ToolCallID, Groups: groups})
		} else {
			touch, err = r.Hub.Touch(ctx, hubclient.TouchRequest{
				ExecutionID: sess.ExecutionID,
				Generation:  sess.Generation,
				ToolCallID:  ev.ToolCallID,
				Paths:       paths,
				RenameFrom:  from,
				RenameTo:    to,
			})
		}
		if ownID && hubclient.IsCode(err, "lost") {
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionDeny, Reason: claimLost}))
		}
		if err != nil {
			return state.fail(err, r.failOpen(state, ev, err, allow))
		}
		switch strings.ToLower(touch.Action) {
		case "allow", "deny", "ask", "warn":
		default:
			return state.fail(failBadTouch, allow)
		}
		d := decisionFromTouch(touch)
		if d.Action == ActionAllow && carriesToolContext(ev.Client) {
			// The touch already brought the counts, so this costs no request.
			if note := r.attentionNote(ctx, ev, touch.Attention, false, fromReplay); note != "" {
				d.Context = strings.TrimSpace(d.Context + "\n" + note)
			}
		}
		d = withNotice(d, unclaimedNotice(ev.Client, skipped))
		return r.finish(state, ev, Encode(ev, d))
	}
}

// rejected tells the model that Iris is not protecting it. D3 still allows the edit, and
// without this the session saw nothing at all when its token was revoked.
const rejected = "Iris: the hub rejected this host's token, so this session's edits are allowed but not claimed, and other agents cannot see them. Tell the user to run `iris doctor`."

// unavailable tells the model that this host's token cannot act for this session's Execution.
// The hub says execution_unavailable when the Execution is missing, after a restore or retention,
// when it belongs to another host, or when the token itself is bound to another host. The hook
// cannot tell these apart, so it names all three and leaves the diagnosis to iris doctor.
const unavailable = "Iris: the hub does not let this host's token act for this session's Iris registration. The registration may be missing at the hub or belong to another host, or the token may be bound to another host. This session's edits are allowed but not claimed, and other agents cannot see them. Tell the user to run `iris doctor`."

const invalidHost = "Iris: the configured host ID is invalid, so this session's edits are allowed but not claimed, and other agents cannot see them. Tell the user to run `iris doctor`."

// failOpen is D3's allow. Credential and host configuration failures also
// tell the model, because a silent allow looks exactly like protection.
func (r Runner) failOpen(state *runState, ev Event, err error, allow Output) Output {
	switch {
	case errors.Is(err, hubclient.ErrInvalidHostID):
		return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow, Context: invalidHost}))
	case hubclient.IsCode(err, "unauthorized"):
		var hubErr *hubclient.Error
		if errors.As(err, &hubErr) && hubErr.Reason() == hubclient.ExecutionUnavailableReason {
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow, Context: unavailable}))
		}
		return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow, Context: rejected}))
	default:
		return allow
	}
}

// recovering is the refusal while a session cannot yet prove itself after a hub restart.
const recovering = "Iris: the hub restarted and this session cannot prove it is the same one yet, so the edit is refused rather than left unclaimed. Retry shortly: the session reattaches when Iris hears from it with proof, or starts afresh within two minutes of the restart."

// supersededProcessRefused explains that another conversation owns this client process.
const supersededProcessRefused = "Iris: another conversation took over this client process session, so the edit is refused rather than left unclaimed. Start a new conversation or restart this client to reattach."

func isSupersededProcess(err error) bool {
	var hubErr *hubclient.Error
	return errors.As(err, &hubErr) && hubErr.HasSupersededProcessReason()
}

// checkRestoreFloor distinguishes a refused retry from recovery without proof. The latter
// triggers D9's deliberate denial of an edit while the recovering Execution holds its claims.
func checkRestoreFloor(state *runState, ev Event, m Memory, generation int, err error) error {
	var hubErr *hubclient.Error
	if generation == 0 || !errors.As(err, &hubErr) || hubErr.Code != "lost" {
		return err
	}
	highest, valid, present := hubErr.HighestGeneration()
	if valid && highest >= generation {
		return err
	}
	note := RestoreFloorRefused
	if !present {
		note = RestoreFloorHubTooOld
	}
	return refuseRestoreFloor(state, ev, m, generation, note)
}

func refuseRestoreFloor(state *runState, ev Event, m Memory, generation int, note string) error {
	if files, ok := m.(fileMemory); ok && generation > 0 && !state.hasLocalVeto() {
		marker := files.retainGeneration(string(ev.Client), ev.SessionID, generation)
		if marker.Path != "" && (note == RestoreFloorRefused || note == RestoreFloorHubTooOld) {
			note = note + " at " + marker.Path
		}
		state.observe(note)
		if marker.Damaged {
			state.observe(damagedGenerationObservation(marker.Path))
		}
		return errRestoreFloor
	}
	state.observe(note)
	return errRestoreFloor
}

func checkEndedRegistration(state *runState, ev Event, m Memory, sentEndedThrough, generation int) error {
	files, ok := m.(fileMemory)
	if !ok {
		return nil
	}
	marker := endedMarkerPath(files.name(string(ev.Client), ev.SessionID))
	ended, expired, rerr := files.readEndMarker(marker)
	if rerr != nil {
		state.observe(damagedGenerationObservation(marker))
		return errDamagedEndMarker
	}
	if expired {
		ended = 0
	}
	ended = max(ended, sentEndedThrough)
	if ended > 0 && generation <= ended {
		state.observe(endedProof(marker).Error())
		return errEndedGeneration
	}
	return nil
}

// register attaches a hook to its Execution, validates admission, and publishes local evidence.
func (r Runner) register(ctx context.Context, state *runState, ev Event, repo gitinfo.Repo) (hubclient.SessionResponse, error) {
	sess, attempt, err := r.registerWithAttempt(ctx, state, ev, repo, "session", nil)
	if err != nil {
		return hubclient.SessionResponse{}, err
	}
	if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
		return hubclient.SessionResponse{}, admitErr
	}
	r.learnScope(sess.Capabilities)
	return sess, nil
}

// registerWithAttempt attaches a hook to its Execution and validates the reply via admitReply
// without writing local evidence files. Callers run finalAdmitAndPublish right before any
// dependent RPC or local work.
func (r Runner) registerWithAttempt(ctx context.Context, state *runState, ev Event, repo gitinfo.Repo, stage string, attempt *registrationAttempt) (hubclient.SessionResponse, *registrationAttempt, error) {
	if attempt == nil {
		attempt = r.newRegistrationAttempt(ctx, state, ev, stage)
	}
	req, hostErr := r.sessionReq(ev, repo)
	generation, sentEndedThrough, err := attempt.preInspect(ctx, 0)
	if err != nil {
		return hubclient.SessionResponse{}, attempt, err
	}
	if hostErr != nil {
		return hubclient.SessionResponse{}, attempt, hostErr
	}
	req.SuccessionProof = attempt.successionEnabled
	attempt.sentGen = generation
	req.Generation = generation
	req.EndedThrough = sentEndedThrough
	if req.Generation <= sentEndedThrough {
		req.Generation = 0
	}
	if req.Generation == 0 {
		req.RetryGeneration = max(attempt.genFloor, sentEndedThrough)
	}
	if req.Generation > 0 || req.RetryGeneration > 0 {
		req.SupersedeProcess = false
	}
	send := r.Hub.RegisterSession
	if repo.Worktree == "" {
		// A session outside git registers on its own route (ADR 034). A hub without it refuses as
		// errOlderHub, and the event is allowed with nothing registered, as before.
		outside, ok := r.Hub.(outsideHub)
		if !ok {
			return hubclient.SessionResponse{}, attempt, errOlderHub
		}
		if ev.Client == ClientAntigravity && req.CWD == "" {
			cwd, err := r.outsideProcessDir()
			if err != nil {
				return hubclient.SessionResponse{}, attempt, err
			}
			req.CWD = cwd
		}
		send = outside.RegisterOutsideSession
	}
	sess, err := send(ctx, req)
	retry, err := attempt.admitReply(ctx, sess, err, req.Generation == 0, true)
	if retry {
		attempt.retryUsed = true
		floor, endedThrough, proofErr := attempt.preInspect(ctx, req.Generation)
		if proofErr != nil {
			return hubclient.SessionResponse{}, attempt, proofErr
		}
		err = checkRestoreFloor(state, ev, attempt.mem, floor, err)
		if hubclient.IsCode(err, "lost") && !attempt.vetoed && ctx.Err() == nil {
			req.RetryGeneration = max(floor, attempt.genFloor)
			req.Generation = 0
			req.SupersedeProcess = false
			req.EndedThrough = max(attempt.endedFloor, endedThrough)
			req.RetryGeneration = max(req.RetryGeneration, req.EndedThrough)
			attempt.retryRecord = attempt.preSnap.Record
			if record := attempt.retryRecord; record.Origin == sessionproof.OriginShim {
				req.PriorGeneration = record.Generation
				req.PriorExecutionID = record.ExecutionID
				req.PriorShimPredecessorID = record.PriorExecutionID
			}
			sess, err = send(ctx, req)
			if hubclient.IsCode(err, "unauthorized") {
				return hubclient.SessionResponse{}, attempt, err
			}
			floor, _, proofErr = attempt.preInspect(ctx, floor)
			if proofErr != nil {
				return hubclient.SessionResponse{}, attempt, proofErr
			}
			err = checkRestoreFloor(state, ev, attempt.mem, floor, err)
			_, err = attempt.admitReply(ctx, sess, err, true, false)
		}
	}
	if hubclient.OlderHub(err) && repo.Worktree == "" {
		return hubclient.SessionResponse{}, attempt, errOlderHub
	}
	if err != nil {
		return hubclient.SessionResponse{}, attempt, err
	}
	return sess, attempt, nil
}

func (r Runner) now() time.Time {
	if r.Now != nil {
		return r.Now()
	}
	return time.Now()
}

const claimKeyDomain = "iris.hook.claim-retry.v1\x00"

// namespaceToolCallID keeps Agent-scoped retry operations distinct across client conversations.
// Length prefixes make the tuple unambiguous; only the digest reaches the hub as tool_call_id.
func namespaceToolCallID(ev Event) string {
	if !ev.NamespaceVerified || ev.ConversationID == "" {
		return ev.ToolCallID
	}
	var input strings.Builder
	input.WriteString(claimKeyDomain)
	for _, part := range []string{string(ev.Client), ev.ConversationID, ev.ToolCallID} {
		input.WriteString(strconv.Itoa(len(part)))
		input.WriteByte(':')
		input.WriteString(part)
	}
	digest := sha256.Sum256([]byte(input.String()))
	return hex.EncodeToString(digest[:])
}

func needsNetwork(ev Event) bool {
	switch ev.Kind {
	case KindSessionStart, KindSubagentStart, KindSessionEnd:
		return true
	case KindPrompt, KindPreInvocation:
		return promptEvent(ev) && carriesPromptContext(ev.Client)
	case KindStop:
		return ev.Client == ClientCursor
	case KindPreTool:
		return ev.ToolClass == ClassEdit
	default:
		return false
	}
}

func decisionFromTouch(t hubclient.TouchResponse) Decision {
	switch strings.ToLower(t.Action) {
	case "deny":
		return Decision{Action: ActionDeny, Reason: t.Message}
	case "ask":
		return Decision{Action: ActionAsk, Reason: t.Message}
	case "warn":
		return Decision{Action: ActionWarn, Reason: t.Message}
	default:
		if t.Message != "" {
			return Decision{Action: ActionAllow, Context: t.Message}
		}
		return Decision{Action: ActionAllow}
	}
}

func (r Runner) finish(state *runState, ev Event, out Output) Output {
	if ev.UnknownTool && ev.ToolName != "" {
		// Redact before truncating so a long credential cannot lose its terminating @.
		name := toolLabel(hubclient.Sanitize(ev.ToolName))
		out.Stderr = append(out.Stderr, []byte("iris: unknown tool "+name+"\n")...)
		// stderr reaches nobody who keeps it, so doctor gets it from the log too (C4).
		state.observe("unknown tool " + name)
	}
	return out
}

// sessionEnv is how a hook confirms the real runner (D5).
// CLAUDE_CODE_SESSION_ID is deliberately absent: nested clients inherit it.
var sessionEnv = map[Client]string{
	ClientGrok:        "GROK_SESSION_ID",
	ClientCopilot:     "COPILOT_AGENT_SESSION_ID",
	ClientCursor:      "CURSOR_CONVERSATION_ID",
	ClientAntigravity: "ANTIGRAVITY_CONVERSATION_ID",
}

func (r Runner) crossLoad(sessionID string, requested Client) (Client, bool) {
	getenv := r.Getenv
	process := r.ancestor()
	var markerEnv func(string) string
	if requested == ClientClaude {
		markerEnv = getenv
	}
	ancestor, hasAncestor := proc.ClientNameOf(proc.Snapshot(process), markerEnv)
	// An agent alias that no executable or marker rule identified stops here before any
	// session variable can match, so it never borrows another session from the environment.
	if !hasAncestor && proc.AgentAlias(process.Name) {
		return "", true
	}
	var found []Client
	if getenv != nil && sessionID != "" {
		for _, c := range []Client{ClientGrok, ClientCopilot, ClientCursor, ClientAntigravity} {
			if getenv(sessionEnv[c]) == sessionID {
				found = append(found, c)
			}
		}
	}
	for _, c := range found {
		if c == requested {
			return "", false
		}
	}
	if len(found) > 0 {
		return found[0], true
	}
	if hasAncestor && Client(ancestor) == requested {
		return "", false
	}
	if hasAncestor && (Client(ancestor) == ClientCursor || Client(ancestor) == ClientGrok) {
		return Client(ancestor), true
	}
	// Cursor 2026.11.22 omits CURSOR_CONVERSATION_ID from cross-loaded Claude hooks. For a Claude
	// hook the pair counts only with no recognized client ancestor, so a real Claude nested in
	// another client keeps its identity. Every other client keeps the v0.1.13 rule: the pair
	// alone identifies Cursor unless the requested client was recognized above.
	if requested != ClientCursor && (requested != ClientClaude || !hasAncestor) && proc.CursorEnvironment(getenv) {
		return ClientCursor, true
	}
	return "", false
}

// unidentifiedAgentObservation records a hook that stopped at an agent alias
// the executable did not identify. It names no client.
const unidentifiedAgentObservation = "cross-load: stopped at an unidentified agent"

// foreignRunner answers a hook running under another client without calling the hub.
func (r Runner) foreignRunner(sessionID string, requested Client, state *runState) (Output, bool) {
	runner, cross := r.crossLoad(sessionID, requested)
	if !cross {
		return Output{}, false
	}
	if runner == "" {
		state.observe(unidentifiedAgentObservation)
		return FallbackAllow(requested), true
	}
	state.observe(crossLoadText(runner))
	// Cursor and unified Grok Build accept Claude's empty response as a no-op for imported Claude
	// hooks. Leave the permission decision to the client's native hook.
	if requested == ClientClaude && (runner == ClientCursor || runner == ClientGrok) {
		return FallbackAllow(requested), true
	}
	return FallbackAllow(runner), true
}

func (r Runner) repoFor(ev Event) (gitinfo.Repo, error) {
	r.timings.BeginLocal(hubclient.LocalRepo)
	defer r.timings.EndLocal(hubclient.LocalRepo)
	// A launcher opts a throwaway checkout into the outside-git path for every hook event.
	if r.Getenv != nil && r.Getenv("IRIS_EPHEMERAL") == "1" {
		return gitinfo.Repo{}, gitinfo.ErrNotRepo
	}
	find := r.Find
	if find == nil {
		find = gitinfo.Find
	}
	var dirs []string
	if ev.CWD != "" {
		dirs = append(dirs, ev.CWD)
	}
	dirs = append(dirs, ev.Workspaces...)
	seen := map[string]bool{}
	var failure error
	for _, dir := range dirs {
		if dir == "" || seen[dir] {
			continue
		}
		seen[dir] = true
		repo, err := find(dir)
		if err == nil {
			return repo, nil
		}
		if !errors.Is(err, gitinfo.ErrNotRepo) {
			failure = err
		}
	}
	if failure != nil {
		return gitinfo.Repo{}, failure
	}
	return gitinfo.Repo{}, gitinfo.ErrNotRepo
}

// osHostname is the machine name a run without Runner.Host registers under. Tests replace it to
// make the system refuse a name.
var osHostname = os.Hostname

func (r Runner) resolveHost() (string, error) {
	hostname := func() (string, error) {
		if r.Host != nil {
			return r.Host(), nil
		}
		// As binding.New does, a host name the system cannot give is an error, not an empty
		// host: the run then fails open without registering under a host it cannot name.
		return osHostname()
	}
	if hub, ok := r.Hub.(interface {
		EffectiveHost(func() (string, error)) (string, error)
	}); ok {
		return hub.EffectiveHost(hostname)
	}
	return hostname()
}

func (r Runner) sessionEnd(ctx context.Context, state *runState, ev Event, repo gitinfo.Repo, allow Output) Output {
	endHub, ok := r.Hub.(sessionEndHub)
	if !ok {
		return r.legacySessionEnd(ctx, state, ev, repo, allow)
	}
	state.at("session")
	attempt := r.newRegistrationAttempt(ctx, state, ev, "session")
	host, hostErr := r.resolveHost()
	generation, _, err := attempt.preInspect(ctx, 0)
	if err != nil {
		return state.fail(err, allow)
	}
	if hostErr != nil {
		return state.fail(hostErr, allow)
	}
	state.at("end")
	resp, err := endHub.EndSession(ctx, hubclient.SessionEndRequest{
		Client:     string(ev.Client),
		Host:       host,
		SessionID:  ev.SessionID,
		Generation: generation,
	})
	if hubclient.OlderHub(err) {
		// With no remembered proof, skip legacy registration on an older hub rather than
		// allocating a phantom generation on exit (ADR 036, decision 5).
		if generation <= 0 {
			return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
		}
		return r.legacySessionEnd(ctx, state, ev, repo, allow)
	}
	if err != nil {
		return state.fail(err, allow)
	}
	if resp.Ended {
		r.forgetEndedSession(ctx, state, ev, resp.Generation, attempt.successionEnabled)
	}
	return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
}

func (r Runner) legacySessionEnd(ctx context.Context, state *runState, ev Event, repo gitinfo.Repo, allow Output) Output {
	state.at("session")
	sess, attempt, err := r.registerWithAttempt(ctx, state, ev, repo, "session", nil)
	if errors.Is(err, errOlderHub) {
		return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
	}
	if err != nil {
		return state.fail(err, allow)
	}
	if ok, admitErr := r.finalAdmitAndPublish(ctx, attempt); !ok {
		return state.fail(admitErr, allow)
	}
	r.learnScope(sess.Capabilities)
	// Session end is a best-effort speed-up. A missed call still expires the lease.
	state.at("end")
	if err := r.Hub.EndExecution(ctx, sess.ExecutionID, sess.Generation); err != nil {
		return state.fail(err, allow)
	}
	r.forgetEndedSession(ctx, state, ev, sess.Generation, attempt.successionEnabled)
	return r.finish(state, ev, Encode(ev, Decision{Action: ActionAllow}))
}

func (r Runner) forgetEndedSession(ctx context.Context, state *runState, ev Event, generation int, successionEnabled bool) {
	r.forgetGrokSessionFile(ev)
	if m := r.memory(); m != nil {
		if files, ok := m.(fileMemory); ok {
			observeLeftover := func(leftover string) {
				state.observe(SessionEvidenceCleanupFailed + " at " + leftover)
			}
			if failed := files.forgetEvidenceObserved(string(ev.Client), ev.SessionID, generation, lockDeadlineFromCtx(ctx), successionEnabled, observeLeftover); failed != "" {
				if successionEnabled {
					state.observe(SessionEvidenceWriteFailed + " at " + failed)
				} else {
					state.observe(damagedGenerationObservation(failed))
				}
			}
		} else {
			m.Forget(string(ev.Client), ev.SessionID, generation)
		}
	}
	// What the session was told goes with it; its wake file stays (ADR 017, decision 3).
	if am, ok := r.memory().(attentionMemory); ok {
		if err := am.forgetAttention(string(ev.Client), ev.SessionID); err != nil {
			r.recordFailureDeadline(ctx, stageSessionFiles, err, nil)
		}
	}
}

func (r Runner) sessionReq(ev Event, repo gitinfo.Repo) (hubclient.SessionRequest, error) {
	anc := r.ancestor()
	host, err := r.resolveHost()
	if err != nil {
		return hubclient.SessionRequest{}, err
	}
	single := proc.SingleSession(anc, string(ev.Client)) && ev.ParentSessionID == ""
	return hubclient.SessionRequest{
		CommonDir:        repo.CommonDir,
		Client:           string(ev.Client),
		SessionID:        ev.SessionID,
		Host:             host,
		CWD:              ev.CWD,
		Worktree:         repo.Worktree,
		WorktreeID:       repo.WorktreeID,
		RemoteURL:        repo.RemoteURL,
		OriginFolder:     repo.OriginFolder,
		RootCommit:       repo.RootCommit,
		Branch:           repo.Branch,
		ParentSessionID:  ev.ParentSessionID,
		ClientPID:        anc.PID,
		ClientPIDStartMS: anc.StartMS,
		SingleSession:    single,
		SupersedeProcess: ev.Kind == KindSessionStart && ev.ParentSessionID == "" && single && anc.PID > 0 && anc.StartMS > 0,
		Source:           "hook",
		OmitSessionLists: ev.Kind != KindSessionStart && ev.Kind != KindSubagentStart,
	}, nil
}

// outsideProcessDir returns a validated absolute directory for an Antigravity hook registering
// on the outside route when the payload supplied no workspace path. It runs only after
// repository discovery already classified the event as outside git, so the hook process
// directory supplies metadata alone and can never select a repository or take claims (ADR 034).
func (r Runner) outsideProcessDir() (string, error) {
	getwd := r.Getwd
	if getwd == nil {
		getwd = os.Getwd
	}
	dir, err := getwd()
	if err != nil {
		return "", err
	}
	if !filepath.IsAbs(dir) {
		return "", failBadProcessDir
	}
	dir = filepath.Clean(dir)
	info, err := os.Stat(dir)
	if err != nil {
		return "", err
	}
	if !info.IsDir() {
		return "", failBadProcessDir
	}
	return dir, nil
}

// nearestAncestor is a Claude hook's walk, which reads Cursor's marker pair because Cursor
// cross-loads Claude plugins only (measured). plainAncestor is every other client's walk,
// ignoring inherited markers so an unresolved agent remains an unidentified boundary unless
// its executable identifies a client.
var (
	nearestAncestor = proc.Nearest
	plainAncestor   = proc.NearestWithoutMarkers
)

func (r Runner) ancestor() proc.Ancestor {
	r.timings.BeginLocal(hubclient.LocalClientProc)
	defer r.timings.EndLocal(hubclient.LocalClientProc)
	fn := r.Ancestor
	if fn == nil {
		fn = plainAncestor
		if Canonical(r.ClientName) == ClientClaude {
			fn = nearestAncestor
		}
	}
	a, err := fn()
	if err != nil {
		return proc.Ancestor{}
	}
	return a
}

const (
	// UnusableEditPath is the observation recorded when an edit hook refuses an
	// ambiguous or malformed path instead of guessing which file it writes.
	UnusableEditPath = "unusable edit path"
	// EscapedEditPath is the observation recorded when an edit hook cannot claim
	// a path because it escapes the checkout(s) Iris tracks.
	EscapedEditPath = "edit path outside worktree"
)

func skipReasonFor(err error) string {
	if errors.Is(err, gitinfo.ErrEscape) {
		return EscapedEditPath
	}
	return UnusableEditPath
}

func observeSkippedPaths(state *runState, skipped map[string]string) {
	// Raw paths only deduplicate refusals within one edit. The log gets the fixed reasons.
	for _, s := range skipped {
		state.observe(s)
	}
}

func (r Runner) allowWithoutClaimPaths(state *runState, ev Event, allow Output, skipped map[string]string) Output {
	if notice := unclaimedNotice(ev.Client, skipped); notice != "" {
		allow = Encode(ev, Decision{Action: ActionAllow, Context: notice})
	}
	for _, reason := range skipped {
		if reason == UnusableEditPath {
			return state.fail(failNoPaths, allow)
		}
	}
	return r.finish(state, ev, allow)
}

func (r Runner) claimPaths(repo gitinfo.Repo, ev Event) (paths []string, from, to string, skipped map[string]string) {
	paths, skipped = repoPaths(repo.Worktree, ev.CWD, ev.Paths)
	if ev.RenameFrom != "" {
		from = resolveOne(repo.Worktree, ev.CWD, ev.RenameFrom, skipped)
	}
	if ev.RenameTo != "" {
		to = resolveOne(repo.Worktree, ev.CWD, ev.RenameTo, skipped)
	}
	if from == "" || to == "" {
		from, to = "", ""
	}
	return paths, from, to, skipped
}

func repoPaths(root, cwd string, paths []string) ([]string, map[string]string) {
	var out []string
	seen := map[string]bool{}
	skipped := map[string]string{}
	for _, p := range paths {
		rel := resolveOne(root, cwd, p, skipped)
		if rel == "" || seen[rel] {
			continue
		}
		seen[rel] = true
		out = append(out, rel)
	}
	return out, skipped
}

func resolveOne(root, cwd, p string, skipped map[string]string) string {
	rel, err := gitinfo.Resolve(root, cwd, p)
	if err != nil {
		skipped[p] = skipReasonFor(err)
		return ""
	}
	if _, err := claimpath.CleanTouch(rel); err != nil {
		skipped[p] = UnusableEditPath
		return ""
	}
	return rel
}

func readPayload(r io.Reader) ([]byte, error) {
	if r == nil {
		return nil, io.EOF
	}
	return io.ReadAll(io.LimitReader(r, 8<<20))
}

// CanarySession is the session id iris doctor's canary payload carries, and CanaryNonce the
// variable it sets in the hook command's environment.
const (
	CanarySession = "iris-canary"
	CanaryNonce   = "IRIS_DOCTOR_NONCE"
)

var canaryNonce = regexp.MustCompile(`^[0-9a-f]{16,64}$`)

// canaryReceipt is the line that proves to iris doctor that its canary reached Iris, not a
// wrapper that answers for it (gap review C3). It goes to stderr, never to the client's stdout,
// and only for the canary's own session with doctor's nonce, which is hex, so nothing else can
// ride on it.
func (r Runner) canaryReceipt(ev Event) []byte {
	nonce := ""
	if r.Getenv != nil {
		nonce = r.Getenv(CanaryNonce)
	}
	if ev.SessionID != CanarySession || !canaryNonce.MatchString(nonce) {
		return nil
	}
	return []byte("iris: canary " + nonce + "\n")
}

// crossLoadText is the observation for a hook of this client that ran in another client's
// session, which loaded this client's configuration (D5).
func crossLoadText(runner Client) string {
	return "cross-load: ran in a session of " + string(runner)
}

// toolLabel bounds a tool name to 64 bytes and replaces bytes outside a plain identifier with ?.
func toolLabel(name string) string {
	b := []byte(name[:min(len(name), 64)])
	for i, c := range b {
		if !labelByte(c) {
			b[i] = '?'
		}
	}
	return string(b)
}

func labelByte(c byte) bool {
	return c >= 'a' && c <= 'z' || c >= 'A' && c <= 'Z' || c >= '0' && c <= '9' || strings.IndexByte("_-.:/", c) >= 0
}

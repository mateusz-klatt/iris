package binding

import (
	"context"
	"os"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// WakeTarget is the positive session binding a native wake may follow. SessionID keeps
// the original identity named by the client; each native adapter validates its syntax.
// Client is empty for Codex to retain the original target snapshots.
type WakeTarget struct {
	SessionID string
	Bound     Bound
	Host      string
	Client    string
	Successor hubclient.WakeProof
}

type wakeReport struct {
	execution  string
	generation int
	reason     hubclient.WakeReason
}

// ReportWake records an observation for the heartbeat of this exact binding.
func (r *Resolver) ReportWake(target WakeTarget, reason hubclient.WakeReason) {
	r.wakeReport.Store(&wakeReport{target.Bound.ExecutionID, target.Bound.Generation, reason})
}

func (r *Resolver) wakeReason(b Bound, source string) hubclient.WakeReason {
	m := r.decided.Load()
	if source != "shim" || r.Client != "codex" || b.Rung != 2 || m == nil || m.mode != root || b.SessionID != m.session {
		return ""
	}
	if r.WakeDisabled {
		return hubclient.WakeOff
	}
	if report := r.wakeReport.Load(); report != nil && report.execution == b.ExecutionID && report.generation == b.Generation {
		return report.reason
	}
	// Let the hub infer waiting for a hook until the worker has an observation.
	if !b.HookSeen {
		return ""
	}
	return hubclient.WakeUnknown
}

// ConfirmSuccessorWake asks the hub for affirmative proof about this exact
// hookless child. An older hub does not return the required match.
func (target WakeTarget) ConfirmSuccessorWake(ctx context.Context, h *hubclient.Client) (bool, error) {
	candidate, err := h.Bind(ctx, hubclient.BindRequest{
		Client: "codex", Host: target.Host, SessionID: target.SessionID, Execution: target.Bound.ExecutionID,
		WakeSuccessor: &target.Successor, SuccessionProof: true,
	})
	if err != nil {
		return false, err
	}
	if candidate.Match != "wake_successor" || candidate.SessionID != target.SessionID {
		return false, nil
	}
	fresh, err := boundFromCandidate(candidate, target.SessionID, 2)
	b := target.Bound
	return err == nil && fresh.ExecutionID == b.ExecutionID && fresh.Generation == b.Generation &&
		fresh.RepositoryID == b.RepositoryID && fresh.Worktree == b.Worktree && fresh.Agent.ID == b.Agent.ID &&
		fresh.Outside == b.Outside && fresh.Class == b.Class, nil
}

// HookWakeBinding requires the hub's confirmation that it matched the session
// and process together, as well as positive hook evidence.
func HookWakeBinding(candidate hubclient.Candidate, session string) (Bound, error) {
	b, err := boundFromCandidate(candidate, session, 3)
	if err != nil || candidate.Match != "process_session" || !b.HookSeen {
		return Bound{}, errInvalidCandidate
	}
	return b, nil
}

// MergeWakeHeartbeat confirms that the reply renews the pinned hook binding.
func MergeWakeHeartbeat(b Bound, candidate hubclient.Candidate) (Bound, error) {
	fresh, err := mergeCandidate(b, candidate)
	if err != nil || !fresh.HookSeen {
		return Bound{}, errInvalidCandidate
	}
	return fresh, nil
}

// RegisterProcessWake reattaches a positive-generation process binding. The
// caller checks its local generation evidence and process before using the reply.
func RegisterProcessWake(ctx context.Context, h *hubclient.Client, req hubclient.SessionRequest) (Bound, error) {
	if req.Generation <= 0 {
		return Bound{}, errGenerationFloor
	}
	req.OmitSessionLists = true
	var resp hubclient.SessionResponse
	if err := postProcessBound(ctx, h, "/v1/sessions", req, &resp); err != nil {
		return Bound{}, err
	}
	return shimRecoveryBinding(resp, req, 3)
}

// NewAntigravityWake constructs a lookup-only Resolver for a detached Antigravity wake
// helper. It never reads IRIS_EXECUTION or registers a fallback Execution, and binds only
// to the hook-registered Execution of ancestor whose session_id equals session.
// The hostname provider is only used when the client has no configured host ID.
func NewAntigravityWake(h *hubclient.Client, session string, ancestor proc.Ancestor, hostname func() (string, error)) *Resolver {
	host, hostErr := h.EffectiveHost(hostname)
	cwd, _ := os.Getwd()
	r := &Resolver{
		Hub:         h,
		Client:      "antigravity",
		Host:        host,
		CWD:         cwd,
		Getenv:      func(string) string { return "" },
		Ancestor:    func() (proc.Ancestor, error) { return ancestor, nil },
		wakeSession: session,
		hostError:   hostErr,
	}
	r.decided.Store(decide("", ""))
	return r
}

// LookupWake performs one lookup-only bind when an Antigravity wake resolver is
// currently unbound, then returns Primary. It never registers a fallback Execution.
func (r *Resolver) LookupWake(ctx context.Context) (WakeTarget, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if r.wakeSession != "" {
		r.lookupHeld(ctx)
	}
	return r.primaryHeld(ctx)
}

func (r *Resolver) lookupAntigravityWakeHeld(ctx context.Context) (Bound, error) {
	if err := r.localBindingError(); err != nil {
		return Bound{}, err
	}
	a := r.ancestor()
	if a.PID <= 0 || a.StartMS <= 0 || !proc.SingleSession(a, "antigravity") {
		return Bound{}, errUnusable
	}
	opted := r.successionEnabled(ctx)
	b, err := r.requestCandidate(ctx, map[string]any{
		"client":              "antigravity",
		"host":                r.Host,
		"cwd":                 r.CWD,
		"client_pid":          a.PID,
		"client_pid_start_ms": a.StartMS,
	}, "", 3, opted)
	if IsCode(err, "ambiguous") {
		if opted {
			b, err = r.matchAntigravityProcess(ctx, a)
		} else {
			b, err = r.bySession(ctx, r.wakeSession, false)
		}
	}
	if err != nil {
		return Bound{}, err
	}
	if b.SessionID != r.wakeSession {
		return Bound{}, errUnusable
	}
	b.Rung = 3
	if err := r.admitHeld(ctx, b, false, opted, sessionproof.Snapshot{}); err != nil {
		return Bound{}, err
	}
	return b, nil
}

// matchAntigravityProcess keeps the tuple in the disambiguating lookup so a
// conversation that moved to another process cannot arm this helper.
func (r *Resolver) matchAntigravityProcess(ctx context.Context, a proc.Ancestor) (Bound, error) {
	candidate, err := r.Hub.Bind(ctx, hubclient.BindRequest{
		Client: r.Client, Host: r.Host, Cwd: r.CWD, SessionID: r.wakeSession,
		ClientPID: int64(a.PID), ClientPIDStartMS: a.StartMS, SuccessionProof: true,
	})
	if err != nil {
		return Bound{}, err
	}
	return HookWakeBinding(candidate, r.wakeSession)
}

// Primary snapshots this process's current native session binding. It does no lookup
// or registration: undecided, lookup-only and fallback registrations cannot arm a wake.
func (r *Resolver) Primary() (WakeTarget, bool) {
	r.mu.Lock()
	defer r.mu.Unlock()
	return r.primaryHeld(context.Background())
}

// StartIfPrimary admits and starts a native operation in the same hold that checks
// its target, so binding replacement or loss cannot slip between those operations.
// start must only initiate the operation: the caller waits and handles its output
// after this method returns. Neither start nor its caller may hold a sessions
// file lock while entering this method.
func (r *Resolver) StartIfPrimary(expected WakeTarget, start func() error) (bool, error) {
	r.mu.Lock()
	defer r.mu.Unlock()
	current, ok := r.primaryHeld(context.Background())
	if !ok || current != expected {
		return false, nil
	}
	if current.Successor.Generation > 0 {
		ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
		defer cancel()
		proved, err := current.ConfirmSuccessorWake(ctx, r.Hub)
		if err != nil || !proved {
			return false, nil
		}
		// The hub check took time. Read the local record and process again.
		if final, ok := r.primaryHeld(ctx); !ok || final != current {
			return false, nil
		}
	}
	if err := start(); err != nil {
		return false, err
	}
	return true, nil
}

// primaryHeld reads only positive cached evidence, with mu held. A binding decision
// alone is insufficient: the resolver must also retain the live hook-registered session.
func (r *Resolver) primaryHeld(ctx context.Context) (WakeTarget, bool) {
	m := r.decided.Load()
	if r.Host == "" || r.bound.ExecutionID == "" || r.bound.Generation <= 0 ||
		r.lost || r.wasLostHeld(r.bound.ExecutionID) {
		return WakeTarget{}, false
	}
	if ex := r.Getenv("IRIS_EXECUTION"); ex != "" && !r.wasLostHeld(ex) {
		return WakeTarget{}, false
	}
	switch r.Client {
	case "codex":
		if m == nil || m.mode != root || r.bound.Rung != 2 {
			return WakeTarget{}, false
		}
		opted := r.successionEnabled(ctx)
		target := WakeTarget{SessionID: m.session, Bound: r.bound, Host: r.Host}
		if r.bound.Class.IsHooklessSuccession() && opted {
			return r.successorWakeHeld(ctx, target)
		}
		if (opted || r.bound.Classified) && !r.bound.HookSeen ||
			r.admitHeld(ctx, r.bound, false, opted, sessionproof.Snapshot{}) != nil {
			return WakeTarget{}, false
		}
		return target, true
	case "antigravity":
		if m == nil || m.mode != legacy || r.wakeSession == "" || r.own || r.bound.Rung != 3 || r.bound.SessionID != r.wakeSession ||
			r.admitHeld(ctx, r.bound, false, r.successionEnabled(ctx), sessionproof.Snapshot{}) != nil {
			return WakeTarget{}, false
		}
		return WakeTarget{SessionID: r.wakeSession, Bound: r.bound, Host: r.Host, Client: "antigravity"}, true
	default:
		return WakeTarget{}, false
	}
}

// successorWakeHeld uses the same local lineage check as a shim heartbeat.
// The process proof is measured again for each wake admission.
func (r *Resolver) successorWakeHeld(ctx context.Context, target WakeTarget) (WakeTarget, bool) {
	b := target.Bound
	if b.SessionID != target.SessionID || b.RepositoryID == "" || b.Agent.ID == "" ||
		!r.successionEligible(ctx, target.SessionID) {
		return WakeTarget{}, false
	}
	a := r.ancestor()
	if !sameClientProcess(a, "codex") || a.PID <= 0 || a.StartMS <= 0 {
		return WakeTarget{}, false
	}
	snap, err := r.inspectEvidence(ctx, target.SessionID, true)
	if err != nil || r.checkCandidate(b, r.processGenerationHeld(b.SessionID), true, true, true, snap) != nil {
		return WakeTarget{}, false
	}
	target.Successor = hubclient.WakeProof{
		Generation: b.Generation, PriorExecutionID: b.Class.PriorExecutionID, EndedThrough: snap.Ended,
		PID: int64(a.PID), StartMS: a.StartMS,
	}
	return target, true
}

func sameClientProcess(a proc.Ancestor, client string) bool {
	name, _ := proc.ClientNameOf(proc.Snapshot(a), nil)
	return name == client
}

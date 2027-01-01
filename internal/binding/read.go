package binding

import (
	"context"
	"errors"
	"sync/atomic"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// setBoundHeld replaces the binding with mu held, and publishes it for ReadCall, which never takes mu.
func (r *Resolver) setBoundHeld(b Bound) {
	r.bound = b
	r.unadmitted.Store(nil)
	r.published.Store(&b)
}

// keepUnadmittedHeld keeps a registration whose session's files couldn't be read in time, so that the next
// call or tick can admit it. Until then it isn't for ReadCall, not even when the hub finds it.
func (r *Resolver) keepUnadmittedHeld(b Bound) {
	r.bound = b
	r.unadmitted.Store(&b)
}

// ReadCall names the session that a tool call reads for, and writes nothing, here or at the hub: it
// registers, renews, recovers and keeps nothing, and it leaves the process's mode undecided (ADR 057).
// It never takes mu. Another call holds that while it waits for the hub's writer, or for up to Grace
// while a first bind waits for the session's hook, and a read goes on meanwhile.
//
// It is for the session that ResolveCall would bind now. A binding that this process keeps is used as it
// stands, because the hub checks it with the read. Without one the hub looks for a live session. In both
// cases the session's files on this computer can refuse it, as they refuse one to ResolveCall.
//
// If SessionGone holds for the error, the session has to bind in the ordinary way first.
func (r *Resolver) ReadCall(ctx context.Context, handle, session, thread string) (Bound, error) {
	if err := r.localBindingError(); err != nil {
		return Bound{}, err
	}
	b, m, err := r.sessionToRead(ctx, handle, session, thread)
	if err == nil {
		err = r.refusedByFiles(ctx, b, r.isOwnIn(m, b), handle == "" && r.shimSessionIn(m, b))
	}
	if err != nil {
		return Bound{}, err
	}
	return b, nil
}

// sessionToRead finds the session of ReadCall, and the mode in which the call binds: the process's, or the one
// that this call would decide. It is nil while the override binds every call.
//
// Another call can decide the mode and bind its own session between the two looks that this takes at the
// process. So for a call that names its session, a kept binding counts only if it is that session's.
func (r *Resolver) sessionToRead(ctx context.Context, handle, session, thread string) (b Bound, m *callMode, err error) {
	if m = r.decided.Load(); m == nil {
		// Until the process has found the override lost, it binds every call, whatever the call names.
		if override := r.Getenv("IRIS_EXECUTION"); override != "" && !r.foundLost(override) {
			if b = loaded(&r.published); b.ExecutionID != override {
				b, err = r.existing(ctx, 1, hubclient.ExistingRequest{Execution: override})
			}
			return b, nil, err
		}
		m = decide(session, thread)
	}
	kept := loaded(&r.published)
	if m.mode == legacy {
		if r.foundLost(handle) {
			handle = "" // it counts for nothing any more, as in resolve
		}
		if b = kept; b.ExecutionID == "" || handle != "" && handle != b.ExecutionID {
			b, err = r.existingByEvidence(ctx, handle)
		}
		return b, m, err
	}
	if session == "" && m.mode == root {
		session = m.session
	}
	if session == "" {
		return Bound{}, m, errNoSession
	}
	if b = kept; b.SessionID != session {
		b, err = r.existing(ctx, 2, hubclient.ExistingRequest{SessionID: session})
	}
	return b, m, err
}

// refusedByFiles refuses b as ResolveCall does, by the end marker of its session and, for an own session,
// by the hook's live generation and the one that the process remembers. It records nothing, because what a
// read leaves behind must not depend on what it found. The next ordinary call reports the same to doctor.
// shims says that the call is one of the shim's own session, without a handle.
func (r *Resolver) refusedByFiles(ctx context.Context, b Bound, own, shims bool) error {
	var live, ended int
	var err error
	endsWith := b.Generation
	if b.Class.IsHooklessSuccession() {
		live, ended, err = r.successorFiles(ctx, b, shims)
		endsWith = b.Class.PriorGeneration // no hook knows the child, so the session ends with the one before
	} else {
		live, ended, err = r.fileGenerations(r.Peek, b.SessionID)
	}
	if err != nil {
		return err
	}
	if endsWith <= ended || own && b.Generation < max(live, rememberedGeneration(loaded(&r.remembered), b.SessionID)) {
		return errGenerationFloor
	}
	return nil
}

// successorFiles reads the files of a successor that this process keeps and that no hook has seen. Nothing but
// the exact record of the shim stands for it. So checkCandidate admits it only to a call of the shim's own
// session without a handle, while the client lives, and with that record. The same goes for a read, apart
// from the setting for succession, which a read doesn't look up.
func (r *Resolver) successorFiles(ctx context.Context, b Bound, shims bool) (live, ended int, err error) {
	if !shims {
		return 0, 0, errGenerationFloor
	}
	deadline, _ := ctx.Deadline()
	snap, err := r.PeekExact(r.Client, b.SessionID, deadline)
	switch {
	case err != nil:
		return 0, 0, errEvidenceTimeout
	case snap.AnyDamaged():
		return 0, 0, errMalformedGeneration
	case r.ParentAlive == nil || !r.ParentAlive(): // after the files, because it can exit while they are read
		return 0, 0, errGenerationFloor
	case !provesSuccessor(snap, b):
		return 0, 0, errGenerationFloor
	}
	return snap.Generation, snap.Ended, nil
}

// isOwnIn says that b is this process's own session for a call that binds in the mode m, by the rules of
// ResolveCall. m is nil while nothing is decided.
func (r *Resolver) isOwnIn(m *callMode, b Bound) bool {
	if m != nil && m.mode != legacy {
		return b.SessionID == m.session
	}
	return r.processRung(b, loaded(&r.remembered)) > 0
}

// foundLost is wasLostHeld for a caller without mu.
func (r *Resolver) foundLost(id string) bool {
	_, lost := r.lostHandles.Load(id)
	return lost
}

// loaded is the binding that p has published, or an empty one.
func loaded(p *atomic.Pointer[Bound]) Bound {
	if b := p.Load(); b != nil {
		return *b
	}
	return Bound{}
}

// SessionGone says that a read has no live session, by the hub or by the files on this computer, so that it
// has to bind in the ordinary way first. The hub answers execution_unavailable for a session that it no
// longer has, after a restore or retention, and for one of another host. Both look alike to this host, and
// the ordinary way tells them apart.
func SessionGone(err error) bool {
	var e *hubclient.Error
	return errors.As(err, &e) && (e.Code == "lost" || e.Code == "unbound" ||
		e.Code == "unauthorized" && e.Reason() == hubclient.ExecutionUnavailableReason)
}

// existingByEvidence looks for the session in the order of resolve: the session that the environment
// names, the client process and then the handle on the call.
func (r *Resolver) existingByEvidence(ctx context.Context, handle string) (Bound, error) {
	var err error = &hubclient.Error{Code: "unbound", Message: "Iris cannot identify this session safely."}
	if session := r.envSession(); session != "" {
		var b Bound
		if b, err = r.existing(ctx, 2, hubclient.ExistingRequest{SessionID: session}); !IsCode(err, "unbound") {
			return b, err
		}
	}
	if a := r.ancestor(); a.PID > 0 && a.StartMS > 0 {
		var b Bound
		if b, err = r.existing(ctx, 3, hubclient.ExistingRequest{ClientPID: int64(a.PID), ClientPIDStartMS: a.StartMS}); !unusableAnswer(err) {
			return b, err
		}
	}
	if handle != "" {
		return r.existing(ctx, 4, hubclient.ExistingRequest{Execution: handle})
	}
	return Bound{}, err
}

// existing asks the hub for a live session by one evidence, which is the rung's. An Execution that this
// process found lost stays lost for it, as in resolveHeld, and one that it hasn't admitted yet has to wait
// for that. An answer that doesn't say which session it found can't be checked against the files of that
// session, so it finds none.
func (r *Resolver) existing(ctx context.Context, rung int, by hubclient.ExistingRequest) (Bound, error) {
	by.Client, by.Host = r.Client, r.Host
	found, err := r.Hub.BindExisting(ctx, by)
	if err != nil {
		return Bound{}, err
	}
	if found.SessionID == "" || r.foundLost(found.ExecutionID) || found.ExecutionID == loaded(&r.unadmitted).ExecutionID {
		return Bound{}, errInvalidCandidate
	}
	return boundFromCandidate(hubclient.Candidate{
		ExecutionID: found.ExecutionID, Generation: found.Generation, RepositoryID: found.RepositoryID, SessionID: found.SessionID,
	}, by.SessionID, rung)
}

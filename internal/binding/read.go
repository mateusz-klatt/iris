package binding

import (
	"context"
	"errors"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

// setBoundHeld replaces the binding with mu held, and publishes it for ReadCall, which never takes mu.
func (r *Resolver) setBoundHeld(b Bound) {
	r.bound = b
	r.published.Store(&b)
}

// ReadCall names the session that a tool call reads for, and writes nothing, here or at the hub: it
// registers, renews, recovers and keeps nothing, and it leaves the process's mode undecided (ADR 057).
// It never takes mu. Another call holds that while it waits for the hub's writer, or for up to Grace
// while a first bind waits for the session's hook, and a read goes on meanwhile.
//
// A binding that this process keeps is used as it stands, because the hub checks it with the read.
// Without one the hub looks for a live session by the evidence that ResolveCall uses, in the same
// order. If SessionGone holds for the error, the session has to bind in the ordinary way first.
func (r *Resolver) ReadCall(ctx context.Context, handle, session, thread string) (Bound, error) {
	if err := r.localBindingError(); err != nil {
		return Bound{}, err
	}
	override := ""
	m := r.decided.Load()
	if m == nil {
		// Until a call has found the override lost, it binds every call, whatever the call names. Only then
		// is the mode decided, so a decided process doesn't ask for the override again.
		if override = r.Getenv("IRIS_EXECUTION"); override != "" {
			m = &callMode{mode: legacy}
		} else {
			m = decide(session, thread)
		}
	}
	if _, lost := r.lostHandles.Load(handle); lost {
		handle = "" // a handle that this process found lost counts for nothing, as in resolve
	}
	var kept Bound
	if b := r.published.Load(); b != nil {
		kept = *b
	}
	switch {
	case m.mode == legacy:
		if kept.ExecutionID != "" && (handle == "" || handle == kept.ExecutionID) {
			return kept, nil
		}
		return r.existingByEvidence(ctx, override, handle)
	case m.mode == root && (session == "" || session == m.session):
		if kept.ExecutionID != "" {
			return kept, nil
		}
		session = m.session
	case session == "":
		return Bound{}, errNoSession
	}
	return r.existing(ctx, hubclient.ExistingRequest{SessionID: session})
}

// SessionGone says that the hub has no live session for a read, so that it has to bind in the ordinary
// way first. The hub answers execution_unavailable for a session that it no longer has, after a
// restore or retention, and for one of another host. Both look alike to this host, and the ordinary
// way tells them apart.
func SessionGone(err error) bool {
	var e *hubclient.Error
	return errors.As(err, &e) && (e.Code == "lost" || e.Code == "unbound" ||
		e.Code == "unauthorized" && e.Reason() == hubclient.ExecutionUnavailableReason)
}

// existingByEvidence looks for the session in the order of resolve: the override, the session that the
// environment names, the client process and then the handle on the call.
func (r *Resolver) existingByEvidence(ctx context.Context, override, handle string) (Bound, error) {
	if override != "" {
		return r.existing(ctx, hubclient.ExistingRequest{Execution: override})
	}
	var err error = &hubclient.Error{Code: "unbound", Message: "Iris cannot identify this session safely."}
	if session := r.envSession(); session != "" {
		var b Bound
		if b, err = r.existing(ctx, hubclient.ExistingRequest{SessionID: session}); !IsCode(err, "unbound") {
			return b, err
		}
	}
	if a := r.ancestor(); a.PID > 0 && a.StartMS > 0 {
		var b Bound
		if b, err = r.existing(ctx, hubclient.ExistingRequest{ClientPID: int64(a.PID), ClientPIDStartMS: a.StartMS}); !unusableAnswer(err) {
			return b, err
		}
	}
	if handle != "" {
		return r.existing(ctx, hubclient.ExistingRequest{Execution: handle})
	}
	return Bound{}, err
}

func (r *Resolver) existing(ctx context.Context, by hubclient.ExistingRequest) (Bound, error) {
	by.Client, by.Host = r.Client, r.Host
	found, err := r.Hub.BindExisting(ctx, by)
	return Bound{ExecutionID: found.ExecutionID, Generation: found.Generation, RepositoryID: found.RepositoryID}, err
}

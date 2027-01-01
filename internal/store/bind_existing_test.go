package store

import (
	"context"
	"database/sql"
	"fmt"
	"reflect"
	"testing"
	"time"
)

// lookupHub is a hub with a live session on the computer desk, which an agent there looks up with that
// computer's own token, in order to read (ADR 057).
type lookupHub struct {
	s       *Store
	clock   *fakeClock
	file    string
	desk    Principal
	session map[string]any
	// other is another connection to the database. It sees only what the hub has committed.
	other *Store
}

func newLookupHub(t *testing.T) *lookupHub {
	t.Helper()
	s, clock, file := testStore(t)
	return &lookupHub{s: s, clock: clock, file: file, desk: machineTestPrincipal(t, s, "desk-token", "desk"),
		session: call(t, s, "sessions", deskSession("first")), other: otherConnection(t, file)}
}

func otherConnection(t *testing.T, file string) *Store {
	t.Helper()
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	db.SetMaxOpenConns(1) // PRAGMA data_version counts for one connection what the others commit
	return &Store{db: db}
}

// deskSession is what a hook on desk says of a session. Its client process runs one session at a time.
func deskSession(session string) Request {
	return Request{Client: "claude", Host: "desk", SessionID: session, Source: "hook", Cwd: "/src/tool", Worktree: "/src/tool",
		RemoteURL: "https://example.com/team/tool.git", RootCommit: "root", ClientPID: 4242, ClientPIDStartMS: 77, SingleSession: true}
}

// selectors are the ways to name a session that was registered with r.
func selectors(r Request, handle any) map[string]Request {
	byHandle := Request{Client: r.Client, Host: r.Host}
	bySession, byProcess := byHandle, byHandle
	byHandle.Execution, _ = handle.(string)
	bySession.SessionID = r.SessionID
	byProcess.ClientPID, byProcess.ClientPIDStartMS = r.ClientPID, r.ClientPIDStartMS
	byBoth := byProcess
	byBoth.SessionID = r.SessionID
	return map[string]Request{"handle": byHandle, "session": bySession, "process": byProcess, "session and process": byBoth}
}

func (h *lookupHub) selectors() map[string]Request {
	return selectors(deskSession("first"), h.session["execution_id"])
}

// seen is what the other connection finds: a number that each commit of the hub moves, and the rows
// that a lookup could touch.
func (h *lookupHub) seen(t *testing.T) string {
	t.Helper()
	return fmt.Sprint(rowCount(t, h.other, "PRAGMA data_version"), tableState(t, h.other, "HostToken Execution"))
}

// find looks up a session, and checks what holds for every answer, also for a refusal: it leaves no
// trace, and it is the same while a transaction of the hub holds the writer.
func (h *lookupHub) find(t *testing.T, p Principal, by Request) (map[string]any, error) {
	t.Helper()
	before := h.seen(t)
	out, err := h.s.BindExisting(t.Context(), p, by)
	if after := h.seen(t); after != before {
		t.Errorf("the lookup left a trace:\nbefore %s\nafter  %s", before, after)
	}
	// A call that needs the writer waits until its own deadline passes, or for SQLite's five seconds.
	ctx, cancel := context.WithTimeout(t.Context(), 4*time.Second)
	defer cancel()
	var again map[string]any
	var refused error
	if held := h.s.transact(t.Context(), "held", func(*transaction) error {
		again, refused = h.s.BindExisting(ctx, p, by)
		return ctx.Err()
	}); held != nil {
		t.Errorf("the lookup waited for the writer: %v", held)
	}
	if !reflect.DeepEqual(again, out) || !reflect.DeepEqual(refused, err) {
		t.Errorf("while the writer is held the answer is %v, %v, otherwise %v, %v", again, refused, out, err)
	}
	return out, err
}

// refuses looks up a session that isn't there for p, and returns the refusal.
func (h *lookupHub) refuses(t *testing.T, p Principal, by Request, code, reason string) error {
	t.Helper()
	out, err := h.find(t, p, by)
	machineTestError(t, err, code, reason)
	if out != nil {
		t.Errorf("a refusal comes with %v", out)
	}
	return err
}

// bindRefuses checks that bind refuses the same request with the same words.
func (h *lookupHub) bindRefuses(t *testing.T, p Principal, by Request, want error) {
	t.Helper()
	if _, err := h.s.CallAuthorized(t.Context(), p, "bind", by); !reflect.DeepEqual(err, want) {
		t.Errorf("bind answers %v, the lookup %v", err, want)
	}
}

// The answer names the session for the read that follows, and its ID for the caller's own check of the files
// that it has of that session. There is nothing else: bind's other fields serve clients that go on to write.
func TestALookupFindsALiveSessionByEachSelector(t *testing.T) {
	h := newLookupHub(t)
	want := map[string]any{}
	for _, field := range []string{"execution_id", "generation", "repository_id", "session_id"} {
		want[field] = h.session[field]
	}
	if want["session_id"] != "first" {
		t.Fatalf("the session has no ID: %v", want)
	}
	for name, by := range h.selectors() {
		t.Run(name, func(t *testing.T) {
			if got, err := h.find(t, h.desk, by); err != nil || !reflect.DeepEqual(got, want) {
				t.Errorf("found %v, %v, want %v", got, err, want)
			}
		})
	}
}

// Bind still serves a token without a host, and the owner, while a deployment moves to host-bound
// tokens. The lookup is new, so it never has.
func TestALookupNeedsTheTokenOfTheSessionsHost(t *testing.T) {
	h := newLookupHub(t)
	owner := Principal{Kind: OwnerPrincipal}
	legacy := machineTestPrincipal(t, h.s, "legacy-token", "")
	laptop := machineTestPrincipal(t, h.s, "laptop-token", "laptop")
	revoked := machineTestPrincipal(t, h.s, "old-token", "desk")
	if _, err := h.s.RevokeToken(t.Context(), "old-token"); err != nil {
		t.Fatal(err)
	}
	unknown := Principal{Kind: HostPrincipal, CredentialDigest: make([]byte, 32)}
	for name, by := range h.selectors() {
		t.Run(name, func(t *testing.T) {
			_ = h.refuses(t, legacy, by, "unauthorized", "host_binding_required")
			_ = h.refuses(t, owner, by, "unauthorized", "host_binding_required")
			h.bindRefuses(t, laptop, by, h.refuses(t, laptop, by, "unauthorized", "host_mismatch"))
			// The hub has checked the token before, but it can be revoked in between.
			refusal := h.refuses(t, revoked, by, "unauthorized", "")
			if other := h.refuses(t, unknown, by, "unauthorized", ""); !reflect.DeepEqual(refusal, other) {
				t.Errorf("a revoked token gets %v, an unknown one %v", refusal, other)
			}
			h.bindRefuses(t, revoked, by, refusal)
		})
	}
	h.s.hostTokensEnforced = true
	for name, by := range h.selectors() {
		t.Run(name+" with enforced host tokens", func(t *testing.T) {
			h.bindRefuses(t, owner, by, h.refuses(t, owner, by, "unauthorized", "host_binding_required"))
		})
	}
}

// A credential that can't look anything up here must not learn anything either. What bind says to one without
// a host depends on the session that the request names. So the lookup refuses it before it looks at one.
func TestALookupRefusesAnUnfitCredentialWhateverItAsksFor(t *testing.T) {
	h := newLookupHub(t)
	session := func(name string, pid int64) Request {
		r := deskSession(name)
		r.ClientPID = pid
		return r
	}
	person := call(t, h.s, "sessions", session("person", 4343))["execution_id"].(string)
	execAll(t, h.s, "UPDATE Execution SET client='human' WHERE session_id='person'")
	ended := call(t, h.s, "sessions", session("ended", 4444))["execution_id"].(string)
	call(t, h.s, "sessions_end", Request{Client: "claude", Host: "desk", SessionID: "ended", Generation: 1})
	elsewhere := session("theirs", 4545)
	elsewhere.Host = "laptop"
	foreign := call(t, h.s, "sessions", elsewhere)["execution_id"].(string)

	requests := h.selectors()
	for name, by := range map[string]Request{
		"a person's session": {Client: "claude", Host: "desk", Execution: person}, "an ended session": {Client: "claude", Host: "desk", Execution: ended},
		"another host's session": {Client: "claude", Host: "desk", Execution: foreign}, "an unknown handle": {Client: "claude", Host: "desk", Execution: "ex_missing"},
		"an unknown session": {Client: "claude", Host: "desk", SessionID: "unknown"}, "a person": {Client: "human", Host: "desk"},
		"half a process": {Client: "claude", Host: "desk", ClientPID: 4242}, "no host": {Client: "claude", SessionID: "first"}, "nothing": {},
	} {
		requests[name] = by
	}
	owner := Principal{Kind: OwnerPrincipal}
	both := h.desk
	both.SessionDigest = make([]byte, 32)
	for name, c := range map[string]struct {
		p            Principal
		code, reason string
	}{
		"the owner":                     {owner, "unauthorized", "host_binding_required"},
		"a token without a host":        {machineTestPrincipal(t, h.s, "legacy-token", ""), "unauthorized", "host_binding_required"},
		"a person at the console":       {Principal{Kind: ConsolePrincipal, SessionDigest: make([]byte, 32)}, "unauthorized", "host_binding_required"},
		"a connector":                   {Principal{Kind: ConnectorPrincipal, CredentialDigest: make([]byte, 32)}, "unauthorized", "host_binding_required"},
		"an unknown token":              {Principal{Kind: HostPrincipal, CredentialDigest: make([]byte, 32)}, "unauthorized", ""},
		"no token":                      {Principal{Kind: HostPrincipal}, "unauthorized", ""},
		"a token and a console session": {both, "forbidden", ""},
	} {
		t.Run(name, func(t *testing.T) {
			first := h.refuses(t, c.p, requests["handle"], c.code, c.reason)
			for asked, by := range requests {
				if err := h.refuses(t, c.p, by, c.code, c.reason); !reflect.DeepEqual(err, first) {
					t.Errorf("for %s the answer is %v, for a live session %v", asked, err, first)
				}
			}
		})
	}
	// The owner does learn from bind which of two handles is a person's, so this test would see the difference.
	_, toPerson := h.s.CallAuthorized(t.Context(), owner, "bind", requests["a person's session"])
	_, toEnded := h.s.CallAuthorized(t.Context(), owner, "bind", requests["an ended session"])
	machineTestError(t, toPerson, "forbidden", "")
	machineTestError(t, toEnded, "lost", "")
}

// Nobody learns from a handle that another computer has a session.
func TestALookupTreatsAForeignHandleLikeAnUnknownOne(t *testing.T) {
	h := newLookupHub(t)
	elsewhere := deskSession("theirs")
	elsewhere.Host = "laptop"
	foreign := call(t, h.s, "sessions", elsewhere)["execution_id"]
	var refusals []error
	for _, handle := range []any{"ex_missing", foreign} {
		by := selectors(deskSession("first"), handle)["handle"]
		refusals = append(refusals, h.refuses(t, h.desk, by, "unauthorized", "execution_unavailable"))
		h.bindRefuses(t, h.desk, by, refusals[0])
	}
	if !reflect.DeepEqual(refusals[0], refusals[1]) {
		t.Errorf("an unknown handle gets %v, a foreign one %v", refusals[0], refusals[1])
	}
}

// The hub knows a handle of the host, so it can say that the session is lost. The other selectors only
// look among the live sessions.
func TestALookupDoesNotFindASessionThatIsNotLive(t *testing.T) {
	afterRestart := func(also string) func(*testing.T, *lookupHub) {
		return func(t *testing.T, h *lookupHub) {
			h.s = restart(t, h.s, h.file, h.clock)
			execAll(t, h.s, also)
		}
	}
	for name, tc := range map[string]struct {
		change   func(*testing.T, *lookupHub)
		byHandle string
	}{
		"it ended":          {func(t *testing.T, h *lookupHub) { call(t, h.s, "end", sessionIn(h.session)) }, "lost"},
		"its lease ran out": {func(_ *testing.T, h *lookupHub) { h.clock.advance(16 * time.Minute) }, "lost"},
		"its loss is recorded": {func(t *testing.T, h *lookupHub) {
			h.clock.advance(16 * time.Minute)
			call(t, h.s, "expire", Request{})
		}, "lost"},
		// A restart does both of these to a session. Each one is enough.
		"it is recovering":            {afterRestart("UPDATE Execution SET boot_epoch=(SELECT boot_epoch FROM Meta)"), "lost"},
		"it is from before a restart": {afterRestart("UPDATE Execution SET recovery_deadline=NULL"), "lost"},
		"it is another client's":      {func(t *testing.T, h *lookupHub) { execAll(t, h.s, "UPDATE Execution SET client='codex'") }, "unbound"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newLookupHub(t)
			tc.change(t, h)
			refusals := map[string]error{}
			for name, by := range h.selectors() {
				code := "unbound"
				if name == "handle" {
					code = tc.byHandle
				}
				refusals[name] = h.refuses(t, h.desk, by, code, "")
			}
			// Bind records the loss, so it comes last.
			for name, by := range h.selectors() {
				h.bindRefuses(t, h.desk, by, refusals[name])
			}
		})
	}
	t.Run("there was none", func(t *testing.T) {
		h := newLookupHub(t)
		other := deskSession("other")
		other.ClientPID = 5000
		for _, by := range selectors(other, "") { // without a handle the first one names nothing at all
			h.bindRefuses(t, h.desk, by, h.refuses(t, h.desk, by, "unbound", ""))
		}
	})
}

// These say nothing about a session, so the lookup refuses them before it looks for one.
func TestALookupRefusesARequestThatBindRefuses(t *testing.T) {
	h := newLookupHub(t)
	for name, tc := range map[string]struct {
		selector, code string
		change         func(*Request)
	}{
		"without a host":              {"session", "bad_request", func(r *Request) { r.Host = "" }},
		"with half a process":         {"session and process", "bad_request", func(r *Request) { r.ClientPIDStartMS = 0 }},
		"for a person in the console": {"session", "forbidden", func(r *Request) { r.Client = "human" }},
	} {
		t.Run(name, func(t *testing.T) {
			by := h.selectors()[tc.selector]
			tc.change(&by)
			h.bindRefuses(t, h.desk, by, h.refuses(t, h.desk, by, tc.code, ""))
		})
	}
}

// After /clear without a SessionEnd a client process has two live sessions. A lookup by the process
// doesn't guess, and the other selectors still tell them apart.
func TestALookupDoesNotChooseBetweenTwoSessionsOfAProcess(t *testing.T) {
	h := newLookupHub(t)
	second := deskSession("second")
	session := call(t, h.s, "sessions", second)
	for name, by := range selectors(second, session["execution_id"]) {
		t.Run(name, func(t *testing.T) {
			if name == "process" {
				h.bindRefuses(t, h.desk, by, h.refuses(t, h.desk, by, "ambiguous", ""))
			} else if got, err := h.find(t, h.desk, by); err != nil || got["execution_id"] != session["execution_id"] {
				t.Errorf("found %v, %v, want %v", got, err, session["execution_id"])
			}
		})
	}
}

// A shim has continued the session after its loss, and no hook has confirmed that yet. Bind gives it
// only to a client that says it can handle one. The lookup has no way to say so.
func TestALookupDoesNotFindAHooklessSuccessionChild(t *testing.T) {
	h := newLookupHub(t)
	h.clock.advance(16 * time.Minute)
	r := deskSession("first")
	child := call(t, h.s, "succeed", Request{Client: r.Client, Host: r.Host, SessionID: r.SessionID, Source: "shim", PriorGeneration: 1,
		PriorExecutionID: h.session["execution_id"].(string), ClientPID: r.ClientPID, ClientPIDStartMS: r.ClientPIDStartMS})
	for name, by := range selectors(r, child["execution_id"]) {
		t.Run(name, func(t *testing.T) {
			if name == "session and process" {
				// Only a hook's session is found by both, whatever the client says.
				h.bindRefuses(t, h.desk, by, h.refuses(t, h.desk, by, "unbound", ""))
				return
			}
			h.bindRefuses(t, h.desk, by, h.refuses(t, h.desk, by, "lost", ""))
			by.SuccessionProof = true
			if got := machineTestCall(t, h.s, h.desk, "bind", by); got["execution_id"] != child["execution_id"] {
				t.Errorf("bind gives %v back, want %v", got["execution_id"], child["execution_id"])
			}
		})
	}
}

// Losing the repository ends the member's sessions there, so none should still be live. A lookup
// refuses one all the same, and doesn't say whether the member may still read there.
func TestALookupWithAMembersTokenNeedsWriteAccess(t *testing.T) {
	m := newMemberHub(t)
	h := &lookupHub{s: m.s, desk: m.home, other: otherConnection(t, m.file)}
	r := projectCheckout(memberHost, "alpha")
	r.SingleSession = true
	session := machineTestCall(t, m.s, m.home, "sessions", r)
	for name, by := range selectors(r, session["execution_id"]) {
		t.Run(name, func(t *testing.T) {
			m.grant(t, "alpha", "rw")
			if got, err := h.find(t, m.home, by); err != nil || got["repository_id"] != m.repos["alpha"] {
				t.Errorf("found %v, %v, want a session in %v", got, err, m.repos["alpha"])
			}
			m.grant(t, "alpha", "ro")
			readOnly := h.refuses(t, m.home, by, "forbidden", "")
			h.bindRefuses(t, m.home, by, readOnly)
			execAll(t, m.s, "DELETE FROM ConsoleRepositoryAccess")
			if none := h.refuses(t, m.home, by, "forbidden", ""); !reflect.DeepEqual(none, readOnly) {
				t.Errorf("without a grant the answer is %v, with a read-only one %v", none, readOnly)
			}
		})
	}
}

// The hub attaches a use to each machine call, and afterwards writes the host mismatch that it finds
// there. A lookup must leave none to write.
func TestALookupNotesNoHostMismatch(t *testing.T) {
	h := newLookupHub(t)
	laptop := "laptop"
	tokens := map[string]Principal{"laptop-token": machineTestPrincipal(t, h.s, "laptop-token", laptop), "legacy-token": machineTestPrincipal(t, h.s, "legacy-token", "")}
	if err := h.s.SetObservationHost(t.Context(), "legacy-token", &laptop); err != nil {
		t.Fatal(err)
	}
	by := h.selectors()["session"]
	for token, reason := range map[string]string{"laptop-token": "host_mismatch", "legacy-token": "host_binding_required"} {
		t.Run(token, func(t *testing.T) {
			var use MachineUse
			ctx := WithMachineUse(t.Context(), &use)
			written := func() int {
				h.s.RecordMachineUse(ctx, use, false)
				return rowCount(t, h.other, "SELECT COUNT(*) FROM HostToken WHERE name=? AND COALESCE(denied_mismatch_ms,observed_mismatch_ms) IS NOT NULL", token)
			}
			_, err := h.s.BindExisting(ctx, tokens[token], by)
			machineTestError(t, err, "unauthorized", reason)
			if written() != 0 {
				t.Error("the lookup noted a host mismatch, and the hub wrote it")
			}
			_, _ = h.s.CallAuthorized(ctx, tokens[token], "bind", by)
			if written() != 1 {
				t.Error("bind noted no host mismatch either, so this test shows nothing")
			}
		})
	}
}

// While the hub itself stood still nobody could renew a lease. Bind first gives the leases some time
// back, which is a write. So a read finds the session only after someone has bound.
func TestALeaseThatRanOutWhileTheHubStoodStillNeedsBind(t *testing.T) {
	for name, code := range map[string]string{"handle": "lost", "session": "unbound", "process": "unbound", "session and process": "unbound"} {
		t.Run(name, func(t *testing.T) {
			h := newLookupHub(t)
			h.s.SetStreamSweep(true)
			h.clock.advance(15*time.Minute + 30*time.Second)
			by := h.selectors()[name]
			_ = h.refuses(t, h.desk, by, code, "")
			before := h.seen(t)
			if got := machineTestCall(t, h.s, h.desk, "bind", by); got["execution_id"] != h.session["execution_id"] {
				t.Fatalf("bind gives %v back, want %v", got["execution_id"], h.session["execution_id"])
			}
			if h.seen(t) == before {
				t.Error("the other connection doesn't see what bind wrote, so it can't see a lookup's trace either")
			}
			if got, err := h.find(t, h.desk, by); err != nil || got["execution_id"] != h.session["execution_id"] {
				t.Errorf("after bind the lookup finds %v, %v", got, err)
			}
		})
	}
}

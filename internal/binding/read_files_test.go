package binding

import (
	"errors"
	"fmt"
	"maps"
	"net/http"
	"slices"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// sessionFiles is what the hooks on this computer have written about one session: its live generation and
// its end marker. Every other session has no files. recorded is what its readers left for doctor.
type sessionFiles struct {
	session     string
	live, ended int
	damaged     bool
	recorded    []string
}

func (f *sessionFiles) String() string {
	return fmt.Sprintf("live %d, ended %d, damaged %v", f.live, f.ended, f.damaged)
}

func (f *sessionFiles) peek(_, session string) (int, int, error) {
	switch {
	case session != f.session:
		return 0, 0, nil
	case f.damaged:
		return 0, 0, errors.New("damaged")
	}
	return f.live, f.ended, nil
}

// connect gives r these files, as cmd/iris does with the real ones. Only the ordinary reader records damage.
func (f *sessionFiles) connect(r *Resolver) {
	r.Peek = f.peek
	r.Recall = func(client, session string) (int, int, error) {
		live, ended, err := f.peek(client, session)
		if err != nil {
			f.recorded = append(f.recorded, "damage")
		}
		return live, ended, err
	}
	r.ObserveBindingRefusal = func(_, _ string, ended bool) {
		f.recorded = append(f.recorded, fmt.Sprintf("a refused generation, ended %v", ended))
	}
	r.Observe = func(text string) { f.recorded = append(f.recorded, text) }
}

// The hub can still have a session that has ended on this computer, or that has gone on to another
// generation: after a restore, or because nobody could tell it. An ordinary call then goes by the files of
// the session, and a read must not reach what the agent's other calls don't. So this goes through each way
// to a session and each state of its files, and both have to follow the same rule. The read leaves no trace
// of what it found, and the ordinary call does.
func TestAReadIsRefusedByTheFilesThatRefuseACall(t *testing.T) {
	root, subagent := toolCall{session: "S", thread: "S"}, toolCall{session: "S", thread: "T"}
	none, handle, other := toolCall{}, toolCall{handle: "ex_handle"}, toolCall{session: "other", thread: "other"}
	for _, c := range []struct {
		name, client string
		env          map[string]string
		process      proc.Ancestor
		finds        map[string]string
		// first binds the process, or decides how it binds, before the files say anything.
		first *toolCall
		call  toolCall
		// session is the one that both are for. own says that it is the process's own, so that its live
		// generation counts too.
		session string
		own     bool
		// remembers says that the process can have had a binding of this session before, and lost it.
		remembers bool
	}{
		{name: "old chain, by the session of the environment", client: "claude", env: sessionS, call: none, session: "S", own: true, remembers: true},
		{name: "old chain, kept by the session of the environment", client: "claude", env: sessionS, first: &none, call: none, session: "S", own: true},
		{name: "old chain, by the process", client: "claude", process: clientProcess, call: none, session: "of_ex_process", own: true, remembers: true},
		{name: "old chain, kept by the process", client: "claude", process: clientProcess, first: &none, call: none, session: "of_ex_process", own: true},
		{name: "old chain, by a handle", client: "claude", call: handle, session: "of_ex_handle", remembers: true},
		{name: "old chain, kept by a handle", client: "claude", first: &handle, call: none, session: "of_ex_handle"},
		// The ID has two sessions at the hub, so only the handle can tell. It still is the process's own session.
		{name: "old chain, by a handle of the session of the environment", client: "claude", env: map[string]string{"CLAUDE_CODE_SESSION_ID": "of_ex_handle"}, call: handle, session: "of_ex_handle", own: true, remembers: true},
		{name: "by the override", client: "codex", env: overrideSet, call: root, session: "of_ex_override"},
		{name: "kept by the override", client: "codex", env: overrideSet, first: &root, call: root, session: "of_ex_override"},
		{name: "Codex root", client: "codex", call: root, session: "S", own: true, remembers: true},
		{name: "Codex root, kept", client: "codex", first: &root, call: root, session: "S", own: true},
		{name: "Codex root, another session", client: "codex", first: &root, call: other, session: "other"},
		{name: "Codex sub-agent", client: "codex", first: &subagent, call: subagent, session: "S", own: true},
		{name: "Codex sub-agent, another session", client: "codex", first: &subagent, call: other, session: "other"},
	} {
		t.Run(c.name, func(t *testing.T) {
			// process is a process in that state, with its hub, before the read or the call.
			process := func(files *sessionFiles, remembered int) (*Resolver, *readHub) {
				h := &readHub{finds: map[string]string{
					theOverride: "ex_override", theSession: "ex_session", theProcess: "ex_process", theHandle: "ex_handle",
					named("session_id", "other"): "ex_other", named("execution", "ex_session"): "ex_session", named("execution", "ex_process"): "ex_process",
				}}
				r := tickResolver(h.client(), c.client, c.env, c.process)
				if c.first != nil {
					if _, _, err := r.ResolveCall(t.Context(), c.first.handle, c.first.session, c.first.thread); err != nil {
						t.Fatal(err)
					}
				}
				if remembered > 0 {
					r.mu.Lock()
					r.rememberLastHeld(Bound{ExecutionID: "ex_before", SessionID: c.session, Generation: remembered, Rung: 2})
					r.mu.Unlock()
				}
				files.connect(r)
				h.take()
				return r, h
			}
			states := []sessionFiles{{session: c.session, damaged: true}}
			for _, live := range []int{0, 2, 3, 4} {
				for _, ended := range []int{0, 2, 3, 4} {
					states = append(states, sessionFiles{session: c.session, live: live, ended: ended})
				}
			}
			remembers := []int{0}
			if c.remembers {
				remembers = []int{0, 3, 4}
			}
			answered := 0
			for _, files := range states {
				for _, remembered := range remembers {
					// The hub has generation 3. A process that remembers the session knows it as its own.
					own := c.own || remembered > 0
					byFiles := files.damaged || files.ended >= 3 || own && files.live == 4
					refused := byFiles || own && remembered == 4
					when := fmt.Sprintf("with %v, remembered %d", &files, remembered)

					forRead := files
					r, h := process(&forRead, remembered)
					r.Recall = func(string, string) (int, int, error) {
						t.Errorf("%s the read used the reader that records damage", when)
						return 0, 0, nil
					}
					before := stateOf(r)
					b, err := r.ReadCall(t.Context(), c.call.handle, c.call.session, c.call.thread)
					if (err != nil) != refused || err != nil && (b != Bound{} || !SessionGone(err)) {
						t.Errorf("%s the read was for %+v, %v, want it refused: %v", when, b, err, refused)
					}
					if after := stateOf(r); after != before || len(forRead.recorded) != 0 {
						t.Errorf("%s the read changed\n%s\nto\n%s\nand recorded %v", when, before, after, forRead.recorded)
					}
					for _, request := range h.take() {
						if request.path != "/v1/bind/existing" {
							t.Errorf("%s the read sent %+v", when, request)
						}
					}

					forCall := files
					r, _ = process(&forCall, remembered)
					bound, _, callErr := r.ResolveCall(t.Context(), c.call.handle, c.call.session, c.call.thread)
					if (callErr != nil) != refused || callErr != nil && !IsCode(callErr, "lost") || callErr == nil && bound != b {
						t.Errorf("%s the call bound %+v, %v, and the read was for %+v, %v", when, bound, callErr, b, err)
					}
					if (len(forCall.recorded) > 0) != byFiles {
						t.Errorf("%s the call recorded %v", when, forCall.recorded)
					}
					if !refused {
						answered++
					}
				}
			}
			if answered == 0 {
				t.Error("every state was refused, so this shows nothing")
			}
		})
	}
}

// A process can have continued a session itself, where no hook did. The hook that ends the session later
// knows only the generation before, so its marker ends the child too.
func TestAnEndMarkerAlsoEndsTheChildThatNoHookKnows(t *testing.T) {
	for ended, gone := range map[int]bool{0: false, 1: false, 2: true, 3: true} {
		child := func() *Resolver {
			h := &readHub{script: func(*http.Request) (int, any) {
				return http.StatusOK, map[string]any{
					"execution_id": m2eChild, "generation": 3, "session_id": "S", "hook_seen": false, "prior_execution_id": m2ePrior,
					"capabilities": []string{hubclient.SuccessionProofCapability}, "creation_source": "shim", "creation_proof": "shim_succession",
				}
			}}
			r := tickResolver(h.client(), "claude", sessionS, proc.Ancestor{})
			proof := shimSnap(3, m2eChild, m2ePrior)
			r.SuccessionEnabled, r.ParentAlive = enableResolverSuccession, func() bool { return true }
			evidence := &seqEvidence{snaps: []sessionproof.Snapshot{proof}}
			r.Evidence = evidence
			if b, _, err := r.ResolveCall(t.Context(), "", "", ""); err != nil || !b.Class.IsHooklessSuccession() {
				t.Fatalf("the process has no such child: %+v, %v", b, err)
			}
			if proof.Ended = ended; ended > 0 {
				proof.EndedState = sessionproof.FileValid
			}
			evidence.snaps = []sessionproof.Snapshot{proof}
			r.Peek = (&sessionFiles{session: "S", live: 3, ended: ended}).peek
			return r
		}
		b, err := child().ReadCall(t.Context(), "", "", "")
		if (err != nil) != gone || err != nil && !SessionGone(err) || err == nil && b.ExecutionID != m2eChild {
			t.Errorf("ended through %d: read for %+v, %v, want it refused: %v", ended, b, err, gone)
		}
		if _, _, err = child().ResolveCall(t.Context(), "", "", ""); (err != nil) != gone {
			t.Errorf("ended through %d: the call got %v, want it refused: %v", ended, err, gone)
		}
	}
}

// Another evidence must not lead past a session that the process has lost. An ordinary call stops there, and
// so does a read, although the hub has a live session for the client process and for the handle.
func TestAReadDoesNotGoPastASessionThatItsProcessLost(t *testing.T) {
	h := &readHub{finds: map[string]string{theSession: "ex_session", theProcess: "ex_process", theHandle: "ex_handle"}}
	r, handle := withEvidence(h, theSession, theProcess, theHandle)
	if _, _, err := r.ResolveCall(t.Context(), handle, "", ""); err != nil {
		t.Fatal(err)
	}
	if err := r.Heartbeat(t.Context(), "shim"); !IsCode(err, "lost") {
		t.Fatal(err)
	}
	h.take()
	b, err := r.ReadCall(t.Context(), handle, "", "")
	if asked := h.take(); b != (Bound{}) || !SessionGone(err) || !slices.Equal(asked, reads("claude", theSession)) {
		t.Errorf("read for %+v, %v and asked %v", b, err, asked)
	}
	if bound, _, err := r.ResolveCall(t.Context(), handle, "", ""); err == nil {
		t.Errorf("the call bound %+v, so the read should have found it", bound)
	}
}

// Another call can decide how the process binds, and bind its own session, after a read has looked at the
// one and before it looks at the other. This holds that moment still: nothing is decided, and there is a
// binding of a session that the read isn't for. With it the read would answer from another repository.
func TestAReadTakesNoBindingOfAnotherSession(t *testing.T) {
	for _, c := range []struct {
		name string
		env  map[string]string
		read toolCall
		asks string
		want string
	}{
		{"a root's call", nil, toolCall{session: "S", thread: "S"}, theSession, "ex_session"},
		{"a sub-agent's call", nil, toolCall{session: "S", thread: "T"}, theSession, "ex_session"},
		{"the override", overrideSet, toolCall{session: "S", thread: "S"}, theOverride, "ex_override"},
		{"the override and a call that names nothing", overrideSet, toolCall{}, theOverride, "ex_override"},
		{"the override and the handle of that binding", overrideSet, toolCall{handle: "ex_other"}, theOverride, "ex_override"},
	} {
		t.Run(c.name, func(t *testing.T) {
			h := &readHub{finds: map[string]string{theOverride: "ex_override", theSession: "ex_session"}}
			r := tickResolver(h.client(), "codex", c.env, proc.Ancestor{})
			r.mu.Lock()
			r.keepHeld(foundByRead("ex_other"))
			r.mu.Unlock()
			b, err := r.ReadCall(t.Context(), c.read.handle, c.read.session, c.read.thread)
			if asked := h.take(); err != nil || b != foundByRead(c.want) || !slices.Equal(asked, reads("codex", c.asks)) {
				t.Errorf("read for %+v, %v and asked %v, want %s", b, err, asked, c.want)
			}
		})
	}
}

// The files belong to a session, so an answer of the hub has to say which one it found. If it names none, or
// another one than the read asked for, the read would go past those files.
func TestAReadTakesNoAnswerThatItCannotCheck(t *testing.T) {
	good := map[string]any{"execution_id": "ex_session", "generation": 3, "repository_id": "rp_ex_session", "session_id": "S"}
	for name, c := range map[string]struct {
		env     map[string]string
		process proc.Ancestor
		handle  string
		field   string
		value   any
	}{
		"no session, asked by its ID":     {env: sessionS, field: "session_id", value: ""},
		"no session, asked by process":    {process: clientProcess, field: "session_id", value: ""},
		"no session, asked by handle":     {handle: "ex_session", field: "session_id", value: ""},
		"no session, asked by override":   {env: map[string]string{"IRIS_EXECUTION": "ex_session"}, field: "session_id", value: ""},
		"another session than it has":     {env: sessionS, field: "session_id", value: "other"},
		"no Execution":                    {env: sessionS, field: "execution_id", value: ""},
		"a generation that no hook gives": {env: sessionS, field: "generation", value: 0},
	} {
		t.Run(name, func(t *testing.T) {
			answer := maps.Clone(good)
			h := &readHub{script: func(*http.Request) (int, any) { return http.StatusOK, answer }}
			read := func() (Bound, error) {
				return tickResolver(h.client(), "claude", c.env, c.process).ReadCall(t.Context(), c.handle, "", "")
			}
			if b, err := read(); err != nil || b.ExecutionID != "ex_session" || b.SessionID != "S" {
				t.Fatalf("read for %+v, %v", b, err)
			}
			answer[c.field] = c.value
			if b, err := read(); b != (Bound{}) || !SessionGone(err) {
				t.Errorf("with %s %v the read was for %+v, %v", c.field, c.value, b, err)
			}
		})
	}
}

// What a process found lost stays lost for it: the Execution, whatever the hub says of it later, and any
// generation of its session before the one that it had. The hub can have either again after a restore. This
// process has no files of the session, so only its own memory can tell.
func TestAReadDoesNotReturnToWhatItsProcessLost(t *testing.T) {
	for _, c := range []struct {
		name, client string
		env          map[string]string
		process      proc.Ancestor
		call         toolCall
	}{
		{"old chain, by the session of the environment", "claude", sessionS, proc.Ancestor{}, toolCall{}},
		{"old chain, by the process", "claude", nil, clientProcess, toolCall{}},
		{"Codex root", "codex", nil, proc.Ancestor{}, toolCall{session: "S", thread: "S"}},
		{"the override, which is the session's own", "claude", map[string]string{"IRIS_EXECUTION": "ex_4", "CLAUDE_CODE_SESSION_ID": "S"}, proc.Ancestor{}, toolCall{}},
	} {
		for _, now := range []struct {
			execution  string
			generation int
			gone       bool
		}{{"ex_4", 4, true}, {"ex_4", 5, true}, {"ex_new", 3, true}, {"ex_new", 4, false}, {"ex_new", 5, false}} {
			t.Run(fmt.Sprintf("%s, %s at %d", c.name, now.execution, now.generation), func(t *testing.T) {
				h := &readHub{}
				finds := func(execution string, generation int) {
					h.answerWith(func(*http.Request) (int, any) {
						return http.StatusOK, map[string]any{"execution_id": execution, "generation": generation, "repository_id": "rp", "session_id": "S"}
					})
				}
				r := tickResolver(h.client(), c.client, c.env, c.process)
				finds("ex_4", 4)
				if _, _, err := r.ResolveCall(t.Context(), c.call.handle, c.call.session, c.call.thread); err != nil {
					t.Fatal(err)
				}
				h.answerWith(func(*http.Request) (int, any) { return refused("lost") })
				if err := r.Heartbeat(t.Context(), "shim"); !IsCode(err, "lost") {
					t.Fatal(err)
				}
				finds(now.execution, now.generation)
				b, err := r.ReadCall(t.Context(), c.call.handle, c.call.session, c.call.thread)
				if SessionGone(err) != now.gone || !now.gone && (err != nil || b.ExecutionID != now.execution || b.Generation != now.generation) {
					t.Errorf("read for %+v, %v, want it refused: %v", b, err, now.gone)
				}
				if bound, _, err := r.ResolveCall(t.Context(), c.call.handle, c.call.session, c.call.thread); (err != nil) != now.gone || bound != b {
					t.Errorf("the call bound %+v, %v, and the read was for %+v", bound, err, b)
				}
			})
		}
	}
}

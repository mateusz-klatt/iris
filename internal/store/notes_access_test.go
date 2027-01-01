package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"reflect"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
)

// Who may do what with notes, at Store.Notes, which every interface calls. What these tests expect
// comes from the contract in #1053 (version 2) and from ADR 057, never from the code.

// A noteStop is a reason for a refusal. They stand in the order of the checks, so when there are two
// reasons the smaller one is the answer.
type noteStop int

const (
	stopCredential noteStop = iota
	stopHost
	stopScope
	stopClosed // this kind of credential never has the operation
	stopForm
	stopOff
	stopSession
	stopLost
	stopOutside
	stopRepository
	stopRight
	stopPurge
	stopRetirement
	stopIsolated
	stopSharing
	stopRecovery
	stopDay
	stopRate // up to here a change is refused before it asks for the writer
	stopStream
	stopNote
	stopFuture
	stopExpired
	stopConflict
	stopGeneration
	stopText
	stopCount
	noStop
)

// The code of each refusal, and the reason or the limit when its details name one.
var noteCodes = [...]string{
	stopCredential: "unauthorized", stopHost: "unauthorized host_binding_required",
	stopScope: "insufficient_scope", stopClosed: "forbidden",
	stopForm: "bad_request", stopOff: "notes_off",
	stopSession: "unauthorized execution_unavailable", stopLost: "lost",
	stopOutside: "outside_git", stopRepository: "not_found", stopRight: "forbidden",
	stopPurge: "scope_closed purge", stopRetirement: "scope_closed retirement", stopIsolated: "scope_closed isolated",
	stopSharing: "forbidden", stopRecovery: "scope_closed recovery_pending", stopDay: "temporarily_unavailable", stopRate: "rate_limited",
	stopStream: "stale_stream", stopNote: "not_found", stopFuture: "bad_request", stopExpired: "history_expired",
	stopConflict: "conflict", stopGeneration: "stale_generation",
	stopText: "too_large note_text_limit", stopCount: "too_large note_count_limit", noStop: "",
}

// is says whether a code can be the answer. For an operation that a credential never has, the contract
// doesn't choose between two codes.
func (n noteStop) is(code string) bool {
	return code == noteCodes[n] || n == stopClosed && code == "insufficient_scope"
}

// noteMark stands in every name, text, source, author, client and connector here. So one search finds
// any of them where it must not be.
const noteMark = "0badc0de"

const (
	// The operations that only look.
	noteLooks = " list read history delete/preview purge/preview "
	// All fields of an answer outside untrusted_data. Another one, such as the session that wrote a
	// version, would tell more than the contract allows.
	noteFields = " stream can_record can_manage creation_generation sharing sharing_review handoffs preferences next" +
		" note_id head_sequence earliest latest valid_at recorded_at state version versions count sequence valid_from valid_until bytes" +
		" author kind agent_id account_id "
)

const (
	noteScopesOpen = "UPDATE RepositoryNoteScope SET isolated=0,pending='',mcp_read=1,mcp_update=1,sharing_review=0; UPDATE AccountNoteScope SET isolated=0,pending=''"
	noteIsolation  = "UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1; UPDATE AccountNoteScope SET isolated=1"
	notePurge      = "UPDATE RepositoryNoteScope SET pending='purge' WHERE pending=''; UPDATE AccountNoteScope SET pending='purge' WHERE pending=''"
	noteRetirement = "UPDATE RepositoryNoteScope SET pending='retire'; UPDATE AccountNoteScope SET pending='retire'"
)

type noteParty struct {
	kind    string // computer, browser or assistant
	person  string // whose preferences a request for preferences means
	p       Principal
	scope   NoteRequest    // the session or the repository
	account string         // empty for a computer
	author  map[string]any // what a version by this caller says about its author
}

// A noteWorld has one note in each repository and one preference of each person. It also has notes in
// the records that are no repository, which nobody may reach.
type noteWorld struct {
	s       *Store
	clock   *fakeClock
	other   *sql.Conn // another connection sees each commit and can hold the writer
	repos   map[string]string
	parties map[string]noteParty
	owners  map[string]string // by the ID of a note
	// beforeWriter runs when a call asks for the writer, after everything that it checks without it.
	beforeWriter func()
}

func newNoteWorld(t *testing.T, off, later bool) *noteWorld {
	t.Helper()
	s, clock, file := testStore(t)
	for _, db := range []*sql.DB{s.db, s.checkpointDB} { // there are thousands of small commits below
		if _, err := db.Exec("PRAGMA synchronous=OFF"); err != nil {
			t.Fatal(err)
		}
	}
	if !off {
		if _, err := s.EnableNotes(t.Context(), NoteLimits{}); err != nil {
			t.Fatal(err)
		}
	}
	if later { // and no maintenance. People sign in after midnight, because a sign-in lasts twelve hours
		clock.advance(24 * time.Hour)
	}
	db, err := sql.Open("sqlite", sqlitefile.URI(file))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = db.Close() })
	other, err := db.Conn(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = other.Close() })
	w := &noteWorld{s: s, clock: clock, other: other, repos: map[string]string{"unknown": "rp_unknown"}, parties: map[string]noteParty{}, owners: map[string]string{}}
	now := clock.Now().UnixMilli()

	register := func(name, host, project string, p Principal) Request {
		r := projectCheckout(host, project)
		r.SessionID, r.ClientPID = name, r.ClientPID+int64(len(w.parties))
		out := call(t, s, "sessions", r)
		w.repos[project] = out["repository_id"].(string)
		actor := sessionIn(out)
		w.parties[name] = noteParty{kind: "computer", p: p, scope: noteActor(actor), author: map[string]any{"kind": "agent", "agent_id": out["agent"].(map[string]any)["id"]}}
		return actor
	}
	office := machineTestPrincipal(t, s, "ht_office", "office")
	register("gamma", "office", "gamma", office)
	register("beta", "office", "beta", office)
	actor := register("fleet computer", "office", "alpha", office)
	register("second session", "office", "alpha", office)
	var breaks []string
	for _, broken := range [][2]string{
		{"ended session", "state='ended'"}, {"lost session", "state='lost'"}, {"recovering session", "recovery_deadline=9999999999999"},
		{"session after its lease", "deadline_tick_ms=0"}, {"session of an earlier start", "boot_epoch=boot_epoch-1"}, {"person's session", "client='human'"},
	} {
		e := register(broken[0], "office", "alpha", office)
		breaks = append(breaks, "UPDATE Execution SET "+broken[1]+" WHERE id='"+e.ExecutionID+"'")
	}
	call(t, s, "claim_resource", makeResource(actor, "claim", "device"))
	w.repos["resources"] = resourceRecordID(t, s)
	outside, out := outsideSession(t, s, "office", "outside", "/tmp")
	w.repos["outside"] = out["repository_id"].(string)

	// The same session with another credential, and the same credential with another session.
	fleet := w.parties["fleet computer"]
	computer := func(name string, p Principal, r NoteRequest) {
		w.parties[name] = noteParty{kind: "computer", p: p, scope: r, author: fleet.author}
	}
	computer("another token", machineTestPrincipal(t, s, "ht_office_two", "office"), fleet.scope)
	computer("revoked token", machineTestPrincipal(t, s, "ht_revoked", "office"), fleet.scope)
	if _, err := s.RevokeToken(t.Context(), "ht_revoked"); err != nil {
		t.Fatal(err)
	}
	computer("unknown token", Principal{Kind: HostPrincipal, CredentialDigest: make([]byte, 32)}, fleet.scope)
	computer("token without a host", machineTestPrincipal(t, s, "ht_unbound", ""), fleet.scope)
	computer("owner's bearer", Principal{Kind: OwnerPrincipal}, fleet.scope)
	computer("unknown session", office, NoteRequest{ExecutionID: "ex_unknown", Generation: 1})
	computer("session outside Git", office, noteActor(outside))
	for name, generation := range map[string]int64{"another generation": actor.Generation + 1, "generation 0": 0, "generation -1": -1} {
		computer(name, office, NoteRequest{ExecutionID: actor.ExecutionID, Generation: generation})
	}

	client, _, err := s.AddConnectorClient(t.Context(), "Assistant "+noteMark, []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	// Exercise the grants independently of the hub switches. Seed even
	// combinations the consent form refuses, such as updates without reads.
	s.EnableConnectorHandoffs(true)
	connect := func(name, person, account, grant, scopes string, expires int64) {
		digest := sha256.Sum256([]byte(grant))
		retentionWrite(t, s, `INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms,access_digest,access_scopes,access_expires_ms)
 VALUES(?,?,?,?,?,?,?,?,?)`, grant, client.ID, account, scopes, connectorTestResource, now, digest[:], scopes, expires)
		w.parties[name] = noteParty{kind: "assistant", person: person, account: account, scope: NoteRequest{RepositoryID: w.repos["alpha"]},
			p:      Principal{Kind: ConnectorPrincipal, CredentialDigest: digest[:], ConnectorResource: connectorTestResource},
			author: map[string]any{"kind": "assistant", "account_id": account}}
	}
	seed := func(id, column, kind, owner string) {
		w.owners[id] = owner
		retentionWrite(t, s, `INSERT INTO ScopedNote(id,`+column+`,kind,name,head_sequence,last_recorded_ms,floor_ms) VALUES(?,?,?,?,1,?,0)`,
			id, owner, kind, strings.TrimPrefix(id, "nt_")+"-"+noteMark, now)
		retentionWrite(t, s, `INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id,author_display,source_commit)
 VALUES(?,1,?,?,?,'person','ca_seed',?,?)`, id, now, now, "text "+noteMark, "Author "+noteMark, strings.Repeat(noteMark, 5))
	}
	const both, far = "iris.read iris.handoffs.read iris.handoffs.update", int64(1) << 60
	for _, person := range []struct{ name, role, mode string }{
		{"operator", "operator", ""}, {"writer", "member", "rw"}, {"reader", "member", "ro"}, {"stranger", "member", ""}, {"former", "member", "rw"},
	} {
		a, err := s.CreateConsoleAccount(t.Context(), ConsoleAccountInput{Username: person.name, PasswordHash: consoleArgonTestHash, Role: person.role, DisplayName: person.name + " " + noteMark})
		if err != nil {
			t.Fatal(err)
		}
		if person.role == "member" {
			grantNamed(t, s, a, w.repos["beta"], "rw") // a right elsewhere never helps in alpha
		}
		if person.mode != "" {
			grantNamed(t, s, a, w.repos["alpha"], person.mode)
		}
		desk := person.name + "-desk"
		register(person.name+"'s computer", desk, "alpha", personalToken(t, s, a, "ht_"+person.name, desk))
		w.parties[person.name+"'s browser"] = noteParty{kind: "browser", person: person.name, account: a.ID, p: consoleTestPrincipal(t, s, a),
			scope: NoteRequest{RepositoryID: w.repos["alpha"]}, author: map[string]any{"kind": "person", "account_id": a.ID}}
		connect(person.name+"'s assistant", person.name, a.ID, "cg_"+person.name, both, far)
		seed("nt_"+person.name, "account_id", "preference", a.ID)
	}
	for _, repo := range []string{"alpha", "beta", "gamma", "outside", "resources"} {
		seed("nt_"+repo, "repository_id", "handoff", w.repos[repo])
	}

	writer := w.parties["writer's browser"]
	foreign := w.parties["writer's computer"]
	outside, _ = outsideSession(t, s, "writer-desk", "writer outside", "/tmp")
	computer("writer's session outside Git", foreign.p, noteActor(outside))
	computer("session of another host", office, foreign.scope)
	computer("writer's computer, session of another host", foreign.p, fleet.scope)
	for name, scopes := range map[string]string{"assistant that only reads": "iris.read iris.handoffs.read", "assistant that only updates": "iris.read iris.handoffs.update",
		"assistant without handoffs": "iris.read iris.send", "assistant without iris.read": "iris.handoffs.read iris.handoffs.update", "second assistant": both} {
		connect(name, "writer", writer.account, name, scopes, far)
	}
	connect("expired assistant", "writer", writer.account, "expired", both, now)
	elsewhere := w.parties["writer's assistant"]
	elsewhere.p.ConnectorResource = "https://other.example/mcp"
	w.parties["assistant of another hub"] = elsewhere
	elsewhere.p.ConnectorResource, elsewhere.p.CredentialDigest = connectorTestResource, make([]byte, 32)
	w.parties["unknown assistant"] = elsewhere
	for name, change := range map[string]string{"expired browser": "created_ms=created_ms-43200000,expires_ms=expires_ms-43200000", "browser before a new password": "auth_version=auth_version+1"} {
		party := writer
		party.p = consoleTestPrincipal(t, s, ConsoleAccount{ID: writer.account, AuthVersion: 1})
		retentionWrite(t, s, "UPDATE ConsoleSession SET "+change+" WHERE digest=?", party.p.SessionDigest)
		w.parties[name] = party
	}
	writer.p.SessionDigest = make([]byte, 32)
	w.parties["unknown browser"] = writer
	for _, repo := range []string{"unknown", "outside", "resources"} {
		party := w.parties["operator's browser"]
		party.scope.RepositoryID = w.repos[repo]
		w.parties["operator's browser at "+repo] = party
	}
	w.parties["nobody"] = noteParty{scope: fleet.scope}

	execAll(t, s, "UPDATE Agent SET name=name||'-"+noteMark+"'", "UPDATE Execution SET client=client||'-"+noteMark+"',deadline_tick_ms=1<<60",
		"UPDATE ConsoleAccount SET disabled=1 WHERE username='former'")
	execAll(t, s, breaks...)
	return w
}

// good is a request that nothing is wrong with. act is list, read, create or update.
func (w *noteWorld) good(t *testing.T, caller, kind, act string) (operation string, r NoteRequest) {
	t.Helper()
	party := w.parties[caller]
	r = party.scope
	owner, note, name := w.repos["alpha"], "nt_alpha", &r.Task
	if kind == "preferences" {
		r.RepositoryID = ""
		owner, note, name = party.account, "nt_"+party.person, &r.Name
	}
	operation = kind + "/" + act
	if act == "create" || act == "update" {
		operation = kind + "/record"
		r.Stream, r.Text, r.SourceCommit = w.s.stream, "text "+noteMark, strings.Repeat(noteMark, 5)
	}
	switch act {
	case "read":
		r.NoteID = note
	case "update":
		r.NoteID, r.ExpectedHead = note, 1
	case "create":
		*name = "new-" + noteMark
		if err := w.s.db.QueryRow(`SELECT COALESCE((SELECT generation FROM RepositoryNoteScope WHERE repository_id=?1),
 (SELECT generation FROM AccountNoteScope WHERE account_id=?1),'none')`, owner).Scan(&r.CreationGeneration); err != nil {
			t.Fatal(err)
		}
	}
	return operation, r
}

type noteOutcome struct {
	out     map[string]any
	code    string // as in noteCodes
	refusal string // code, message and details, byte for byte
	queued  int64  // how often the call asked for the writer
}

// try makes one call and checks what holds for each of them: a mark stands only in untrusted_data and
// never in a refusal, no stream wakes, and a list, a read or a refusal leaves no trace.
func (w *noteWorld) try(t *testing.T, caller, operation string, r NoteRequest) noteOutcome {
	t.Helper()
	var use MachineUse
	ctx := WithMachineUse(t.Context(), &use)
	if p := w.parties[caller].p; p.Kind != "" {
		ctx = WithAuthorization(ctx, p)
	}
	ctx = withLockObserver(ctx, lockObserver{beforeLock: func() {
		if w.beforeWriter != nil {
			w.beforeWriter()
		}
	}, afterUnlock: func(time.Duration, time.Duration) {}})
	before, changed := w.version(t), w.s.changed
	w.s.DrainWriterSummaries()
	out, err := w.s.Notes(ctx, operation, r)
	o := noteOutcome{out: out}
	for _, g := range w.s.DrainWriterSummaries() {
		o.queued += g.Acquired + g.Canceled + g.DeadlineExceeded
	}
	_, act, _ := strings.Cut(operation, "/")
	quiet := err != nil || strings.Contains(noteLooks, " "+act+" ")
	if err != nil {
		var refused *Error
		if !errors.As(err, &refused) || out != nil {
			t.Fatalf("%s: %s: %v with %v", caller, operation, err, out)
		}
		raw, _ := json.Marshal([]any{refused.Code, refused.Message, refused.Details})
		o.code, o.refusal = refused.Code, string(raw)
		details, _ := refused.Details.(map[string]any)
		for _, key := range []string{"reason", "limit"} {
			if more, ok := details[key]; ok {
				o.code += fmt.Sprint(" ", more)
			}
		}
	}
	if strings.Contains(o.refusal, noteMark) {
		t.Errorf("%s: %s: a refusal repeats what somebody wrote: %s", caller, operation, o.refusal)
	}
	raw, _ := json.Marshal(out)
	var answer any
	_ = json.Unmarshal(raw, &answer)
	trusted := noteTrusted(t, answer)
	if raw, _ = json.Marshal(trusted); strings.Contains(string(raw), noteMark) {
		t.Errorf("%s: %s: text outside untrusted_data: %s", caller, operation, raw)
	}
	if w.s.changed != changed {
		t.Errorf("%s: %s woke the streams", caller, operation)
	}
	if quiet && (use.kind != "" || w.beforeWriter == nil && w.version(t) != before) {
		t.Errorf("%s: %s %q wrote, or left the hub something to write", caller, operation, o.code)
	}
	return o
}

// version changes with each commit of any other connection to the database.
func (w *noteWorld) version(t *testing.T) (version int64) {
	t.Helper()
	if err := w.other.QueryRowContext(t.Context(), "PRAGMA data_version").Scan(&version); err != nil {
		t.Fatal(err)
	}
	return version
}

// noteTrusted is an answer without untrusted_data, after a look at the name of every field.
func noteTrusted(t *testing.T, answer any) any {
	t.Helper()
	switch answer := answer.(type) {
	case []any:
		for i := range answer {
			answer[i] = noteTrusted(t, answer[i])
		}
	case map[string]any:
		delete(answer, "untrusted_data")
		for field, value := range answer {
			if !strings.Contains(noteFields, " "+field+" ") {
				t.Errorf("an answer has the field %q", field)
			}
			answer[field] = noteTrusted(t, value)
		}
	}
	return answer
}

func TestNoteMatrix(t *testing.T) {
	// What stops each caller in an open scope: for a list or a read, for a record, and for the same
	// with preferences.
	callers := []struct {
		name              string
		read, record, own noteStop
	}{
		{"fleet computer", noStop, noStop, stopClosed},
		{"another token", noStop, noStop, stopClosed},
		{"operator's computer", noStop, noStop, stopClosed},
		{"writer's computer", noStop, noStop, stopClosed},
		{"reader's computer", stopRight, stopRight, stopClosed},
		{"stranger's computer", stopRight, stopRight, stopClosed},
		{"former's computer", stopCredential, stopCredential, stopCredential},
		{"revoked token", stopCredential, stopCredential, stopCredential},
		{"unknown token", stopCredential, stopCredential, stopCredential},
		{"token without a host", stopHost, stopHost, stopHost},
		{"owner's bearer", stopHost, stopHost, stopHost},
		{"session of another host", stopSession, stopSession, stopClosed},
		{"writer's computer, session of another host", stopSession, stopSession, stopClosed},
		{"unknown session", stopSession, stopSession, stopClosed},
		{"person's session", stopSession, stopSession, stopClosed},
		{"ended session", stopLost, stopLost, stopClosed},
		{"lost session", stopLost, stopLost, stopClosed},
		{"recovering session", stopLost, stopLost, stopClosed},
		{"session after its lease", stopLost, stopLost, stopClosed},
		{"session of an earlier start", stopLost, stopLost, stopClosed},
		{"another generation", stopLost, stopLost, stopClosed},
		{"generation 0", stopForm, stopForm, stopClosed},
		{"generation -1", stopForm, stopForm, stopClosed},
		{"session outside Git", stopOutside, stopOutside, stopClosed},
		{"writer's session outside Git", stopOutside, stopOutside, stopClosed},

		{"operator's browser", noStop, noStop, noStop},
		{"writer's browser", noStop, noStop, noStop},
		{"reader's browser", noStop, stopRight, noStop},
		{"stranger's browser", stopRepository, stopRepository, noStop},
		{"former's browser", stopCredential, stopCredential, stopCredential},
		{"expired browser", stopCredential, stopCredential, stopCredential},
		{"unknown browser", stopCredential, stopCredential, stopCredential},
		{"browser before a new password", stopCredential, stopCredential, stopCredential},
		{"operator's browser at unknown", stopRepository, stopRepository, noStop},
		{"operator's browser at outside", stopRepository, stopRepository, noStop},
		{"operator's browser at resources", stopRepository, stopRepository, noStop},

		{"operator's assistant", noStop, noStop, stopClosed},
		{"writer's assistant", noStop, noStop, stopClosed},
		{"reader's assistant", noStop, stopRight, stopClosed},
		{"stranger's assistant", stopRepository, stopRepository, stopClosed},
		{"former's assistant", stopCredential, stopCredential, stopCredential},
		{"expired assistant", stopCredential, stopCredential, stopCredential},
		{"unknown assistant", stopCredential, stopCredential, stopCredential},
		{"assistant of another hub", stopCredential, stopCredential, stopCredential},
		{"assistant that only reads", noStop, stopScope, stopClosed},
		{"assistant that only updates", stopScope, stopScope, stopClosed},
		{"assistant without handoffs", stopScope, stopScope, stopClosed},
		{"assistant without iris.read", stopScope, stopScope, stopClosed},

		{"nobody", stopCredential, stopCredential, stopCredential},
	}
	// What a state stops: a person in the console, an agent or assistant that lists and reads or that
	// records, and a person with their own preferences. A repository that has ended is an unknown one.
	states := []struct {
		name, sql                       string
		person, mcpRead, mcpRecord, own noteStop
		sharing                         string
		review, always                  bool
	}{
		{"open", "", noStop, noStop, noStop, noStop, "update", false, true},
		{"shared for reading", "UPDATE RepositoryNoteScope SET mcp_update=0", noStop, noStop, stopSharing, noStop, "read", false, false},
		{"not shared", "UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0", noStop, stopSharing, stopSharing, noStop, "off", false, false},
		{"not shared before a review", "UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0,sharing_review=1", noStop, stopSharing, stopSharing, noStop, "off", true, false},
		{"isolated", noteIsolation, stopIsolated, stopIsolated, stopIsolated, stopIsolated, "", false, true},
		{"purge", notePurge, stopPurge, stopPurge, stopPurge, stopPurge, "", false, false},
		{"purge in isolation", noteIsolation + ";" + notePurge, stopPurge, stopPurge, stopPurge, stopPurge, "", false, false},
		{"retirement", noteRetirement, stopRepository, stopRepository, stopRepository, stopRetirement, "", false, false},
	}
	for _, hub := range []struct {
		name       string
		off, later bool
		policy     string
		stop       noteStop
	}{{"today", false, false, "", noStop}, {"notes off", true, false, "", stopOff}, {"a new day", false, true, "", stopDay},
		{"after a restore", false, false, "UPDATE NotePolicy SET recovery_pending=1", stopRecovery}} {
		w := newNoteWorld(t, hub.off, hub.later)
		execAll(t, w.s, hub.policy)
		const silent = "Event Message Delivery PersonDelivery Vote Claim Waiter Agent Execution HostToken ConsoleSession ConsoleRevision ConsoleOperation Operation Meta"
		before := tableState(t, w.s, silent)
		for _, state := range states {
			execAll(t, w.s, noteScopesOpen, state.sql)
			same := map[string]string{}
			for _, caller := range callers {
				if !state.always && (hub.stop != noStop || caller.read <= stopHost) {
					continue // the pairs of faults below have the rest
				}
				party := w.parties[caller.name]
				read, record := state.person, state.person
				if party.kind != "browser" {
					read, record = state.mcpRead, state.mcpRecord
				}
				read, record = min(caller.read, hub.stop, read), min(caller.record, hub.stop, record)
				own := min(caller.own, hub.stop, state.own)
				for _, test := range []struct {
					kind, act string
					want      noteStop
				}{
					{"handoffs", "list", read}, {"handoffs", "read", read}, {"handoffs", "create", record},
					{"preferences", "list", own}, {"preferences", "read", own}, {"preferences", "create", own},
				} {
					where := fmt.Sprintf("%s, %s: %s, %s %s", hub.name, state.name, caller.name, test.act, test.kind)
					operation, r := w.good(t, caller.name, test.kind, test.act)
					o := w.try(t, caller.name, operation, r)
					if !test.want.is(o.code) {
						t.Errorf("%s: got %q, want %q", where, o.code, noteCodes[test.want])
						continue
					}
					if (test.want != noStop || test.act != "create") && o.queued != 0 {
						t.Errorf("%s: asked for the writer", where)
					}
					switch {
					case test.want != noStop:
						// Two callers with the same fault can't tell whose it is.
						key := fmt.Sprint(party.kind, test.act, test.want)
						if first, known := same[key]; known && first != o.refusal && test.want != stopScope && test.want != stopClosed {
							t.Errorf("%s: %s, but another caller gets %s", where, o.refusal, first)
						}
						same[key] = o.refusal
					case test.act == "create":
						// Whoever wrote it can read it, and it names them as what they are.
						look := party.scope
						if look.NoteID, _ = o.out["note_id"].(string); test.kind == "preferences" {
							look.RepositoryID = ""
						}
						version, _ := w.try(t, caller.name, test.kind+"/read", look).out["version"].(map[string]any)
						if author, _ := version["author"].(map[string]any); !maps.Equal(author, party.author) {
							t.Errorf("%s: the author is %v, want %v", where, author, party.author)
						}
						execAll(t, w.s, "DELETE FROM ScopedNote WHERE name GLOB 'new-*'")
					default:
						// An answer promises a record exactly when one would go through. Only the console hears
						// more about the scope.
						writes, manages := record == noStop, "<nil> <nil> <nil>"
						if party.kind == "browser" && test.act == "list" {
							manages = fmt.Sprint(party.person == "operator", " ", state.sharing, " ", state.review)
						}
						if test.kind == "preferences" { // all of it is the person's, and a list may say so
							writes, manages = true, fmt.Sprint(o.out["can_manage"], " <nil> <nil>")
						}
						_, generation := o.out["creation_generation"]
						if o.out["can_record"] != writes || generation != (writes && test.act == "list") ||
							fmt.Sprint(o.out["can_manage"], " ", o.out["sharing"], " ", o.out["sharing_review"]) != manages {
							t.Errorf("%s: can record is %v and manage is %s, but the answer is %v", where, writes, manages, o.out)
						}
					}
				}
			}
		}
		if tableState(t, w.s, silent) != before {
			t.Errorf("%s: a note announced itself or touched something else", hub.name)
		}

		// A list and a read don't wait for anybody who writes. One that wants to write fails here at once.
		execAll(t, w.s, noteScopesOpen, "PRAGMA busy_timeout=0")
		if _, err := w.other.ExecContext(t.Context(), "BEGIN IMMEDIATE"); err != nil {
			t.Fatal(err)
		}
		for _, caller := range callers {
			for kind, want := range map[string]noteStop{"handoffs": min(caller.read, hub.stop), "preferences": min(caller.own, hub.stop)} {
				for _, act := range []string{"list", "read"} {
					operation, r := w.good(t, caller.name, kind, act)
					if o := w.try(t, caller.name, operation, r); !want.is(o.code) {
						t.Errorf("%s, writer held: %s, %s %s: got %q, want %q", hub.name, caller.name, act, kind, o.code, noteCodes[want])
					}
				}
			}
		}
		if _, err := w.other.ExecContext(t.Context(), "ROLLBACK"); err != nil {
			t.Fatal(err)
		}
		// The console's operations never open for a computer or an assistant, whatever its person may do.
		for _, caller := range []string{"fleet computer", "operator's computer", "operator's assistant"} {
			for _, operation := range strings.Fields(`handoffs/history handoffs/correct handoffs/withdraw handoffs/delete/preview handoffs/delete
 handoffs/sharing handoffs/purge/preview handoffs/purge preferences/history preferences/correct preferences/withdraw
 preferences/delete/preview preferences/delete preferences/purge/preview preferences/purge`) {
				if o := w.try(t, caller, operation, w.parties[caller].scope); !stopClosed.is(o.code) {
					t.Errorf("%s: %s, %s: got %q", hub.name, caller, operation, o.code)
				}
			}
		}
	}
}

// A noteFault is one thing that is wrong with a call of the writer, in the store or in the request.
type noteFault struct {
	stop      noteStop
	who, acts string // where it can be wrong, empty for everywhere
	do, undo  string
	edit      func(*noteWorld, *NoteRequest)
}

const (
	noteMCP     = "computer assistant"
	noteChanges = "create update"
	noteDesk    = " WHERE session_id='writer''s computer'"
	noteGrant   = " WHERE account_id=(SELECT id FROM ConsoleAccount WHERE username='writer')"
	noteFill    = `WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<64) INSERT INTO ScopedNote(id,%s,kind,name,head_sequence,last_recorded_ms,floor_ms)
 SELECT 'nt_full_%s_'||i,(SELECT %[1]s FROM ScopedNote WHERE id='%[3]s'),'%[2]s','full-'||i,1,0,0 FROM n`
)

var noteFaults = []noteFault{
	{stop: stopCredential, do: "UPDATE ConsoleAccount SET disabled=1 WHERE username='writer'", undo: "UPDATE ConsoleAccount SET disabled=0 WHERE username='writer'"},
	{stop: stopScope, who: "assistant", do: "UPDATE ConnectorGrant SET access_scopes='iris.read' WHERE id='cg_writer'", undo: "UPDATE ConnectorGrant SET access_scopes=scopes WHERE id='cg_writer'"},
	{stop: stopForm, edit: func(_ *noteWorld, r *NoteRequest) { r.Sharing = "off" }},
	{stop: stopOff},
	{stop: stopSession, who: "computer", do: "UPDATE Execution SET host_id='elsewhere'" + noteDesk, undo: "UPDATE Execution SET host_id='writer-desk'" + noteDesk},
	{stop: stopLost, who: "computer", do: "UPDATE Execution SET state='ended'" + noteDesk, undo: "UPDATE Execution SET state='active'" + noteDesk},
	{stop: stopOutside, who: "computer", do: "UPDATE Execution SET repository_id=(SELECT repository_id FROM RepositoryAlias WHERE alias='outside:writer-desk')" + noteDesk,
		undo: "UPDATE Execution SET repository_id=(SELECT repository_id FROM ScopedNote WHERE id='nt_alpha')" + noteDesk},
	{stop: stopRepository, who: "browser assistant", edit: func(w *noteWorld, r *NoteRequest) { r.RepositoryID = w.repos["gamma"] }},
	{stop: stopRepository, who: "computer browser assistant", do: noteRetirement, undo: noteScopesOpen},
	{stop: stopRight, who: "computer", do: "UPDATE ConsoleRepositoryAccess SET mode='ro'" + noteGrant, undo: "UPDATE ConsoleRepositoryAccess SET mode='rw'" + noteGrant},
	{stop: stopRight, who: "browser assistant", acts: noteChanges, do: "UPDATE ConsoleRepositoryAccess SET mode='ro'" + noteGrant, undo: "UPDATE ConsoleRepositoryAccess SET mode='rw'" + noteGrant},
	{stop: stopPurge, do: notePurge, undo: noteScopesOpen},
	{stop: stopIsolated, do: noteIsolation, undo: noteScopesOpen},
	{stop: stopSharing, who: noteMCP, do: "UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0", undo: noteScopesOpen},
	{stop: stopRecovery, do: "UPDATE NotePolicy SET recovery_pending=1", undo: "UPDATE NotePolicy SET recovery_pending=0"},
	{stop: stopDay, do: "UPDATE NotePolicy SET committed_day_ms=committed_day_ms-86400000,age_cutoff_ms=age_cutoff_ms-86400000",
		undo: "UPDATE NotePolicy SET committed_day_ms=committed_day_ms+86400000,age_cutoff_ms=age_cutoff_ms+86400000"},
	{stop: stopRate, who: noteMCP, acts: noteChanges},
	{stop: stopStream, acts: noteChanges, edit: func(_ *noteWorld, r *NoteRequest) { r.Stream = "another" }},
	{stop: stopNote, acts: "read update", edit: func(_ *noteWorld, r *NoteRequest) { r.NoteID = "nt_missing" }},
	{stop: stopFuture, acts: "read", edit: func(_ *noteWorld, r *NoteRequest) { r.ValidAt = "2031-01-01T00:00:00Z" }},
	{stop: stopExpired, acts: "read", edit: func(_ *noteWorld, r *NoteRequest) { r.RecordedAt = "2026-01-01T00:00:00Z" }},
	{stop: stopConflict, acts: "update", edit: func(_ *noteWorld, r *NoteRequest) { r.ExpectedHead = 9 }},
	{stop: stopConflict, acts: "create", edit: func(_ *noteWorld, r *NoteRequest) {
		r.Task, r.Name = strings.Replace(r.Task, "new", "alpha", 1), strings.Replace(r.Name, "new", "writer", 1)
	}},
	{stop: stopGeneration, acts: "create", edit: func(_ *noteWorld, r *NoteRequest) { r.CreationGeneration = "old" }},
	{stop: stopText, acts: noteChanges, edit: func(_ *noteWorld, r *NoteRequest) { r.Text = strings.Repeat(noteMark, 513) }},
	{stop: stopCount, acts: "create", do: fmt.Sprintf(noteFill, "repository_id", "handoff", "nt_alpha") + ";" + fmt.Sprintf(noteFill, "account_id", "preference", "nt_writer"),
		undo: "DELETE FROM ScopedNote WHERE id GLOB 'nt_full_*'"},
}

// forWriter gives each way in which the writer can call, with the faults that it can have.
func forWriter(acts string, try func(who, caller, kind, act string, faults []noteFault)) {
	for _, who := range []string{"computer", "assistant", "browser", "preferences"} {
		caller, kind := "writer's "+who, "handoffs"
		if who == "preferences" {
			caller, kind = "writer's browser", "preferences"
		}
		for _, act := range strings.Fields(acts) {
			var faults []noteFault
			for _, f := range noteFaults {
				if (f.who == "" || strings.Contains(f.who, who)) && (f.acts == "" || strings.Contains(f.acts, act)) {
					faults = append(faults, f)
				}
			}
			try(who, caller, kind, act, faults)
		}
	}
}

// With two faults at once the earlier check answers, in the same words as with that fault alone. So
// nobody learns from a later one what an earlier one hides.
func TestNoteFirstRefusalWins(t *testing.T) {
	on, off := newNoteWorld(t, false, false), newNoteWorld(t, true, false)
	forWriter("list read create update", func(who, caller, kind, act string, faults []noteFault) {
		for i, first := range faults {
			var alone string
			for _, second := range faults[i:] {
				w := on
				if first.stop == stopOff || second.stop == stopOff {
					w = off
				}
				operation, r := w.good(t, caller, kind, act)
				if first.stop == stopRate || second.stop == stopRate {
					old := r
					old.Stream = "another"
					for range 6 {
						w.try(t, caller, operation, old)
					}
				}
				both := []noteFault{first, second}
				if first.stop == second.stop {
					both = both[:1]
				}
				for _, f := range both {
					if f.edit != nil {
						f.edit(w, &r)
					}
					execAll(t, w.s, f.do)
				}
				o := w.try(t, caller, operation, r)
				for _, f := range both {
					execAll(t, w.s, f.undo)
				}
				if alone == "" {
					alone = o.refusal
				}
				if o.code != noteCodes[first.stop] || o.refusal != alone {
					t.Errorf("%s, %s: %q and %q: got %s, want %s", who, act, noteCodes[first.stop], noteCodes[second.stop], o.refusal, alone)
				}
				if first.stop <= stopRate && o.queued != 0 {
					t.Errorf("%s, %s: %q asked for the writer", who, act, noteCodes[first.stop])
				}
				if strings.Contains(noteMCP, who) && first.stop >= stopRate {
					w.clock.advance(time.Minute) // so that no attempt counts for the next pair
				}
			}
		}
	})
}

// A right can end between the check in the read snapshot and the writer's turn. The second check
// finds it, and the change leaves nothing behind.
func TestNoteRightsEndWhileAChangeWaits(t *testing.T) {
	w := newNoteWorld(t, false, false)
	const tables = "ScopedNote NoteRevision NoteDeletion RepositoryNoteScope AccountNoteScope Event ConsoleAction"
	before := tableState(t, w.s, tables)
	forWriter(noteChanges, func(who, caller, kind, act string, faults []noteFault) {
		for _, f := range faults {
			if f.do == "" {
				continue
			}
			waits := 0
			w.beforeWriter = func() { waits++; execAll(t, w.s, f.do) }
			operation, r := w.good(t, caller, kind, act)
			o := w.try(t, caller, operation, r)
			w.beforeWriter = nil
			execAll(t, w.s, f.undo)
			if o.code != noteCodes[f.stop] || waits != 1 {
				t.Errorf("%s, %s: got %q after %d waits, want %q after one", who, act, o.code, waits, noteCodes[f.stop])
			}
			if after := tableState(t, w.s, tables); after != before {
				t.Errorf("%s, %s: %q left something behind", who, act, o.code)
				before = after
			}
			w.clock.advance(time.Minute)
		}
	})
}

// What lies outside the caller's scope is as unknown as what never was: a note of a repository that
// the caller can also read, one that stays hidden, and another person's preference.
func TestNoteOutsideItsScopeIsUnknown(t *testing.T) {
	w := newNoteWorld(t, false, false)
	for _, test := range []struct{ caller, kind, scope string }{
		{"fleet computer", "handoffs", "nt_alpha"}, {"writer's computer", "handoffs", "nt_alpha"}, {"writer's assistant", "handoffs", "nt_alpha"},
		{"operator's assistant", "handoffs", "nt_alpha"}, {"writer's browser", "handoffs", "nt_alpha"}, {"operator's browser", "handoffs", "nt_alpha"},
		{"writer's browser", "preferences", "nt_writer"}, {"operator's browser", "preferences", "nt_operator"},
	} {
		// The list, which is the only way to learn an ID, names the scope's own note.
		operation, r := w.good(t, test.caller, test.kind, "list")
		items, _ := w.try(t, test.caller, operation, r).out[test.kind].([]map[string]any)
		if len(items) != 1 || items[0]["note_id"] != test.scope {
			t.Errorf("%s lists %v", test.caller, items)
		}
		ask := func(act, id string) noteOutcome {
			operation, r := w.good(t, test.caller, test.kind, strings.TrimSuffix(act, " by name"))
			switch act {
			case "list":
				r.Before = id
			case "read by name":
				r.NoteID = ""
				if name := strings.TrimPrefix(id, "nt_") + "-" + noteMark; test.kind == "preferences" {
					r.Name = name
				} else {
					r.Task = name
				}
			default:
				r.NoteID = id
			}
			w.clock.advance(10 * time.Second) // six attempts a minute are fine
			return w.try(t, test.caller, operation, r)
		}
		for _, act := range []string{"read", "read by name", "update", "list"} {
			unknown := ask(act, "nt_missing")
			if act != "list" && unknown.code != "not_found" {
				t.Errorf("%s, %s %s: got %q for an unknown note", test.caller, act, test.kind, unknown.code)
			}
			for id := range w.owners {
				if id == test.scope {
					continue
				}
				if o := ask(act, id); o.code != unknown.code || o.refusal != unknown.refusal || fmt.Sprint(o.out) != fmt.Sprint(unknown.out) {
					t.Errorf("%s, %s %s: %s gives %q %s, an unknown one %q %s", test.caller, act, test.kind, id, o.code, o.refusal, unknown.code, unknown.refusal)
				}
			}
		}
	}
	// The same for a repository, and for the records that are none.
	for caller, repos := range map[string][]string{"writer's browser": {"gamma", "outside", "resources"}, "writer's assistant": {"gamma", "outside", "resources"},
		"operator's browser": {"outside", "resources"}, "operator's assistant": {"outside", "resources"}} {
		for _, act := range []string{"list", "read", "create", "update"} {
			ask := func(repo string) noteOutcome {
				operation, r := w.good(t, caller, "handoffs", act)
				r.RepositoryID = w.repos[repo]
				return w.try(t, caller, operation, r)
			}
			unknown := ask("unknown")
			for _, repo := range repos {
				if o := ask(repo); o.code != "not_found" || o.refusal != unknown.refusal {
					t.Errorf("%s, %s in %s: %s, want %s", caller, act, repo, o.refusal, unknown.refusal)
				}
			}
		}
	}
}

// Six attempts a minute belong to one session or one grant, whatever token brings them. Only an
// attempt that may wait for the writer counts.
func TestNoteAttemptsBelongToTheirActor(t *testing.T) {
	w := newNoteWorld(t, false, false)
	attempt := func(caller string) string {
		t.Helper()
		operation, r := w.good(t, caller, "handoffs", "create")
		r.Stream = "another"
		return w.try(t, caller, operation, r).code
	}
	counted, refused := noteCodes[stopStream], noteCodes[stopRate]
	spend := func(caller string) {
		t.Helper()
		// The first one goes through and counts like the five that the writer refuses.
		operation, r := w.good(t, caller, "handoffs", "create")
		if o := w.try(t, caller, operation, r); o.code != "" {
			t.Errorf("%s: attempt 1 got %s", caller, o.refusal)
		}
		execAll(t, w.s, "DELETE FROM ScopedNote WHERE name GLOB 'new-*'")
		for i := range 5 {
			if got := attempt(caller); got != counted {
				t.Errorf("%s: attempt %d got %q", caller, i+2, got)
			}
		}
		if got := attempt(caller); got != refused {
			t.Errorf("%s: attempt 7 got %q", caller, got)
		}
	}
	spend("fleet computer")
	spend("writer's assistant")
	digest := sha256.Sum256([]byte("refreshed"))
	retentionWrite(t, w.s, "UPDATE ConnectorGrant SET access_digest=? WHERE id='cg_writer'", digest[:])
	refreshed := w.parties["writer's assistant"]
	refreshed.p.CredentialDigest = digest[:]
	w.parties["writer's assistant"] = refreshed
	for caller, want := range map[string]string{"another token": refused, "writer's assistant": refused,
		"second session": counted, "writer's computer": counted, "second assistant": counted, "writer's browser": counted} {
		if got := attempt(caller); got != want {
			t.Errorf("%s: got %q, want %q", caller, got, want)
		}
	}
	for _, caller := range []string{"fleet computer", "writer's assistant"} {
		for _, act := range []string{"list", "read"} {
			operation, r := w.good(t, caller, "handoffs", act)
			if o := w.try(t, caller, operation, r); o.code != "" {
				t.Errorf("%s can't %s after six attempts: %q", caller, act, o.code)
			}
		}
	}
	forWriter("create", func(who, caller, _, _ string, faults []noteFault) {
		for _, f := range faults {
			if f.do == "" || f.stop > stopRate || !strings.Contains(noteMCP, who) {
				continue
			}
			w.clock.advance(time.Minute)
			execAll(t, w.s, f.do)
			for range 7 {
				if got := attempt(caller); got != noteCodes[f.stop] {
					t.Errorf("%s: got %q, want %q", caller, got, noteCodes[f.stop])
				}
			}
			execAll(t, w.s, f.undo)
			spend(caller)
		}
	})
}

// A field that an operation doesn't have makes the request malformed, and so does a missing one.
// Otherwise a caller could believe that its repository, its session or its time was heeded.
func TestNoteFieldsOfOtherOperations(t *testing.T) {
	w := newNoteWorld(t, false, false)
	optional := map[string]string{"list": " before ", "read": " valid_at recorded_at ", "create": " source_commit ", "update": " source_commit "}
	forWriter("list read create update", func(_, caller, kind, act string, _ []noteFault) {
		operation, good := w.good(t, caller, kind, act)
		w.refusesOtherFields(t, caller, operation, good, optional[act])
	})
}

// refusesOtherFields takes each field out of a good request, or puts it in, except for the optional ones.
func (w *noteWorld) refusesOtherFields(t *testing.T, caller, operation string, good NoteRequest, optional string) {
	t.Helper()
	const at = "2027-01-15T00:00:00Z"
	every := NoteRequest{ExecutionID: w.parties["writer's computer"].scope.ExecutionID, Generation: 1, RepositoryID: w.repos["alpha"], Task: "other", Name: "other",
		NoteID: "nt_alpha", Before: "nt_alpha", Stream: w.s.stream, CreationGeneration: "other", ExpectedHead: 1, Text: "other", SourceCommit: strings.Repeat("a", 40),
		ValidAt: at, RecordedAt: at, ValidFrom: at, ValidUntil: at, Sharing: "read"}
	for i, field := range reflect.VisibleFields(reflect.TypeFor[NoteRequest]()) {
		value, name := reflect.ValueOf(every).Field(i), strings.Split(field.Tag.Get("json"), ",")[0]
		if value.IsZero() {
			t.Fatalf("give the new field %s a value above", name)
		}
		r := good
		if set := reflect.ValueOf(&r).Elem().Field(i); set.IsZero() {
			set.Set(value)
		} else {
			set.SetZero()
		}
		if strings.Contains(optional, " "+name+" ") {
			continue
		}
		if o := w.try(t, caller, operation, r); o.code != noteCodes[stopForm] {
			t.Errorf("%s, %s with the wrong %s: got %q", caller, operation, name, o.code)
		}
	}
}

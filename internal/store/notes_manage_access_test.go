package store

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// The console's other operations on one note, with the fixture of notes_access_test.go. What is expected
// comes from version 2 of the contract in #1053, which has a table of these states.

// noteGate says which states stop an operation. A closed scope stops all of these.
type noteGate struct {
	act      string
	off, day noteStop
	change   bool
	fields   string // of its answer, in order
}

var noteGates = []noteGate{
	{"history", stopOff, stopDay, false, "earliest head_sequence latest note_id stream versions"},
	{"correct", stopOff, stopDay, true, "head_sequence note_id recorded_at stream"},
	{"withdraw", stopOff, stopDay, true, "head_sequence note_id recorded_at stream"},
	{"delete/preview", noStop, noStop, false, "creation_generation head_sequence note_id stream"},
	{"delete", noStop, noStop, true, "creation_generation stream"},
}

const (
	// Nothing announces a change, and the audit of a deletion is no exception.
	noteSilent  = "Event Message Delivery PersonDelivery Vote Claim Waiter Agent Execution HostToken ConsoleAction ConsoleSession ConsoleRevision ConsoleOperation Operation Meta"
	noteSave    = "CREATE TABLE SavedNote AS SELECT * FROM ScopedNote; CREATE TABLE SavedRevision AS SELECT * FROM NoteRevision"
	noteRestore = "DELETE FROM ScopedNote; DELETE FROM NoteDeletion; INSERT INTO ScopedNote SELECT * FROM SavedNote; INSERT INTO NoteRevision SELECT * FROM SavedRevision"
)

// manage is a request of the console that nothing is wrong with.
func (w *noteWorld) manage(t *testing.T, caller, kind, act string) (string, NoteRequest) {
	t.Helper()
	_, r := w.good(t, caller, kind, "update")
	text, source := r.Text, r.SourceCommit
	r.Text, r.SourceCommit = "", ""
	switch act {
	case "history", "delete/preview":
		r.Stream, r.ExpectedHead = "", 0
	case "correct":
		r.ValidFrom, r.Text, r.SourceCommit = noteTime(w.clock.Now().UnixMilli()-3600000), text, source
	}
	return kind + "/" + act, r
}

func TestNoteManageMatrix(t *testing.T) {
	// What stops each caller in an open scope: for the history, for the others, and for all of them with
	// preferences.
	callers := []struct {
		name                 string
		history, manage, own noteStop
	}{
		{"operator's browser", noStop, noStop, noStop},
		{"writer's browser", noStop, stopRight, noStop},
		{"reader's browser", noStop, stopRight, noStop},
		{"stranger's browser", stopRepository, stopRepository, noStop},
		{"former's browser", stopCredential, stopCredential, stopCredential},
		{"expired browser", stopCredential, stopCredential, stopCredential},
		{"unknown browser", stopCredential, stopCredential, stopCredential},
		{"browser before a new password", stopCredential, stopCredential, stopCredential},
		{"operator's browser at unknown", stopRepository, stopRepository, noStop},
		{"operator's browser at outside", stopRepository, stopRepository, noStop},
		{"operator's browser at resources", stopRepository, stopRepository, noStop},
		{"nobody", stopCredential, stopCredential, stopCredential},
	}
	// A repository that has ended is an unknown one.
	states := []struct {
		name, sql string
		stop, own noteStop
	}{
		{"open", "", noStop, noStop}, {"not shared", "UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0", noStop, noStop},
		{"isolated", noteIsolation, stopIsolated, stopIsolated}, {"purge", notePurge, stopPurge, stopPurge},
		{"purge in isolation", noteIsolation + ";" + notePurge, stopPurge, stopPurge},
		{"retirement", noteRetirement, stopRepository, stopRetirement},
	}
	for _, hub := range []struct {
		name       string
		off, later bool
		policy     string
		stop       noteStop
	}{{"today", false, false, "", noStop}, {"notes off", true, false, "", stopOff}, {"a new day", false, true, "", stopDay},
		{"after a restore", false, false, "UPDATE NotePolicy SET recovery_pending=1", stopRecovery}} {
		w := newNoteWorld(t, hub.off, hub.later)
		execAll(t, w.s, hub.policy, noteSave)
		before := tableState(t, w.s, noteSilent)
		for _, state := range states {
			execAll(t, w.s, noteScopesOpen, state.sql)
			for _, caller := range callers {
				for _, gate := range noteGates {
					for _, kind := range []string{"handoffs", "preferences"} {
						want := min(caller.manage, state.stop)
						if kind == "preferences" {
							want = min(caller.own, state.own)
						} else if gate.act == "history" {
							want = min(caller.history, state.stop)
						}
						switch hub.stop {
						case stopOff:
							want = min(want, gate.off)
						case stopDay, stopRecovery: // who needn't wait for the one needn't wait for the other
							if gate.day != noStop {
								want = min(want, hub.stop)
							}
						}
						where := fmt.Sprintf("%s, %s: %s, %s %s", hub.name, state.name, caller.name, gate.act, kind)
						operation, r := w.manage(t, caller.name, kind, gate.act)
						o := w.try(t, caller.name, operation, r)
						if o.code != noteCodes[want] {
							t.Errorf("%s: got %q, want %q", where, o.code, noteCodes[want])
						}
						if (want != noStop || !gate.change) && o.queued != 0 {
							t.Errorf("%s: asked for the writer", where)
						}
						if want != noStop || o.out == nil {
							continue
						}
						if got := strings.Join(slices.Sorted(maps.Keys(o.out)), " "); got != gate.fields {
							t.Errorf("%s: the answer has %s, want %s", where, got, gate.fields)
						}
						execAll(t, w.s, noteRestore)
					}
				}
			}
		}
		if tableState(t, w.s, noteSilent) != before {
			t.Errorf("%s: a change announced itself or touched something else", hub.name)
		}
	}
}

// A deleted note is as unknown as one that never was, for everybody, and a create from before the
// deletion is late.
func TestNoteDeletionTakesEffectForEverybody(t *testing.T) {
	w := newNoteWorld(t, false, false)
	for _, kind := range []string{"handoffs", "preferences"} {
		creation, late := w.good(t, "operator's browser", kind, "create")
		operation, r := w.manage(t, "operator's browser", kind, "delete")
		if o := w.try(t, "operator's browser", operation, r); o.code != "" {
			t.Fatalf("%s: %s", kind, o.refusal)
		}
		if got := w.try(t, "operator's browser", creation, late).code; got != noteCodes[stopGeneration] {
			t.Errorf("%s: a late create got %q", kind, got)
		}
	}
	for _, caller := range []string{"fleet computer", "writer's computer", "writer's browser", "operator's assistant"} {
		operation, r := w.good(t, caller, "handoffs", "read")
		if got := w.try(t, caller, operation, r).code; got != "not_found" {
			t.Errorf("%s: a deleted note gives %q", caller, got)
		}
		operation, r = w.good(t, caller, "handoffs", "list")
		if items := w.try(t, caller, operation, r).out["handoffs"]; len(items.([]map[string]any)) != 0 {
			t.Errorf("%s still lists %v", caller, items)
		}
	}
	operation, r := w.good(t, "writer's browser", "preferences", "read")
	if got := w.try(t, "writer's browser", operation, r).code; got != "" {
		t.Errorf("the operator's deletion reached another person: %q", got)
	}
}

// An operator who loses the role still belongs to the project here.
const noteStillMember = "INSERT INTO ConsoleRepositoryAccess SELECT (SELECT id FROM ConsoleAccount WHERE username='operator'),repository_id,'rw' FROM ScopedNote WHERE id='nt_alpha'"

// The faults of these operations, in the order of the checks.
var noteManageFaults = []noteFault{
	{stop: stopCredential, do: "UPDATE ConsoleAccount SET disabled=1 WHERE username='operator'", undo: "UPDATE ConsoleAccount SET disabled=0 WHERE username='operator'"},
	{stop: stopForm, edit: func(_ *noteWorld, r *NoteRequest) { r.ExecutionID = "ex_1" }},
	{stop: stopOff, acts: "history correct withdraw"},
	{stop: stopRepository, who: "handoffs", edit: func(w *noteWorld, r *NoteRequest) { r.RepositoryID = w.repos["outside"] }},
	{stop: stopRepository, who: "handoffs", do: noteRetirement, undo: noteScopesOpen},
	{stop: stopRight, who: "handoffs", acts: "correct withdraw delete/preview delete",
		do: "UPDATE ConsoleAccount SET role='member' WHERE username='operator'", undo: "UPDATE ConsoleAccount SET role='operator' WHERE username='operator'"},
	{stop: stopPurge, do: notePurge, undo: noteScopesOpen},
	{stop: stopIsolated, do: noteIsolation, undo: noteScopesOpen},
	{stop: stopRecovery, acts: "history correct withdraw", do: "UPDATE NotePolicy SET recovery_pending=1", undo: "UPDATE NotePolicy SET recovery_pending=0"},
	{stop: stopDay, acts: "history correct withdraw", do: "UPDATE NotePolicy SET committed_day_ms=committed_day_ms-86400000,age_cutoff_ms=age_cutoff_ms-86400000",
		undo: "UPDATE NotePolicy SET committed_day_ms=committed_day_ms+86400000,age_cutoff_ms=age_cutoff_ms+86400000"},
	{stop: stopStream, acts: "correct withdraw delete", edit: func(_ *noteWorld, r *NoteRequest) { r.Stream = "another" }},
	{stop: stopNote, edit: func(_ *noteWorld, r *NoteRequest) { r.NoteID = "nt_gamma" }},
	{stop: stopConflict, acts: "correct withdraw delete", edit: func(_ *noteWorld, r *NoteRequest) { r.ExpectedHead = 9 }},
	{stop: stopText, acts: "correct", edit: func(_ *noteWorld, r *NoteRequest) { r.Text = strings.Repeat(noteMark, 513) }},
	// The interval comes last, here one from before the kept history.
	{stop: noStop, acts: "correct withdraw", edit: func(_ *noteWorld, r *NoteRequest) { r.ValidFrom = "2026-01-01T00:00:00Z" }},
}

// forManager gives each of these operations with the faults that it can have.
func forManager(try func(kind string, gate noteGate, faults []noteFault)) {
	for _, kind := range []string{"handoffs", "preferences"} {
		for _, gate := range noteGates {
			var faults []noteFault
			for _, f := range noteManageFaults {
				if (f.acts == "" || slices.Contains(strings.Fields(f.acts), gate.act)) && (f.who == "" || f.who == kind) {
					faults = append(faults, f)
				}
			}
			try(kind, gate, faults)
		}
	}
}

// With two faults at once the earlier check answers, in the same words as with that fault alone.
func TestNoteManageFirstRefusalWins(t *testing.T) {
	on, off := newNoteWorld(t, false, false), newNoteWorld(t, true, false)
	for _, w := range []*noteWorld{on, off} {
		execAll(t, w.s, noteStillMember)
	}
	const caller = "operator's browser"
	forManager(func(kind string, gate noteGate, faults []noteFault) {
		for i, first := range faults {
			var alone string
			for _, second := range faults[i:] {
				w := on
				if first.stop == stopOff || second.stop == stopOff {
					w = off
				}
				operation, r := w.manage(t, caller, kind, gate.act)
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
				want := noteCodes[first.stop]
				if first.stop == noStop {
					want = "history_expired"
				}
				if o.code != want || o.refusal != alone {
					t.Errorf("%s %s: %q and %q: got %s, want %s", gate.act, kind, want, noteCodes[second.stop], o.refusal, alone)
				}
				if first.stop <= stopDay && o.queued != 0 {
					t.Errorf("%s %s: %q asked for the writer", gate.act, kind, want)
				}
			}
		}
	})
}

// The second check, in the writer, finds what ended since the one in the read snapshot.
func TestNoteManageRightsEndWhileAChangeWaits(t *testing.T) {
	w := newNoteWorld(t, false, false)
	execAll(t, w.s, noteStillMember)
	const caller = "operator's browser"
	const tables = "ScopedNote NoteRevision NoteDeletion RepositoryNoteScope AccountNoteScope Event ConsoleAction"
	before := tableState(t, w.s, tables)
	forManager(func(kind string, gate noteGate, faults []noteFault) {
		for _, f := range faults {
			if !gate.change || f.do == "" {
				continue
			}
			waits := 0
			w.beforeWriter = func() { waits++; execAll(t, w.s, f.do) }
			operation, r := w.manage(t, caller, kind, gate.act)
			o := w.try(t, caller, operation, r)
			w.beforeWriter = nil
			execAll(t, w.s, f.undo)
			want := noteCodes[f.stop]
			if f.stop == stopRepository && kind == "preferences" {
				want = noteCodes[stopRetirement]
			}
			if o.code != want || waits != 1 {
				t.Errorf("%s %s: got %q after %d waits, want %q after one", gate.act, kind, o.code, waits, want)
			}
			if after := tableState(t, w.s, tables); after != before {
				t.Errorf("%s %s: %q left something behind", gate.act, kind, o.code)
				before = after
			}
		}
	})
}

// Nobody learns from any of these operations that a note exists which the caller can't see.
func TestNoteManageOutsideItsScopeIsUnknown(t *testing.T) {
	w := newNoteWorld(t, false, false)
	for _, test := range []struct{ caller, kind, own string }{
		{"operator's browser", "handoffs", "nt_alpha"}, {"operator's browser", "preferences", "nt_operator"}, {"writer's browser", "preferences", "nt_writer"},
	} {
		for _, gate := range noteGates {
			ask := func(id string) noteOutcome {
				operation, r := w.manage(t, test.caller, test.kind, gate.act)
				r.NoteID = id
				return w.try(t, test.caller, operation, r)
			}
			unknown := ask("nt_missing")
			for id := range w.owners {
				if o := ask(id); id != test.own && (o.code != "not_found" || o.refusal != unknown.refusal) {
					t.Errorf("%s, %s %s of %s: %s, want %s", test.caller, gate.act, test.kind, id, o.refusal, unknown.refusal)
				}
			}
			execAll(t, w.s, "DELETE FROM NoteDeletion")
		}
	}
}

func TestNoteManageFieldsOfOtherOperations(t *testing.T) {
	w := newNoteWorld(t, false, false)
	optional := map[string]string{"history": " before ", "correct": " valid_until source_commit ", "withdraw": " valid_from valid_until "}
	for _, kind := range []string{"handoffs", "preferences"} {
		for _, gate := range noteGates {
			operation, good := w.manage(t, "operator's browser", kind, gate.act)
			w.refusesOtherFields(t, "operator's browser", operation, good, optional[gate.act])
		}
	}
}

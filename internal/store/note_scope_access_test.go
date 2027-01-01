package store

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
)

// The console's operations on a whole scope, with the fixture of notes_access_test.go. What is expected
// comes from version 2 of the contract in #1053, which has a table of these states.

// Between wider and narrower there has to be something.
const noteHalfShared = noteScopesOpen + "; UPDATE RepositoryNoteScope SET mcp_update=0"

var noteScopeGates = []noteGate{
	{"sharing wider", stopOff, stopDay, true, "creation_generation stream"},
	{"sharing narrower", stopOff, noStop, true, "creation_generation stream"}, // taking a right away always works
	{"sharing again", stopOff, noStop, true, "creation_generation stream"},    // so a review can end with the same value
	{"purge/preview", noStop, noStop, false, "count creation_generation stream"},
	{"purge", noStop, noStop, true, "stream"},
}

// manageScope is a request of the console that nothing is wrong with.
func (w *noteWorld) manageScope(t *testing.T, caller, kind, act string) (string, NoteRequest) {
	t.Helper()
	_, made := w.good(t, caller, kind, "create")
	r := NoteRequest{RepositoryID: made.RepositoryID}
	act, value, _ := strings.Cut(act, " ")
	switch act {
	case "sharing":
		r.Stream, r.Sharing = made.Stream, map[string]string{"wider": "update", "narrower": "off", "again": "read"}[value]
	case "purge":
		r.Stream, r.CreationGeneration = made.Stream, made.CreationGeneration
	}
	return kind + "/" + act, r
}

func TestNoteScopeMatrix(t *testing.T) {
	callers := []struct {
		name        string
		manage, own noteStop
	}{
		{"operator's browser", noStop, noStop},
		{"writer's browser", stopRight, noStop},
		{"reader's browser", stopRight, noStop},
		{"stranger's browser", stopRepository, noStop},
		{"former's browser", stopCredential, stopCredential},
		{"expired browser", stopCredential, stopCredential},
		{"unknown browser", stopCredential, stopCredential},
		{"browser before a new password", stopCredential, stopCredential},
		{"operator's browser at unknown", stopRepository, noStop},
		{"operator's browser at outside", stopRepository, noStop},
		{"operator's browser at resources", stopRepository, noStop},
		{"nobody", stopCredential, stopCredential},
	}
	states := []struct {
		name, sql string
		stop, own noteStop
	}{
		{"open", "", noStop, noStop}, {"isolated", noteIsolation, stopIsolated, stopIsolated}, {"purge", notePurge, stopPurge, stopPurge},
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
			execAll(t, w.s, noteHalfShared, state.sql)
			for _, caller := range callers {
				for _, gate := range noteScopeGates {
					for _, kind := range []string{"handoffs", "preferences"} {
						right, closed := caller.manage, state.stop
						if kind == "preferences" {
							if strings.HasPrefix(gate.act, "sharing") {
								continue // preferences have no sharing
							}
							right, closed = caller.own, state.own
						}
						if closed == stopIsolated && strings.HasPrefix(gate.act, "purge") {
							closed = noStop
						}
						want := min(right, closed)
						switch hub.stop {
						case stopOff:
							want = min(want, gate.off)
						case stopDay, stopRecovery:
							if gate.day != noStop {
								want = min(want, hub.stop)
							}
						}
						where := fmt.Sprintf("%s, %s: %s, %s %s", hub.name, state.name, caller.name, gate.act, kind)
						operation, r := w.manageScope(t, caller.name, kind, gate.act)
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
						execAll(t, w.s, noteRestore, noteHalfShared, state.sql)
					}
				}
			}
		}
		if tableState(t, w.s, noteSilent) != before {
			t.Errorf("%s: a change announced itself or touched something else", hub.name)
		}
	}
}

// The faults of these operations, in the order of the checks.
var noteScopeFaults = []noteFault{
	{stop: stopCredential, do: "UPDATE ConsoleAccount SET disabled=1 WHERE username='operator'", undo: "UPDATE ConsoleAccount SET disabled=0 WHERE username='operator'"},
	{stop: stopForm, edit: func(_ *noteWorld, r *NoteRequest) { r.ExecutionID = "ex_1" }},
	{stop: stopOff, acts: "sharing"},
	{stop: stopRepository, who: "handoffs", edit: func(w *noteWorld, r *NoteRequest) { r.RepositoryID = w.repos["outside"] }},
	{stop: stopRepository, who: "handoffs", do: noteRetirement, undo: noteHalfShared},
	{stop: stopRight, who: "handoffs", do: "UPDATE ConsoleAccount SET role='member' WHERE username='operator'", undo: "UPDATE ConsoleAccount SET role='operator' WHERE username='operator'"},
	{stop: stopPurge, do: notePurge, undo: noteHalfShared},
	{stop: stopIsolated, acts: "sharing", do: noteIsolation, undo: noteHalfShared},
	{stop: stopRecovery, acts: "wider", do: "UPDATE NotePolicy SET recovery_pending=1", undo: "UPDATE NotePolicy SET recovery_pending=0"},
	{stop: stopDay, acts: "wider", do: "UPDATE NotePolicy SET committed_day_ms=committed_day_ms-86400000,age_cutoff_ms=age_cutoff_ms-86400000",
		undo: "UPDATE NotePolicy SET committed_day_ms=committed_day_ms+86400000,age_cutoff_ms=age_cutoff_ms+86400000"},
	{stop: stopStream, acts: "sharing purge", edit: func(_ *noteWorld, r *NoteRequest) { r.Stream = "another" }},
	{stop: stopGeneration, acts: "purge", edit: func(_ *noteWorld, r *NoteRequest) { r.CreationGeneration = "old" }},
}

// forScope gives each of these operations with the faults that it can have.
func forScope(try func(kind string, gate noteGate, faults []noteFault)) {
	for _, kind := range []string{"handoffs", "preferences"} {
		for _, gate := range noteScopeGates {
			if kind == "preferences" && strings.HasPrefix(gate.act, "sharing") {
				continue
			}
			var faults []noteFault
			for _, f := range noteScopeFaults {
				applies := f.acts == ""
				for _, act := range strings.Fields(f.acts) {
					applies = applies || act == gate.act || strings.HasPrefix(gate.act, "sharing") && strings.Contains(gate.act, act)
				}
				if applies && (f.who == "" || f.who == kind) {
					faults = append(faults, f)
				}
			}
			try(kind, gate, faults)
		}
	}
}

// With two faults at once the earlier check answers, in the same words as with that fault alone.
func TestNoteScopeFirstRefusalWins(t *testing.T) {
	on, off := newNoteWorld(t, false, false), newNoteWorld(t, true, false)
	for _, w := range []*noteWorld{on, off} {
		execAll(t, w.s, noteHalfShared, noteStillMember)
	}
	const caller = "operator's browser"
	forScope(func(kind string, gate noteGate, faults []noteFault) {
		for i, first := range faults {
			var alone string
			for _, second := range faults[i:] {
				w := on
				if first.stop == stopOff || second.stop == stopOff {
					w = off
				}
				operation, r := w.manageScope(t, caller, kind, gate.act)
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
					t.Errorf("%s %s: %q and %q: got %s, want %s", gate.act, kind, noteCodes[first.stop], noteCodes[second.stop], o.refusal, alone)
				}
				if first.stop <= stopDay && o.queued != 0 {
					t.Errorf("%s %s: %q asked for the writer", gate.act, kind, noteCodes[first.stop])
				}
			}
		}
	})
}

// The second check, in the writer, finds what ended since the one in the read snapshot.
func TestNoteScopeRightsEndWhileAChangeWaits(t *testing.T) {
	w := newNoteWorld(t, false, false)
	execAll(t, w.s, noteHalfShared, noteStillMember)
	const caller = "operator's browser"
	const tables = "ScopedNote NoteRevision NoteDeletion RepositoryNoteScope AccountNoteScope Event ConsoleAction"
	before := tableState(t, w.s, tables)
	forScope(func(kind string, gate noteGate, faults []noteFault) {
		for _, f := range faults {
			if !gate.change || f.do == "" {
				continue
			}
			waits := 0
			w.beforeWriter = func() { waits++; execAll(t, w.s, f.do) }
			operation, r := w.manageScope(t, caller, kind, gate.act)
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

// What a successful change means for everybody else.
func TestNoteScopeChangeTakesEffect(t *testing.T) {
	w := newNoteWorld(t, false, false)
	execAll(t, w.s, noteSave)
	do := func(caller, kind, act string) map[string]any {
		t.Helper()
		operation, r := w.manageScope(t, caller, kind, act)
		o := w.try(t, caller, operation, r)
		if o.code != "" {
			t.Errorf("%s, %s %s: %s", caller, act, kind, o.refusal)
		}
		return o.out
	}
	code := func(caller, kind, act string) string {
		t.Helper()
		operation, r := w.good(t, caller, kind, act)
		return w.try(t, caller, operation, r).code
	}
	// Sharing binds agents and assistants and no person. A call ends a review.
	execAll(t, w.s, noteHalfShared, "UPDATE RepositoryNoteScope SET mcp_read=0,sharing_review=1")
	do("operator's browser", "handoffs", "sharing wider")
	if count(t, w.s, "SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id=? AND mcp_read=1 AND mcp_update=1 AND sharing_review=0", w.repos["alpha"]) != 1 ||
		count(t, w.s, "SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id<>? AND mcp_read=1", w.repos["alpha"]) != 0 {
		t.Error("sharing opened the wrong repository, or left the review")
	}
	do("operator's browser", "handoffs", "sharing narrower")
	for caller, want := range map[string]string{"fleet computer": "forbidden", "operator's computer": "forbidden", "operator's assistant": "forbidden", "writer's browser": ""} {
		if got := code(caller, "handoffs", "read"); got != want {
			t.Errorf("sharing off: %s got %q, want %q", caller, got, want)
		}
	}
	execAll(t, w.s, noteRestore, noteScopesOpen)
	// The commit of a purge closes its scope, and no other. A second confirmation is refused.
	for kind, other := range map[string]string{"handoffs": "preferences", "preferences": "handoffs"} {
		if n := fmt.Sprint(do("operator's browser", kind, "purge/preview")["count"]); n != "1" {
			t.Errorf("%s: the preview counts %s notes", kind, n)
		}
		operation, r := w.manageScope(t, "operator's browser", kind, "purge")
		if first := w.try(t, "operator's browser", operation, r).code; first != "" {
			t.Errorf("%s: the confirmation got %q", kind, first)
		}
		if again := w.try(t, "operator's browser", operation, r).code; again != noteCodes[stopPurge] {
			t.Errorf("%s: a second confirmation got %q", kind, again)
		}
		if got := code("operator's browser", kind, "list"); got != noteCodes[stopPurge] {
			t.Errorf("%s: a list during the purge got %q", kind, got)
		}
		if got := code("operator's browser", other, "list"); got != "" {
			t.Errorf("the purge of %s closed %s: %q", kind, other, got)
		}
		if got := code("writer's browser", "preferences", "list"); got != "" {
			t.Errorf("the purge of %s closed another person's preferences: %q", kind, got)
		}
		execAll(t, w.s, noteRestore, noteScopesOpen)
	}
}

// The value that the sharing has already makes nothing wider, so it doesn't wait for the day. An
// operator can end a review with it, and leave everything closed.
func TestNoteScopeKeepsItsSharingOnAnyDay(t *testing.T) {
	w := newNoteWorld(t, false, true)
	for sharing, rights := range map[string]string{"off": "mcp_read=0,mcp_update=0", "read": "mcp_read=1,mcp_update=0", "update": "mcp_read=1,mcp_update=1"} {
		execAll(t, w.s, noteScopesOpen, "UPDATE RepositoryNoteScope SET "+rights, "UPDATE RepositoryNoteScope SET sharing_review=1 WHERE mcp_read=0")
		operation, r := w.manageScope(t, "operator's browser", "handoffs", "sharing again")
		r.Sharing = sharing
		if o := w.try(t, "operator's browser", operation, r); o.code != "" {
			t.Errorf("%s: %s", sharing, o.refusal)
		}
		if count(t, w.s, "SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id=? AND sharing_review=0 AND "+strings.ReplaceAll(rights, ",", " AND "), r.RepositoryID) != 1 {
			t.Errorf("%s: the review goes on, or the sharing is another one", sharing)
		}
	}
}

// No computer and no assistant manages notes, whatever its person may do in the browser.
func TestNoteManagementBelongsToTheBrowser(t *testing.T) {
	w := newNoteWorld(t, false, false)
	execAll(t, w.s, noteHalfShared)
	const tables = "ScopedNote NoteRevision NoteDeletion RepositoryNoteScope AccountNoteScope"
	before := tableState(t, w.s, tables)
	for _, caller := range []string{"fleet computer", "operator's computer", "writer's computer", "operator's assistant", "writer's assistant"} {
		for _, kind := range []string{"handoffs", "preferences"} {
			for _, gate := range slices.Concat(noteGates, noteScopeGates) {
				browser := strings.Fields(caller)[0] + " browser"
				if caller == "fleet computer" {
					browser = "operator's browser"
				}
				ask := w.manage
				if strings.HasPrefix(gate.act, "sharing") || strings.HasPrefix(gate.act, "purge") {
					ask = w.manageScope
				}
				operation, r := ask(t, browser, kind, gate.act)
				o := w.try(t, caller, operation, r)
				if o.code != "forbidden" && o.code != "bad_request" || o.queued != 0 {
					t.Errorf("%s, %s: got %q", caller, operation, o.code)
				}
			}
		}
	}
	if tableState(t, w.s, tables) != before {
		t.Error("something changed")
	}
}

func TestNoteScopeFieldsOfOtherOperations(t *testing.T) {
	w := newNoteWorld(t, false, false)
	forScope(func(kind string, gate noteGate, _ []noteFault) {
		operation, good := w.manageScope(t, "operator's browser", kind, gate.act)
		w.refusesOtherFields(t, "operator's browser", operation, good, "")
	})
}

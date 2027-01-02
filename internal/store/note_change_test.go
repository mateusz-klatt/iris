package store

import (
	"errors"
	"fmt"
	"maps"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

// A noteBrowser is an operator in the console, in front of the handoffs of one repository or of their own
// preferences.
type noteBrowser struct {
	*memberHub
	t     *testing.T
	p     Principal
	actor string
	kind  string
}

func newNoteBrowser(t *testing.T, kind, displayName string) *noteBrowser {
	t.Helper()
	h := newMemberHub(t)
	checkNoteLimits(t, h.s, NoteLimits{}, NoteLimits{30, 100})
	operator, err := h.s.CreateConsoleAccount(t.Context(), ConsoleAccountInput{Username: "operator", PasswordHash: consoleArgonTestHash, Role: "operator", DisplayName: displayName})
	if err != nil {
		t.Fatal(err)
	}
	return &noteBrowser{memberHub: h, t: t, p: consoleTestPrincipal(t, h.s, operator), actor: operator.ID, kind: kind}
}

func (d *noteBrowser) do(action string, r NoteRequest) (map[string]any, error) {
	if d.kind == "handoffs" {
		r.RepositoryID = d.repos["alpha"]
	}
	return d.s.Notes(WithAuthorization(d.t.Context(), d.p), d.kind+"/"+action, r)
}

func (d *noteBrowser) must(action string, r NoteRequest) map[string]any {
	d.t.Helper()
	out, err := d.do(action, r)
	if err != nil || out["stream"] != d.s.stream {
		d.t.Fatalf("%s %s: %v, %v", action, d.kind, out, err)
	}
	return out
}

func (d *noteBrowser) refused(action string, r NoteRequest, code string) map[string]any {
	d.t.Helper()
	_, err := d.do(action, r)
	return noteRefusal(d.t, err, code)
}

// create makes a note and returns its ID.
func (d *noteBrowser) create(name, text string) string {
	d.t.Helper()
	r := NoteRequest{Stream: d.s.stream, Text: text, CreationGeneration: d.must("list", NoteRequest{})["creation_generation"].(string)}
	if d.kind == "handoffs" {
		r.Task = name
	} else {
		r.Name = name
	}
	return d.must("record", r)["note_id"].(string)
}

// change is a request at the note's newest version.
func (d *noteBrowser) change(id string) NoteRequest {
	d.t.Helper()
	return NoteRequest{Stream: d.s.stream, NoteID: id, ExpectedHead: d.must("delete/preview", NoteRequest{NoteID: id})["head_sequence"].(int64)}
}

// ADR 057 has this table in days of June. Here each day is a minute.
func TestNoteCorrectionsAndWithdrawals(t *testing.T) {
	// A person without a display name goes by their username.
	for kind, name := range map[string][2]string{"handoffs": {"Anna", "Anna"}, "preferences": {"", "operator"}} {
		t.Run(kind, func(t *testing.T) {
			d := newNoteBrowser(t, kind, name[0])
			june := d.clock.Now()
			day := func(n int) string { return noteTime(june.Add(time.Duration(n) * time.Minute).UnixMilli()) }
			passed, source := 0, strings.Repeat("a", 40)
			until := func(n int) {
				d.clock.advance(time.Duration(n-passed) * time.Minute)
				passed = n
			}
			changed := d.s.Changes()
			until(1)
			id := d.create("release", "A")
			change := func(n int, action string, r NoteRequest) {
				t.Helper()
				until(n)
				head := d.change(id)
				r.Stream, r.NoteID, r.ExpectedHead = head.Stream, head.NoteID, head.ExpectedHead
				want := map[string]any{"stream": d.s.stream, "note_id": id, "head_sequence": head.ExpectedHead + 1, "recorded_at": day(n)}
				if got := d.must(action, r); !reflect.DeepEqual(got, want) {
					t.Fatalf("%s on day %d: %v, want %v", action, n, got, want)
				}
			}
			change(10, "correct", NoteRequest{ValidFrom: day(4), ValidUntil: day(6), Text: "B"})
			change(12, "correct", NoteRequest{ValidFrom: day(5), ValidUntil: day(7), Text: "C", SourceCommit: source})
			change(14, "withdraw", NoteRequest{})
			change(16, "withdraw", NoteRequest{ValidFrom: day(2), ValidUntil: day(3)})
			change(18, "correct", NoteRequest{ValidFrom: day(17), Text: "D"}) // from then on for good
			until(20)

			for _, test := range []struct {
				valid, recorded int
				want            string
			}{
				{5, 8, "A"}, {5, 11, "B"}, {6, 11, "A"}, {5, 13, "C"}, {5, 20, "C"}, {4, 20, "B"}, {7, 20, "A"},
				{14, 20, "withdrawn"}, {13, 20, "A"}, {16, 20, "withdrawn"}, {16, 13, "A"}, {17, 20, "D"}, {20, 20, "D"}, {17, 17, "withdrawn"},
				{2, 20, "withdrawn"}, {2, 15, "A"}, {3, 20, "A"}, {0, 20, "no_fact"},
			} {
				r := NoteRequest{NoteID: id, ValidAt: day(test.valid), RecordedAt: day(test.recorded)}
				got := d.must("read", r)
				text, _ := got["untrusted_data"].(map[string]any)["text"].(string)
				if got["state"] != "fact" {
					text = got["state"].(string)
				}
				if text != test.want {
					t.Errorf("day %d as known on day %d: %q, want %q", test.valid, test.recorded, text, test.want)
				}
			}

			version := func(sequence, recorded, from, until int, text, source string) map[string]any {
				data := map[string]any{"author_name": name[1]}
				v := map[string]any{"sequence": int64(sequence), "recorded_at": day(recorded), "valid_from": day(from), "state": "withdrawn",
					"author": map[string]any{"kind": "person", "account_id": d.actor}, "untrusted_data": data}
				if until != 0 {
					v["valid_until"] = day(until)
				}
				if text != "" {
					v["state"], data["text"] = "fact", text
				}
				if source != "" {
					data["source_commit"] = source
				}
				return v
			}
			want := map[string]any{"stream": d.s.stream, "note_id": id, "head_sequence": int64(6), "latest": day(20), "versions": []map[string]any{
				version(6, 18, 17, 0, "D", ""), version(5, 16, 2, 3, "", ""), version(4, 14, 14, 0, "", ""),
				version(3, 12, 5, 7, "C", source), version(2, 10, 4, 6, "B", ""), version(1, 1, 1, 0, "A", ""),
			}}
			got := d.must("history", NoteRequest{NoteID: id})
			if want["earliest"] = d.must("read", NoteRequest{NoteID: id})["earliest"]; !reflect.DeepEqual(got, want) {
				t.Errorf("history\n%v, want\n%v", got, want)
			}

			// An interval that can't be is refused, and nothing is recorded.
			head := d.change(id)
			for _, test := range []struct{ from, until, code string }{
				{day(21), "", "bad_request"}, {day(5), day(21), "bad_request"}, {day(5), day(5), "bad_request"}, {day(5), day(4), "bad_request"},
				{"", day(5), "bad_request"}, {"2026-01-01T00:00:00Z", "", "history_expired"},
				// A time that can't be read is never taken for one that was left out.
				{"yesterday", "", "bad_request"}, {day(5), "tomorrow", "bad_request"},
			} {
				r := head
				r.ValidFrom, r.ValidUntil = test.from, test.until
				d.refused("withdraw", r, test.code)
				if r.Text = "E"; test.from != "" {
					d.refused("correct", r, test.code)
				}
			}
			if after := d.change(id); after != head || d.s.Changes() != changed {
				t.Errorf("a refusal recorded a version, or a change woke the streams: %+v, want %+v", after, head)
			}
		})
	}
}

func TestNoteHistoryPages(t *testing.T) {
	d := newNoteBrowser(t, "handoffs", "")
	id := d.create("release", "text 1")
	page := func(before string) (sequences []int64, next string) {
		t.Helper()
		out := d.must("history", NoteRequest{NoteID: id, Before: before})
		for _, v := range out["versions"].([]map[string]any) {
			sequences = append(sequences, v["sequence"].(int64))
			if text := v["untrusted_data"].(map[string]any)["text"]; text != fmt.Sprint("text ", v["sequence"]) {
				t.Errorf("version %v has %q", v["sequence"], text)
			}
		}
		next, _ = out["next"].(string)
		return sequences, next
	}
	check := func(what string, got []int64, newest, oldest int64) {
		t.Helper()
		var want []int64
		for n := newest; n >= oldest; n-- {
			want = append(want, n)
		}
		if !slices.Equal(got, want) {
			t.Errorf("%s has %v, want %d to %d", what, got, newest, oldest)
		}
	}
	update := func() {
		t.Helper()
		d.clock.advance(time.Second)
		r := d.change(id)
		r.Text = fmt.Sprint("text ", r.ExpectedHead+1)
		d.must("record", r)
	}
	for range 19 {
		update()
	}
	all, next := page("")
	if check("a full page", all, 20, 1); next != "" {
		t.Errorf("a full page promises more: %q", next)
	}
	for range 25 {
		update()
	}
	first, next := page("")
	check("the first page", first, 45, 26)
	update() // a newer version doesn't move the second page
	second, last := page(next)
	check("the second page", second, 25, 6)
	rest, end := page(last)
	if check("the last page", rest, 5, 1); end != "" {
		t.Errorf("the last page promises more: %q", end)
	}

	// With a limit of 10 the hub answers from version 36 on, which is the oldest that still applies then.
	// The others are still there until the cleanup comes, but nobody sees them any more.
	checkNoteLimits(t, d.s, NoteLimits{Versions: 10}, NoteLimits{30, 10})
	short, next := page("")
	if check("the shorter history", short, 46, 36); next != "" || count(t, d.s, "SELECT count(*) FROM NoteRevision WHERE note_id=?", id) != 46 {
		t.Errorf("the shorter history promises more: %q", next)
	}
	for _, before := range []string{last, "1", "-1"} {
		if gone, next := page(before); len(gone) != 0 || next != "" {
			t.Errorf("before %s there is %v and then %q", before, gone, next)
		}
	}
	for _, before := range []string{"x", "1.5", id, "99999999999999999999"} {
		if details := d.refused("history", NoteRequest{NoteID: id, Before: before}, "bad_request"); len(details) != 0 {
			t.Errorf("cursor %q: %v", before, details)
		}
	}
}

// A deletion names the version that its person has seen, and removes nothing newer.
func TestNoteDeletionAfterAPreview(t *testing.T) {
	for _, kind := range []string{"handoffs", "preferences"} {
		t.Run(kind, func(t *testing.T) {
			d := newNoteBrowser(t, kind, "")
			id, other := d.create("release", "first"), d.create("other", "stays")
			list := d.must("list", NoteRequest{})
			preview := d.must("delete/preview", NoteRequest{NoteID: id})
			if want := map[string]any{"stream": d.s.stream, "creation_generation": list["creation_generation"], "note_id": id, "head_sequence": int64(1)}; !maps.Equal(preview, want) {
				t.Fatalf("preview %v, want %v", preview, want)
			}
			seen := d.change(id)
			update := seen
			update.Text = "second"
			d.must("record", update)
			if details := d.refused("delete", seen, "conflict"); details["note_id"] != id || details["head_sequence"] != int64(2) {
				t.Errorf("the refusal doesn't name the newer version: %v", details)
			}
			if got := d.must("read", NoteRequest{NoteID: id})["untrusted_data"].(map[string]any)["text"]; got != "second" {
				t.Errorf("the refused deletion left %q", got)
			}

			changed := d.s.Changes()
			d.clock.advance(time.Second)
			out := d.must("delete", d.change(id))
			list = d.must("list", NoteRequest{})
			if items := list[kind].([]map[string]any); len(out) != 2 || out["creation_generation"] != list["creation_generation"] ||
				out["creation_generation"] == preview["creation_generation"] || len(items) != 1 || items[0]["note_id"] != other {
				t.Errorf("after the deletion: %v, %v", out, list)
			}
			if count(t, d.s, "SELECT count(*) FROM NoteDeletion WHERE note_id=? AND actor_id=? AND deleted_ms=? AND action='delete'", id, d.actor, d.clock.Now().UnixMilli()) != 1 ||
				count(t, d.s, "SELECT (SELECT count(*) FROM NoteDeletion)+(SELECT count(*) FROM NoteRevision)") != 2 || d.s.Changes() != changed {
				t.Error("the deletion left a version, lacks its entry or woke the streams")
			}
			for _, action := range []string{"read", "history", "delete/preview"} {
				d.refused(action, NoteRequest{NoteID: id}, "not_found")
			}
		})
	}
}

// Each storage failure reaches the caller, and none leaves half a change.
func TestNoteChangeStorageFailures(t *testing.T) {
	d := newNoteBrowser(t, "handoffs", "")
	id := d.create("release", "text")
	head := d.change(id)
	f := installFaultDriver(t, d.s, d.file)
	const tables = noteHistoryTables + " NoteDeletion"
	from := noteTime(d.clock.Now().UnixMilli())
	for _, action := range []string{"history", "delete/preview", "correct", "withdraw", "delete"} {
		r := head
		switch action {
		case "correct":
			r.ValidFrom, r.Text = from, "corrected"
		case "withdraw":
			r.ExpectedHead = 2 // after the correction
		case "delete":
			r.ExpectedHead = 3
		default:
			r = NoteRequest{NoteID: id}
		}
		before, failed := tableState(t, d.s, tables), 0
		for at := 1; ; at++ {
			f.at, f.count = at, 0
			out, err := d.do(action, r)
			reached := f.count >= at
			f.at = 0
			if !reached {
				if err != nil || out == nil {
					t.Fatalf("%s without a fault: %v, %v", action, out, err)
				}
				break
			}
			failed++
			if out != nil || !errors.Is(err, errStorageFault) || tableState(t, d.s, tables) != before {
				t.Fatalf("%s, fault %d: %v, %v", action, at, out, err)
			}
		}
		if quiet := !strings.Contains(noteLooks, " "+action+" "); failed < 5 || (tableState(t, d.s, tables) != before) != quiet {
			t.Errorf("%s: %d faults, and the change after them is missing or too much", action, failed)
		}
	}
}

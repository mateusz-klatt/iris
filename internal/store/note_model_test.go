package store

import (
	"database/sql"
	"errors"
	"fmt"
	"math"
	"math/rand/v2"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

const (
	noteModelSeeds  = 12
	noteModelSteps  = 100
	noteModelDay    = 6 // milliseconds in a day of the model's calendar
	noteModelTables = noteHistoryTables + " AccountNoteScope NoteDeletion"
)

// modelNote keeps every version for ever and answers by the words of ADR 057. It prunes nothing, so
// it cannot share a mistake about what may be pruned.
type modelNote struct {
	owner    noteOwner
	name, id string         // no id while the key is free
	versions []modelVersion // oldest first
	bound    int64          // F
	// What the last write of this note left in its row: F then, and the count change it had seen.
	savedBound, savedCount int64
}

type modelVersion struct {
	sequence, recorded, from, until int64  // until is math.MaxInt64 without an end
	body                            string // empty in a withdrawal
}

// floor is the latest of the previous bound, the age cutoff and the recorded time of the (N+1)th
// newest version that was ever written, including the proposed one.
func (n *modelNote) floor(w noteWindow, proposed ...modelVersion) int64 {
	floor := max(n.bound, w.cutoffMS)
	if all := slices.Concat(n.versions, proposed); len(all) > w.limit {
		floor = max(floor, all[len(all)-w.limit-1].recorded)
	}
	return floor
}

// now is the latest of the clock, the bound and the last recorded time.
func (n *modelNote) now(w noteWindow) int64 {
	return max(w.observedMS, n.floor(w), n.head().recorded)
}

func (n *modelNote) head() modelVersion {
	if len(n.versions) == 0 {
		return modelVersion{recorded: math.MinInt64}
	}
	return n.versions[len(n.versions)-1]
}

// at is the highest sequence recorded by r whose interval contains v.
func (n *modelNote) at(v, r int64) (winner modelVersion) {
	for _, version := range n.versions {
		if version.recorded <= r && version.from <= v && v < version.until {
			winner = version
		}
	}
	return winner
}

// kept is the version that answers at (bound,bound), and every one recorded after the bound.
func (n *modelNote) kept(bound int64) (kept []modelVersion) {
	if boundary := n.at(bound, bound); boundary.sequence != 0 {
		kept = append(kept, boundary)
	}
	for _, version := range n.versions {
		if version.recorded > bound {
			kept = append(kept, version)
		}
	}
	return kept
}

// noteModel sends the same random changes, clocks and policies to the store and to the model.
type noteModel struct {
	*testing.T
	s           *Store
	fault       *storageFault
	rnd         *rand.Rand
	quiet       int // of 20 steps, those that only move the clock
	day         int64
	w           noteWindow
	notes       []*modelNote           // in the order of their keys
	gone        string                 // the ID of a deleted note
	generations map[noteOwner][]string // newest last
	seen        map[string]int
	steps       []string
}

// The store prunes and the model does not. After each step every pair of times, from before F to after
// now, must have the same answer in both. The seeds are fixed, so a failure repeats, and it prints the
// steps that led to it.
func TestNoteHistoryMatchesAnUnprunedModel(t *testing.T) {
	s, file := mutationFixture(t)
	fault := installFaultDriver(t, s, file)
	// Nothing here has to survive a crash, and waiting for the disk would take most of the time.
	execAll(t, s, "PRAGMA synchronous=OFF")
	seen, ran := map[string]int{}, 0
	for seed := range uint64(noteModelSeeds) {
		t.Run(fmt.Sprintf("seed=%d", seed), func(t *testing.T) {
			ran++
			execAll(t, s, "DELETE FROM ScopedNote")
			m := &noteModel{T: t, s: s, fault: fault, rnd: rand.New(rand.NewPCG(seed, 57)), seen: seen}
			m.run(seed)
		})
	}
	if ran < noteModelSeeds {
		return
	}
	// Without these situations equal answers would prove little.
	for _, situation := range []string{
		"conflict", "bad_request", "history_expired", "stale_generation", "not_found",
		"open correction", "finite correction", "open withdrawal", "finite withdrawal", "no fact", "withdrawn",
		"clock behind the note", "clock behind the cutoff", "cleanup behind", "higher limit",
		"head pruned", "several versions at the bound", "storage fault",
	} {
		if seen[situation] == 0 {
			t.Errorf("no seed reached: %s", situation)
		}
	}
}

func (m *noteModel) run(seed uint64) {
	// Zero and negative times are ordinary times. They must never stand for a missing one.
	m.day = []int64{0, -2 * noteModelDay, 1_800_000_000_000, -60_000_000_000_000}[seed%4]
	m.w = noteWindow{observedMS: m.day, cutoffMS: m.day - noteModelDay, limit: 1 + m.rnd.IntN(5)}
	m.quiet = 1 + m.rnd.IntN(10)
	project, account := noteOwner{id: "r"}, noteOwner{id: "a", preferences: true}
	m.notes = []*modelNote{{owner: project, name: "key-one"}, {owner: project, name: "key-two"}, {owner: account, name: "key-one"}}
	m.generations = map[noteOwner][]string{
		project: {currentNoteGeneration(m.T, m.s, project)}, account: {currentNoteGeneration(m.T, m.s, account)},
	}
	changed, events := m.s.changed, count(m.T, m.s, "SELECT count(*) FROM Event")
	defer func() {
		if m.Failed() {
			m.Logf("the steps of seed %d:\n%s", seed, strings.Join(m.steps, "\n"))
		}
	}()
	for range noteModelSteps {
		m.step()
	}
	if m.s.changed != changed || count(m.T, m.s, "SELECT count(*) FROM Event") != events {
		m.Fatal("a note woke a stream or wrote an event")
	}
}

func (m *noteModel) step() {
	n := m.notes[m.rnd.IntN(len(m.notes))]
	// A policy or a clock reaches every note. A change of one note must not, which the next move of
	// the clock shows.
	touched := m.notes
	switch k := m.rnd.IntN(20); {
	case k < m.quiet:
		m.tick()
	case n.id == "":
		m.create(n)
	case k == 10 || k == 11:
		m.newDay()
	case k == 12:
		m.newLimit()
	case k == 13 || k == 14:
		m.sweep("next_cleanup_ms<=? OR count_generation<?", m.w.cutoffMS, m.w.countGeneration)
	case k == 15 && m.rnd.IntN(3) == 0:
		m.remove(n)
	case k == 16 && m.rnd.IntN(3) == 0:
		m.create(n)
	default:
		m.edit(n)
		touched = []*modelNote{n}
	}
	if err := m.s.readTransact(m.Context(), func(tx *transaction) error {
		for _, n := range touched {
			if n.id != "" {
				n.bound = n.floor(m.w) // at once, before any cleanup
				m.compare(tx, n)
			}
		}
		if n.id != "" {
			m.compareCallers(tx, n)
		}
		return nil
	}); err != nil {
		m.Fatal(err)
	}
}

func (m *noteModel) did(format string, args ...any) {
	m.steps = append(m.steps, fmt.Sprintf("%3d. ", len(m.steps)+1)+fmt.Sprintf(format, args...))
}

// tick lets the clock go on, jump within the committed day or go back. The clock of a hub never falls
// behind the cutoff. This one may, because F is a part of effective now.
func (m *noteModel) tick() {
	switch m.rnd.IntN(4) {
	case 0:
		m.w.observedMS -= 1 + m.rnd.Int64N(2*noteModelDay)
	case 1:
		m.w.observedMS = m.day + m.rnd.Int64N(noteModelDay)
	default:
		m.w.observedMS += 1 + m.rnd.Int64N(2)
	}
	m.w.observedMS = min(max(m.w.observedMS, m.w.cutoffMS-2), m.day+noteModelDay-1)
	m.did("clock at %d", m.w.observedMS)
}

// newDay may skip a day or come with another age limit. A higher one leaves the cutoff in place.
func (m *noteModel) newDay() {
	m.day += noteModelDay * (1 + m.rnd.Int64N(2))
	m.w.observedMS = max(m.w.observedMS, m.day)
	m.w.cutoffMS = max(m.w.cutoffMS, m.day-noteModelDay*(1+m.rnd.Int64N(2)))
	m.did("day %d, cutoff %d", m.day, m.w.cutoffMS)
}

// newLimit first finishes the sweep of the previous count change, which the policy waits for. Otherwise
// a higher limit could bring back what a reader was already refused.
func (m *noteModel) newLimit() {
	for range m.notes {
		m.sweep("count_generation<?", m.w.countGeneration)
	}
	limit := 1 + m.rnd.IntN(5)
	if limit < m.w.limit {
		m.w.countGeneration++
	} else if limit > m.w.limit {
		m.seen["higher limit"]++
	}
	m.w.limit = limit
	m.did("limit %d", limit)
}

// sweep cleans one note. Only the columns of its row tell that it is due.
func (m *noteModel) sweep(due string, args ...any) {
	var id string
	err := m.s.db.QueryRow("SELECT id FROM ScopedNote WHERE "+due+" ORDER BY kind,name LIMIT 1", args...).Scan(&id)
	if errors.Is(err, sql.ErrNoRows) {
		return
	}
	n := m.notes[slices.IndexFunc(m.notes, func(n *modelNote) bool { return n.id == id })]
	m.did("sweep %s of %s", n.name, n.owner.id)
	if err = m.write(func(tx *transaction) error {
		h, err := m.history(tx, n)
		if err != nil {
			return err
		}
		return tx.compactNote(h)
	}); err != nil {
		m.Fatal(err)
	}
	n.savedBound, n.savedCount = n.floor(m.w), m.w.countGeneration
}

func (m *noteModel) history(tx *transaction, n *modelNote) (noteHistory, error) {
	head, err := tx.scopedNoteHead(n.owner, n.id, "")
	if err != nil {
		return noteHistory{}, err
	}
	return tx.noteHistory(head, m.w)
}

// write runs one change. One in six first fails at one of its statements, and must say so. Neither that
// nor a refusal may leave anything in any row.
func (m *noteModel) write(f func(*transaction) error) error {
	if m.rnd.IntN(6) == 0 {
		before := tableState(m.T, m.s, noteModelTables)
		m.fault.at, m.fault.count = 1+m.rnd.IntN(19), 0 // no change here has more
		err := m.s.transact(m.Context(), "test_write", f)
		failed := m.fault.count >= m.fault.at
		m.fault.at = 0
		if failed != errors.Is(err, errStorageFault) {
			m.Fatalf("a change hid a storage fault: %v", err)
		}
		if err != nil && tableState(m.T, m.s, noteModelTables) != before {
			m.Fatalf("a change that failed left something behind: %v", err)
		}
		if !failed {
			return err
		}
		m.seen["storage fault"]++
	}
	return m.s.transact(m.Context(), "test_write", f)
}

// refused checks the code and its details, which hold nothing else: no key and no text of a note.
func (m *noteModel) refused(n *modelNote, err error, want string, bound int64) {
	m.Helper()
	m.seen[want]++
	details := noteRefusal(m.T, err, want)
	ok := len(details) == 0
	switch want {
	case "conflict":
		ok = len(details) == 2 && details["note_id"] == n.id && details["head_sequence"] == n.head().sequence
	case "history_expired":
		at, invalid := time.Parse(time.RFC3339, fmt.Sprint(details["earliest"])) // as a client reads it
		ok = len(details) == 1 && invalid == nil && at.UnixMilli() == bound
	}
	if !ok || strings.Contains(err.Error(), "key-") || strings.Contains(err.Error(), "text-") {
		m.Fatalf("%s of %s with bound %d: %v %v", n.name, n.owner.id, bound, err, details)
	}
}

func (m *noteModel) create(n *modelNote) {
	generations := m.generations[n.owner]
	mutation := noteMutation{stream: m.s.stream, name: n.name, generation: generations[len(generations)-1]}
	want := ""
	if n.id != "" {
		want = "conflict"
	} else if len(generations) > 1 && m.rnd.IntN(3) == 0 {
		// It was sent before the last create or delete in this scope, and arrives now.
		want, mutation.generation = "stale_generation", generations[len(generations)-2]
	}
	proposed := modelNote{owner: n.owner, name: n.name, bound: m.w.cutoffMS}
	now, body := proposed.now(m.w), fmt.Sprintf("text-é-%d", len(m.steps))
	m.did("create %s of %s with %s at %d, want %q", n.name, n.owner.id, body, now, want)
	var out noteResult
	err := m.write(func(tx *transaction) (err error) {
		out, err = tx.saveNote(n.owner, mutation, m.w, noteEdit{body: &body, author: noteAuthor{kind: "person", id: "a"}})
		return err
	})
	if want != "" {
		m.refused(n, err, want, 0)
		return
	}
	if err != nil || out.head != (noteHead{out.head.id, 1, now, proposed.bound}) || out.head.id == m.gone || slices.Contains(generations, out.generation) {
		m.Fatalf("created %+v, %v", out, err)
	}
	*n = proposed
	n.id, n.versions = out.head.id, []modelVersion{{1, now, now, math.MaxInt64, body}}
	n.savedBound, n.savedCount = n.bound, m.w.countGeneration
	m.generations[n.owner] = append(generations, out.generation)
}

// edit proposes an update, a correction or a withdrawal. In one of four, the start and the end may also be
// just outside the window, or as far away as a number can be.
func (m *noteModel) edit(n *modelNote) {
	now, head := n.now(m.w), n.head().sequence
	outside := int64(m.rnd.IntN(4) / 3)
	between := func(from, to int64) *int64 {
		if outside == 1 && m.rnd.IntN(8) == 0 {
			return new([]int64{math.MinInt64, math.MaxInt64}[m.rnd.IntN(2)])
		}
		from = min(max(from, n.bound-outside), to)
		return new(from + m.rnd.Int64N(to-from+1))
	}
	e := noteEdit{author: noteAuthor{kind: "person", id: "a"}}
	version := modelVersion{sequence: head + 1, recorded: now, from: now, until: math.MaxInt64}
	kind := "withdrawal"
	if m.rnd.IntN(4) != 0 {
		version.body = fmt.Sprintf("text-é-%d", len(m.steps))
		e.body, kind = &version.body, "correction"
	}
	if m.rnd.IntN(3) != 0 {
		e.fromMS = between(n.bound-outside, now+outside)
		version.from = *e.fromMS
		if m.rnd.IntN(2) == 0 {
			e.untilMS = between(min(version.from, now)+1-outside, now+outside)
			version.until = *e.untilMS
			kind = "finite " + kind
		} else {
			kind = "open " + kind
		}
	}
	mutation := noteMutation{stream: m.s.stream, noteID: n.id, expectedHead: head}
	want, bound := "", n.floor(m.w, version)
	switch {
	case m.rnd.IntN(24) == 0 && m.gone != "":
		want, mutation.noteID = "not_found", m.gone
	case m.rnd.IntN(24) == 0:
		want, mutation.expectedHead = "conflict", head+1
	case m.rnd.IntN(12) == 0 && head > 1:
		want, mutation.expectedHead = "conflict", head-1
	case version.from > now || e.untilMS != nil && (version.until <= version.from || version.until > now):
		want = "bad_request"
	case version.from < bound:
		want = "history_expired"
	}
	m.did("edit %s of %s %+v, want %q", n.name, n.owner.id, version, want)
	var out noteResult
	err := m.write(func(tx *transaction) (err error) {
		out, err = tx.saveNote(n.owner, mutation, m.w, e)
		return err
	})
	if want != "" {
		m.refused(n, err, want, bound)
		return
	}
	m.seen[kind]++
	if err != nil || out != (noteResult{head: noteHead{n.id, version.sequence, now, bound}}) {
		m.Fatalf("saved %+v, %v", out, err)
	}
	n.versions = append(n.versions, version)
	n.savedBound, n.savedCount = bound, m.w.countGeneration
}

func (m *noteModel) remove(n *modelNote) {
	m.did("delete %s of %s", n.name, n.owner.id)
	var generation string
	err := m.write(func(tx *transaction) (err error) {
		mutation := noteMutation{stream: m.s.stream, noteID: n.id, expectedHead: n.head().sequence}
		generation, err = tx.deleteNote(n.owner, mutation, "a", m.w.observedMS)
		return err
	})
	if err != nil || count(m.T, m.s, "SELECT count(*) FROM NoteRevision WHERE note_id=?", n.id) != 0 ||
		count(m.T, m.s, "SELECT count(*) FROM NoteDeletion WHERE note_id=?", n.id) != 1 {
		m.Fatalf("a deleted note left a version, or no record of its deletion: %v", err)
	}
	generations := m.generations[n.owner]
	if slices.Contains(generations, generation) {
		m.Fatal("a create that was sent before this deletion could still bring the note back")
	}
	m.generations[n.owner] = append(generations, generation)
	m.gone = n.id
	*n = modelNote{owner: n.owner, name: n.name}
}

type modelRow struct{ bound, cleanup, count int64 }

// compare checks every pair of times and every row of one note.
func (m *noteModel) compare(tx *transaction, n *modelNote) {
	m.Helper()
	h, err := m.history(tx, n)
	if err != nil {
		m.Fatal(err)
	}
	m.compareTimes(n, h)
	rows, err := tx.rows(`SELECT n.floor_ms,ifnull(n.next_cleanup_ms,?),n.count_generation,
 v.sequence,v.recorded_ms,v.valid_from_ms,ifnull(v.valid_until_ms,?),ifnull(v.body,'')
 FROM ScopedNote n JOIN NoteRevision v ON v.note_id=n.id WHERE n.id=? ORDER BY v.sequence`, int64(math.MaxInt64), int64(math.MaxInt64), n.id)
	if err != nil {
		m.Fatal(err)
	}
	var row modelRow
	var stored []modelVersion
	for rows.Next() {
		var v modelVersion
		rows.Scan(&row.bound, &row.cleanup, &row.count, &v.sequence, &v.recorded, &v.from, &v.until, &v.body)
		stored = append(stored, v)
	}
	if err = errors.Join(rows.Err(), rows.Close()); err != nil {
		m.Fatal(err)
	}
	m.compareRows(n, row, stored)
}

// readRefusal is what a read at (v,r) gets, if anything. A future time comes first.
func readRefusal(v, r, now, bound int64) string {
	switch {
	case max(v, r) > now:
		return "bad_request"
	case min(v, r) < bound:
		return "history_expired"
	}
	return ""
}

func (m *noteModel) compareTimes(n *modelNote, h noteHistory) {
	m.Helper()
	now, head := n.now(m.w), n.head()
	if h.nowMS != now || h.head != (noteHead{n.id, head.sequence, head.recorded, n.bound}) {
		m.Fatalf("%s of %s is %+v at %d, want %+v with bound %d at %d", n.name, n.owner.id, h.head, h.nowMS, head, n.bound, now)
	}
	times := []*int64{nil}
	for ms := n.bound - 1; ms <= now+1; ms++ {
		times = append(times, &ms)
	}
	for _, valid := range times {
		for _, recorded := range times {
			v, r := now, now // the defaults
			if valid != nil {
				v = *valid
			}
			if recorded != nil {
				r = *recorded
			}
			q, err := h.selectAt(valid, recorded)
			if want := readRefusal(v, r, now, n.bound); want != "" {
				m.refused(n, err, want, n.bound)
				continue
			}
			want := n.at(v, r)
			if err != nil || q.validMS != v || q.recordedMS != r || q.found != (want.sequence != 0) || q.revision.Sequence != want.sequence {
				m.Fatalf("%s of %s at (%d,%d): got %+v, %v, want %+v", n.name, n.owner.id, v, r, q, err, want)
			}
			if !q.found {
				m.seen["no fact"]++
			} else if want.body == "" {
				m.seen["withdrawn"]++
			}
		}
	}
}

// compareRows has the text, so equal sequences are equal answers. Until the next write the rows stay as
// the last one left them, even when a stricter policy already hides a part of them.
func (m *noteModel) compareRows(n *modelNote, row modelRow, stored []modelVersion) {
	m.Helper()
	kept := n.kept(n.savedBound)
	// The cleanup is due when the cutoff reaches the oldest time recorded after the bound.
	want := modelRow{n.savedBound, math.MaxInt64, n.savedCount}
	if i := slices.IndexFunc(kept, func(v modelVersion) bool { return v.recorded > n.savedBound }); i >= 0 {
		want.cleanup = kept[i].recorded
	}
	if row != want || !slices.Equal(stored, kept) {
		m.Fatalf("%s of %s has %+v and keeps\n%+v, want %+v and\n%+v", n.name, n.owner.id, row, stored, want, kept)
	}
	if want.cleanup <= m.w.cutoffMS || want.count < m.w.countGeneration {
		m.seen["cleanup behind"]++
	} else if !slices.Equal(kept, n.kept(n.bound)) || len(kept) > m.w.limit+1 {
		m.Fatalf("%s of %s is not due but keeps too much: %+v", n.name, n.owner.id, kept)
	}
	head := n.head()
	for situation, reached := range map[string]bool{
		"clock behind the note":   m.w.observedMS < head.recorded,
		"clock behind the cutoff": m.w.observedMS < m.w.cutoffMS,
		"head pruned":             kept[len(kept)-1] != head,
		"several versions at the bound": 1 < len(slices.DeleteFunc(slices.Clone(n.versions),
			func(v modelVersion) bool { return v.recorded != n.bound })),
	} {
		if reached {
			m.seen[situation]++
		}
	}
}

// compareCallers compares two whole answers: a read at random times, and the list of the note's scope.
func (m *noteModel) compareCallers(tx *transaction, n *modelNote) {
	m.Helper()
	now := n.now(m.w)
	pick := func() (int64, string) {
		if m.rnd.IntN(4) == 0 {
			return now, "" // the default
		}
		at := n.bound - 1 + m.rnd.Int64N(now-n.bound+3)
		return at, noteTime(at)
	}
	var r NoteRequest
	var v, known int64
	v, r.ValidAt = pick()
	known, r.RecordedAt = pick()
	r.NoteID = n.id
	if m.rnd.IntN(2) == 0 {
		r.NoteID, r.Task, r.Name = "", n.name, n.name // each scope reads its own field
	}
	got, err := tx.readNote(n.owner, m.w, true, r)
	if refusal := readRefusal(v, known, now, n.bound); refusal != "" {
		m.refused(n, err, refusal, n.bound)
	} else if want := m.view(n, v, known, true); err != nil || !reflect.DeepEqual(got, want) {
		m.Fatalf("read at (%d,%d): %v, %v, want %v", v, known, got, err, want)
	}
	items, field := []map[string]any{}, "handoffs"
	for _, other := range m.notes {
		if other.owner == n.owner && other.id != "" {
			items = append(items, m.view(other, other.now(m.w), other.now(m.w), false))
		}
	}
	if n.owner.preferences {
		field = "preferences"
	}
	want := map[string]any{"stream": m.s.stream, "can_record": true, "creation_generation": "next", field: items}
	if page, err := tx.listNotes(n.owner, m.w, true, "next", ""); err != nil || !reflect.DeepEqual(page, want) {
		m.Fatalf("list: %v, %v, want %v", page, err, want)
	}
}

// view is the answer at (v,r). A read has the times and the text, and a list only the size.
func (m *noteModel) view(n *modelNote, v, r int64, read bool) map[string]any {
	data := map[string]any{"task": n.name}
	if n.owner.preferences {
		data = map[string]any{"name": n.name}
	}
	view := map[string]any{"note_id": n.id, "head_sequence": n.head().sequence, "state": "no_fact", "untrusted_data": data}
	if read {
		view["stream"], view["can_record"] = m.s.stream, true
		view["earliest"], view["latest"] = noteTime(n.bound), noteTime(n.now(m.w))
		view["valid_at"], view["recorded_at"] = noteTime(v), noteTime(r)
	}
	version := n.at(v, r)
	if version.sequence == 0 {
		return view
	}
	shown := map[string]any{"sequence": version.sequence, "valid_from": noteTime(version.from),
		"recorded_at": noteTime(version.recorded), "author": map[string]any{"kind": "person", "account_id": "a"}}
	if version.until != math.MaxInt64 {
		shown["valid_until"] = noteTime(version.until)
	}
	view["version"], view["state"], data["author_name"] = shown, "fact", ""
	switch {
	case version.body == "":
		view["state"] = "withdrawn"
	case read:
		data["text"] = version.body
	default:
		view["bytes"] = int64(len(version.body))
	}
	return view
}

// A request that breaks every rule gets one refusal at a time, and each repair shows the next one. A
// closed scope comes first, so it tells nothing about its notes.
func TestNoteRefusalOrder(t *testing.T) {
	s, _ := mutationFixture(t)
	o, w := noteOwner{id: "r"}, noteWindow{observedMS: 10, cutoffMS: 5, limit: 100}
	m, e := noteMutation{stream: s.stream}, noteEdit{body: new("text"), author: noteAuthor{kind: "person", id: "a"}}
	last := noteResult{generation: currentNoteGeneration(t, s, o)}
	if err := s.transact(t.Context(), "test_write", func(tx *transaction) (err error) {
		for i := range 64 {
			m.name, m.generation = fmt.Sprintf("name-%d", i), last.generation
			if last, err = tx.saveNote(o, m, w, e); err != nil {
				return err
			}
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	save := func(tx *transaction) error {
		_, err := tx.saveNote(o, m, w, e)
		return err
	}
	remove := func(tx *transaction) error {
		_, err := tx.deleteNote(o, m, "a", 20)
		return err
	}
	refuse := func(f func(*transaction) error, code string) map[string]any {
		t.Helper()
		before := tableState(t, s, noteModelTables)
		details := noteRefusal(t, s.transact(t.Context(), "test_write", f), code)
		if tableState(t, s, noteModelTables) != before {
			t.Fatalf("%s changed a row", code)
		}
		return details
	}
	pending := func(state string) {
		retentionWrite(t, s, "UPDATE RepositoryNoteScope SET pending=? WHERE repository_id='r'", state)
	}
	long := strings.Repeat("x", 4097)

	m, e.body = noteMutation{stream: "old", name: "name-0", generation: "old"}, &long
	pending("purge")
	refuse(save, "scope_closed")
	pending("")
	refuse(save, "stale_stream")
	m.stream = s.stream
	refuse(save, "conflict")
	m.name = "name-64"
	refuse(save, "stale_generation")
	m.generation = last.generation
	if refuse(save, "too_large")["limit"] != "note_text_limit" {
		t.Fatal("a full scope hides a text that is too long")
	}
	e.body = new("text")
	if refuse(save, "too_large")["limit"] != "note_count_limit" {
		t.Fatal("the scope is not full")
	}

	m, e.body = noteMutation{stream: "old", noteID: "nt_unknown", expectedHead: 2}, &long
	e.fromMS, e.untilMS = new(int64(4)), new(int64(11)) // before F, and after now
	pending("retire")
	refuse(save, "scope_closed")
	pending("")
	refuse(save, "stale_stream")
	m.stream = s.stream
	refuse(save, "not_found")
	m.noteID = last.head.id
	refuse(save, "conflict")
	m.expectedHead = 1
	refuse(save, "too_large")
	e.body = new("text")
	refuse(save, "bad_request")
	e.untilMS = nil
	refuse(save, "history_expired")

	m = noteMutation{stream: "old", noteID: "nt_unknown", expectedHead: 2}
	pending("purge")
	refuse(remove, "scope_closed")
	pending("")
	refuse(remove, "stale_stream")
	m.stream = s.stream
	refuse(remove, "not_found")
	m.noteID = last.head.id
	refuse(remove, "conflict")
	m.expectedHead = 1
	if err := s.transact(t.Context(), "test_write", remove); err != nil {
		t.Fatal(err)
	}
}

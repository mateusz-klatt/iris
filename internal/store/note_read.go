package store

import (
	"math"
	"regexp"
	"strconv"
	"time"

	"github.com/mateusz-klatt/iris/internal/notehistory"
)

// time.Parse alone also accepts a comma, a single-digit hour and sub-millisecond precision.
var noteTimePattern = regexp.MustCompile(`^[0-9]{4}-[0-9]{2}-[0-9]{2}T[0-9]{2}:[0-9]{2}:[0-9]{2}(\.[0-9]{1,3})?(Z|\+00:00)$`)

func parseNoteTime(raw string) (*int64, error) {
	if raw == "" {
		return nil, nil
	}
	at, err := time.Parse(time.RFC3339, raw)
	if err != nil || !noteTimePattern.MatchString(raw) {
		return nil, fail("bad_request", "invalid UTC note time")
	}
	return new(at.UnixMilli()), nil
}

type namedNote struct {
	noteHead
	name string
}

func (o noteOwner) selectNotesSQL() string {
	const columns = "SELECT id,name,head_sequence,last_recorded_ms,floor_ms FROM ScopedNote WHERE "
	if o.preferences {
		return columns + "account_id=? AND kind='preference'"
	}
	return columns + "repository_id=? AND kind='handoff'"
}

func (t *transaction) namedNote(o noteOwner, noteID, name string) (namedNote, error) {
	selector, value := " AND id=?", noteID
	if name != "" {
		selector, value = " AND name=?", name
	}
	var n namedNote
	err := t.row(o.selectNotesSQL()+selector, o.id, value).Scan(&n.id, &n.name, &n.sequence, &n.recordedMS, &n.floorMS)
	return n, err
}

// The caller has checked the owner, rights and clock in this read snapshot.
// The last visible opaque ID marks a position. Resolve it again inside this
// scope, so the cursor carries no task text and survives a generation change.
func (t *transaction) listNotes(o noteOwner, w noteWindow, canRecord bool, generation, before string) (map[string]any, error) {
	var after string
	if before != "" {
		anchor, err := t.namedNote(o, before, "")
		if err != nil {
			return nil, absent(err, "bad_request", "invalid note cursor")
		}
		after = anchor.name
	}
	const pageSize = 16
	rows, err := t.rows(o.selectNotesSQL()+" AND name>? ORDER BY name LIMIT ?", o.id, after, pageSize+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var page []namedNote
	for rows.Next() {
		var n namedNote
		rows.Scan(&n.id, &n.name, &n.sequence, &n.recordedMS, &n.floorMS)
		page = append(page, n)
	}
	if err := rows.Err(); err != nil {
		return nil, err
	}

	out := map[string]any{"stream": t.s.stream, "can_record": canRecord}
	if canRecord {
		out["creation_generation"] = generation
	}
	if len(page) > pageSize {
		page = page[:pageSize]
		out["next"] = page[pageSize-1].id
	}
	items := make([]map[string]any, 0, len(page))
	for _, n := range page {
		item, err := t.noteItem(o, n, w, nil, nil, false)
		if err != nil {
			return nil, err
		}
		items = append(items, item)
	}
	if o.preferences {
		out["preferences"] = items
	} else {
		out["handoffs"] = items
	}
	return out, nil
}

func (t *transaction) readNote(o noteOwner, w noteWindow, canRecord bool, r NoteRequest) (map[string]any, error) {
	valid, err := parseNoteTime(r.ValidAt)
	if err != nil {
		return nil, err
	}
	recorded, err := parseNoteTime(r.RecordedAt)
	if err != nil {
		return nil, err
	}
	name := r.Task
	if o.preferences {
		name = r.Name
	}
	n, err := t.namedNote(o, r.NoteID, name)
	if err != nil {
		return nil, missing(err, "note not found")
	}
	out, err := t.noteItem(o, n, w, valid, recorded, true)
	if err != nil {
		return nil, err
	}
	out["stream"], out["can_record"] = t.s.stream, canRecord
	return out, nil
}

// The selected revision can be older than the durable head. Use the same
// selection for the list summary and for a read of the text.
func (t *transaction) noteItem(o noteOwner, n namedNote, w noteWindow, valid, recorded *int64, withText bool) (map[string]any, error) {
	h, err := t.noteHistory(n.noteHead, w)
	if err != nil {
		return nil, err
	}
	q, err := h.selectAt(valid, recorded)
	if err != nil {
		return nil, err
	}
	field := "task"
	if o.preferences {
		field = "name"
	}
	data := map[string]any{field: n.name}
	out := map[string]any{"note_id": n.id, "head_sequence": n.sequence, "untrusted_data": data}
	if withText {
		out["earliest"], out["latest"] = noteTime(h.head.floorMS), noteTime(h.nowMS)
		out["valid_at"], out["recorded_at"] = noteTime(q.validMS), noteTime(q.recordedMS)
	}
	if !q.found {
		out["state"] = "no_fact"
		return out, nil
	}
	version, state, size, err := t.noteVersion(n.id, q.revision, withText, data)
	if err != nil {
		return nil, err
	}
	out["version"], out["state"] = version, state
	if size != nil && !withText {
		out["bytes"] = *size
	}
	return out, nil
}

// noteVersion describes one revision. Everything that its author wrote or chose goes into data, and
// the text only if the caller wants it. The size of a withdrawal is nil.
func (t *transaction) noteVersion(noteID string, r notehistory.Revision, withText bool, data map[string]any) (version map[string]any, state string, size *int64, err error) {
	// Select only public author IDs. A list retrieves the byte length without
	// bringing the body into Go. A NULL length denotes a withdrawal.
	var kind, authorID, display, client, connector, source, text string
	err = t.row(`SELECT author_kind,CASE WHEN author_kind='agent' THEN agent_id ELSE author_id END,
 author_display,coalesce(client,''),coalesce(connector_name,''),coalesce(source_commit,''),
 length(CAST(body AS BLOB)),CASE WHEN ? THEN coalesce(body,'') ELSE '' END
 FROM NoteRevision WHERE note_id=? AND sequence=?`, withText, noteID, r.Sequence).
		Scan(&kind, &authorID, &display, &client, &connector, &source, &size, &text)
	if err != nil {
		return nil, "", nil, err
	}
	author := map[string]any{"kind": kind}
	if kind == "agent" {
		author["agent_id"], data["client"] = authorID, client
	} else {
		author["account_id"] = authorID
		if kind == "assistant" {
			data["connector"] = connector
		}
	}
	data["author_name"] = display
	if source != "" {
		data["source_commit"] = source
	}
	version = map[string]any{
		"sequence": r.Sequence, "valid_from": noteTime(r.ValidFromMS),
		"recorded_at": noteTime(r.RecordedMS), "author": author,
	}
	if r.ValidUntilMS != nil {
		version["valid_until"] = noteTime(*r.ValidUntilMS)
	}
	if size == nil {
		return version, "withdrawn", nil, nil
	}
	if withText {
		data["text"] = text
	}
	return version, "fact", size, nil
}

// noteVersions is one page of the versions that the hub answers for, newest first and with their
// texts. One that only waits for its cleanup is not among them.
//
// The cursor is the sequence of the last version shown. So a page goes on at its place also when that
// version has gone meanwhile.
func (t *transaction) noteVersions(o noteOwner, w noteWindow, noteID, cursor string) (map[string]any, error) {
	before := int64(math.MaxInt64)
	if cursor != "" {
		var err error
		if before, err = strconv.ParseInt(cursor, 10, 64); err != nil {
			return nil, fail("bad_request", "invalid note cursor")
		}
	}
	head, err := t.scopedNoteHead(o, noteID, "")
	if err != nil {
		return nil, missing(err, "note not found")
	}
	h, err := t.noteHistory(head, w)
	if err != nil {
		return nil, err
	}
	out := map[string]any{"stream": t.s.stream, "note_id": head.id, "head_sequence": head.sequence,
		"earliest": noteTime(h.head.floorMS), "latest": noteTime(h.nowMS)}
	const pageSize = 20
	versions := make([]map[string]any, 0, pageSize)
	for _, r := range notehistory.Retain(h.revisions, h.head.floorMS) {
		if r.Sequence >= before {
			continue
		}
		if len(versions) == pageSize {
			out["next"] = strconv.FormatInt(before, 10)
			break
		}
		data := map[string]any{}
		version, state, _, err := t.noteVersion(head.id, r, true, data)
		if err != nil {
			return nil, err
		}
		version["state"], version["untrusted_data"] = state, data
		versions, before = append(versions, version), r.Sequence
	}
	out["versions"] = versions
	return out, nil
}

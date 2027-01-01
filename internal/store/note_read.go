package store

import (
	"regexp"
	"time"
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

	// Select only public author IDs. A list retrieves the byte length without
	// bringing the body into Go. A NULL length denotes a withdrawal.
	var kind, authorID, display, client, connector, source, text string
	var size *int64
	r := q.revision
	err = t.row(`SELECT author_kind,CASE WHEN author_kind='agent' THEN agent_id ELSE author_id END,
 author_display,coalesce(client,''),coalesce(connector_name,''),coalesce(source_commit,''),
 length(CAST(body AS BLOB)),CASE WHEN ? THEN coalesce(body,'') ELSE '' END
 FROM NoteRevision WHERE note_id=? AND sequence=?`, withText, n.id, r.Sequence).
		Scan(&kind, &authorID, &display, &client, &connector, &source, &size, &text)
	if err != nil {
		return nil, err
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
	version := map[string]any{
		"sequence": r.Sequence, "valid_from": noteTime(r.ValidFromMS),
		"recorded_at": noteTime(r.RecordedMS), "author": author,
	}
	if r.ValidUntilMS != nil {
		version["valid_until"] = noteTime(*r.ValidUntilMS)
	}
	out["version"] = version
	if size == nil {
		out["state"] = "withdrawn"
	} else {
		out["state"] = "fact"
		if withText {
			data["text"] = text
		} else {
			out["bytes"] = *size
		}
	}
	return out, nil
}

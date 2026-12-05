package store

import (
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"time"
)

const consoleMessageSnippetLimit = 512

// consoleMessageSearch projects visible matching envelopes without changing
// delivery state. The continuation records a position in the authorized view.
func (t *transaction) consoleMessageSearch(r Request) (map[string]any, error) {
	results := []map[string]any{}
	match := literalMatch(r.Q)
	if match == "" && r.Before == "" {
		return map[string]any{"results": results}, nil
	}
	if err := t.validateConsoleThreadParticipant(r.Agent); err != nil {
		return nil, err
	}

	rawScope, _ := json.Marshal([]string{"console-message-search", t.console.ID, r.RepositoryID, r.Agent, r.Q})
	cursor := historyCursor{Version: 1, Scope: sha256.Sum256(rawScope)}
	if r.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		var decoded historyCursor
		if err != nil || json.Unmarshal(raw, &decoded) != nil || decoded.Version != cursor.Version || decoded.Scope != cursor.Scope || decoded.ID == "" {
			return nil, fail("bad_request", "invalid message search cursor or changed scope")
		}
		cursor = decoded
	}

	visible, visibleArgs := t.visibleIn("m", r.RepositoryID)
	q := `SELECT m.id,m.thread_id,m.subject,snippet(MessageSearch,-1,'','','…',16),m.created_ms
 FROM MessageSearch JOIN Message m ON m.rowid=MessageSearch.rowid
 WHERE MessageSearch MATCH ? AND ` + visible
	args := append([]any{match}, visibleArgs...)
	if r.Agent != "" {
		participant, participantArgs := t.consoleThreadParticipant(r.RepositoryID, r.Agent)
		q += " AND " + participant
		args = append(args, participantArgs...)
	}
	if r.Before != "" {
		q += " AND (m.created_ms<? OR (m.created_ms=? AND m.id<?))"
		args = append(args, cursor.At, cursor.At, cursor.ID)
	}
	limit := boundedLimit(r.Limit, 50, 100)
	q += " ORDER BY m.created_ms DESC,m.id DESC LIMIT ?"
	rows, err := t.rows(q, append(args, limit+1)...)
	if err != nil {
		return nil, matchError(err)
	}
	defer func() { _ = rows.Close() }()

	page := map[string]any{}
	for rows.Next() {
		if len(results) == limit {
			raw, _ := json.Marshal(cursor)
			page["next"] = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		var message, thread, subject, snippet string
		var created int64
		rows.Scan(&message, &thread, &subject, &snippet, &created)
		if len(snippet) > consoleMessageSnippetLimit {
			const ellipsis = "…"
			snippet = snippet[:runeStart(snippet, consoleMessageSnippetLimit-len(ellipsis))] + ellipsis
		}
		results = append(results, map[string]any{
			"message_id": message,
			"thread_id":  thread,
			"subject":    subject,
			"snippet":    snippet,
			"created_at": time.UnixMilli(created).UTC().Format(time.RFC3339Nano),
		})
		cursor.At, cursor.ID = created, message
	}
	if err := rows.Err(); err != nil {
		return nil, matchError(err)
	}
	page["results"] = results
	return page, nil
}

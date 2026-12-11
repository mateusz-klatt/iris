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

	// Only an account that sees all mail may use the shared index; anyone else's search
	// reads the mail it may see and tests it here (see textSearch).
	visible, visibleArgs := t.visibleIn("m", r.RepositoryID)
	indexed := t.seesAllMail()
	text, from, where, args := "m.body", "Message m", visible, visibleArgs
	var search textSearch
	if indexed {
		text, from, where = "snippet(MessageSearch,-1,'','','…',16)", "MessageSearch JOIN Message m ON m.rowid=MessageSearch.rowid", "MessageSearch MATCH ? AND "+visible
		args = append([]any{match}, visibleArgs...)
	} else {
		var err error
		if search, err = newTextSearch(r.Q); err != nil {
			return nil, err
		}
		rows, rowArgs := t.visibleRows("m")
		where += " AND " + rows
		args = append(args, rowArgs...)
	}
	q := `SELECT m.id,m.thread_id,m.subject,` + text + `,m.created_ms,` + mailAgentLabel + `,
 COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')
 FROM ` + from + ` JOIN Execution e ON e.id=m.sender_execution_id JOIN Agent a ON a.id=e.agent_id
 WHERE ` + where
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
	q += " ORDER BY m.created_ms DESC,m.id DESC"
	if indexed {
		q += " LIMIT ?"
		args = append(args, limit+1)
	}
	rows, err := t.rows(q, args...)
	if err != nil {
		return nil, matchError(err)
	}
	defer func() { _ = rows.Close() }()

	page := map[string]any{}
	byID := map[string]map[string]any{}
	for rows.Next() {
		var message, thread, subject, snippet, sender, accountID, username, displayName, correspondence, connector string
		var created int64
		rows.Scan(&message, &thread, &subject, &snippet, &created, &sender, &accountID, &username, &displayName, &correspondence, &connector)
		if !indexed {
			if !search.matches(subject, snippet) {
				continue
			}
			snippet = search.snippet(subject, snippet)
		}
		if len(results) == limit {
			raw, _ := json.Marshal(cursor)
			page["next"] = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		if len(snippet) > consoleMessageSnippetLimit {
			const ellipsis = "…"
			snippet = snippet[:runeStart(snippet, consoleMessageSnippetLimit-len(ellipsis))] + ellipsis
		}
		hit := map[string]any{
			"message_id": message,
			"thread_id":  thread,
			"subject":    subject,
			"snippet":    snippet,
			"sender":     sender,
			"created_at": time.UnixMilli(created).UTC().Format(time.RFC3339Nano),
		}
		messageAttribution(accountID, username, displayName, correspondence, connector, hit)
		results = append(results, hit)
		byID[message] = hit
		cursor.At, cursor.ID = created, message
	}
	if err := rows.Err(); err != nil {
		return nil, matchError(err)
	}
	_ = rows.Close() // a full page leaves a row unread
	page["results"] = results
	return page, t.markPeople(byID)
}

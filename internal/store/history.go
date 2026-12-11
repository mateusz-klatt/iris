package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"time"
)

// Agent visibility is deliberately narrower than the operator's repository view.
// A visible message never grants access to the rest of its thread (ADR 011).
const agentMessage = `(x.agent_id=? OR EXISTS (SELECT 1 FROM Delivery d WHERE d.message_id=m.id AND d.recipient_agent_id=?))`
const historyFrom = ` FROM Message m JOIN Execution x ON x.id=m.sender_execution_id JOIN Agent a ON a.id=x.agent_id LEFT JOIN Repository r ON r.id=m.repository_id WHERE ` + agentMessage

type historyCursor struct {
	Version int
	Scope   [32]byte
	ID      string
	At      int64
}

func (t *transaction) agentHistory(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, 0)
	if err != nil {
		return nil, err
	}
	// Bind the cursor to the view without copying an arbitrarily long search into it.
	rawScope, _ := json.Marshal([]string{e.AgentID, r.Q, r.Key})
	scope := sha256.Sum256(rawScope)
	cursor := historyCursor{Version: 1, Scope: scope}
	if r.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		var decoded historyCursor
		if err != nil || json.Unmarshal(raw, &decoded) != nil || decoded.Version != 1 || decoded.Scope != scope || decoded.ID == "" {
			return nil, fail("bad_request", "invalid history cursor or changed scope")
		}
		cursor = decoded
	}
	if r.Key != "" {
		var exists bool
		if err := t.row(`SELECT EXISTS(SELECT 1`+historyFrom+` AND m.thread_id=?)`, e.AgentID, e.AgentID, r.Key).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, fail("not_found", "unknown thread")
		}
	}
	q := `SELECT m.id,m.thread_id,` + mailAgentLabel + `,m.subject,m.body,m.created_ms,m.repository_id,COALESCE(r.name,''),x.agent_id=?,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')` + historyFrom
	args := []any{e.AgentID, e.AgentID, e.AgentID}
	if r.Key != "" {
		q += ` AND m.thread_id=?`
		args = append(args, r.Key)
	}
	// A search reads only the agent's own mail and tests it here, so that mail the agent
	// may not see costs it nothing (see textSearch).
	searching := literalMatch(r.Q) != ""
	var search textSearch
	if searching {
		if search, err = newTextSearch(r.Q); err != nil {
			return nil, err
		}
		q += ` AND m.rowid IN (SELECT ms.rowid FROM Execution xs JOIN Message ms ON ms.sender_execution_id=xs.id WHERE xs.agent_id=? UNION ALL SELECT ms.rowid FROM Delivery ds JOIN Message ms ON ms.id=ds.message_id WHERE ds.recipient_agent_id=?)`
		args = append(args, e.AgentID, e.AgentID)
	}
	if r.Before != "" {
		q += ` AND (m.created_ms<? OR (m.created_ms=? AND m.id<?))`
		args = append(args, cursor.At, cursor.At, cursor.ID)
	}
	limit := boundedLimit(r.Limit, 20, 100)
	q += ` ORDER BY m.created_ms DESC,m.id DESC`
	if !searching {
		q += ` LIMIT ?`
		args = append(args, limit+1)
	}
	rows, err := t.rows(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	items := []map[string]any{}
	size := len(`{"messages":[],"next":""}`)
	next := ""
	for rows.Next() {
		var id, thread, sender, subject, body, repo, repoName, account, username, display, correspondence, connector string
		var created int64
		var sent bool
		rows.Scan(&id, &thread, &sender, &subject, &body, &created, &repo, &repoName, &sent, &account, &username, &display, &correspondence, &connector)
		if searching && !search.matches(subject, body) {
			continue
		}
		item := map[string]any{"message_id": id, "thread_id": thread, "sender": sender, "subject": subject, "body": body, "created_at": time.UnixMilli(created).UTC().Format(time.RFC3339Nano), "from_repository_id": repo, "from_repository": repoName, "cross_repository": repo != e.Repo, "sent": sent}
		messageAttribution(account, username, display, correspondence, connector, item)
		if sender == "human" {
			item["reply_address"] = "human:" + repo
		}
		raw, _ := json.Marshal(item)
		candidate := cursor
		candidate.At, candidate.ID = created, id
		cursorRaw, _ := json.Marshal(candidate)
		if len(items) == limit || (len(items) > 0 && size+len(raw)+1+base64.RawURLEncoding.EncodedLen(len(cursorRaw)) > inboxBudget) {
			raw, _ = json.Marshal(cursor)
			next = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		size += len(raw) + 1
		items = append(items, item)
		cursor = candidate
	}
	return map[string]any{"messages": items, "next": next}, rows.Err()
}

func (t *transaction) readMessageBody(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, 0)
	if err != nil {
		return nil, err
	}
	var sender, body, repo, account, username, display, correspondence, connector string
	err = t.row(`SELECT `+mailAgentLabel+`,m.body,m.repository_id,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')`+historyFrom+` AND m.id=?`, e.AgentID, e.AgentID, r.Key).Scan(&sender, &body, &repo, &account, &username, &display, &correspondence, &connector)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("not_found", "unknown message")
	}
	if err != nil {
		return nil, err
	}
	return attributedBody(r, "message_id", sender, body, repo, account, username, display, correspondence, connector)
}

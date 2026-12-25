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

// agentMail is the FROM and WHERE of the messages that e's agent may read through this token.
func (t *transaction) agentMail(e execution) (string, []any) {
	visible, args := t.scope.sql("m.repository_id", false)
	return historyFrom + " AND " + visible, append([]any{e.AgentID, e.AgentID}, args...)
}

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
	from, args := t.agentMail(e)
	if r.Key != "" {
		from, args = from+` AND m.thread_id=?`, append(args, r.Key)
		var exists bool
		if err := t.row(`SELECT EXISTS(SELECT 1`+from+`)`, args...).Scan(&exists); err != nil {
			return nil, err
		}
		if !exists {
			return nil, fail("not_found", "unknown thread")
		}
	}
	q := `SELECT m.id,m.thread_id,` + mailAgentLabel + `,m.subject,m.body,m.created_ms,m.repository_id,COALESCE(r.name,''),x.agent_id=?,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')` + from
	args = append([]any{e.AgentID}, args...)
	if match := literalMatch(r.Q); match != "" {
		q += ` AND m.rowid IN (SELECT rowid FROM MessageSearch WHERE MessageSearch MATCH ?)`
		args = append(args, match)
	}
	if r.Before != "" {
		q += ` AND (m.created_ms<? OR (m.created_ms=? AND m.id<?))`
		args = append(args, cursor.At, cursor.At, cursor.ID)
	}
	limit := boundedLimit(r.Limit, 20, 100)
	q += ` ORDER BY m.created_ms DESC,m.id DESC LIMIT ?`
	rows, err := t.rows(q, append(args, limit+1)...)
	if err != nil {
		return nil, matchError(err)
	}
	defer func() { _ = rows.Close() }()
	type historyEntry struct {
		item map[string]any
		at   int64
		id   string
	}
	var candidates []historyEntry
	byID := map[string]map[string]any{}
	for rows.Next() {
		var id, thread, sender, subject, body, repo, repoName, account, username, display, correspondence, connector string
		var created int64
		var sent bool
		rows.Scan(&id, &thread, &sender, &subject, &body, &created, &repo, &repoName, &sent, &account, &username, &display, &correspondence, &connector)
		item := map[string]any{"message_id": id, "thread_id": thread, "sender": sender, "subject": subject, "body": body, "created_at": time.UnixMilli(created).UTC().Format(time.RFC3339Nano), "from_repository_id": repo, "from_repository": repoName, "cross_repository": repo != e.Repo, "sent": sent}
		messageAttribution(account, username, display, correspondence, connector, item)
		if sender == "human" {
			item["reply_address"] = "human:" + repo
		}
		candidates = append(candidates, historyEntry{item: item, at: created, id: id})
		byID[id] = item
	}
	err = matchError(rows.Err())
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if err = t.markVotes(byID); err != nil {
		return nil, err
	}
	items := []map[string]any{}
	size := len(`{"messages":[],"next":""}`)
	next := ""
	for _, c := range candidates {
		raw, _ := json.Marshal(c.item)
		candidate := cursor
		candidate.At, candidate.ID = c.at, c.id
		cursorRaw, _ := json.Marshal(candidate)
		if len(items) == limit || (len(items) > 0 && size+len(raw)+1+base64.RawURLEncoding.EncodedLen(len(cursorRaw)) > inboxBudget) {
			raw, _ = json.Marshal(cursor)
			next = base64.RawURLEncoding.EncodeToString(raw)
			break
		}
		size += len(raw) + 1
		items = append(items, c.item)
		cursor = candidate
	}
	return map[string]any{"messages": items, "next": next}, nil
}

func (t *transaction) readMessageBody(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, 0)
	if err != nil {
		return nil, err
	}
	from, args := t.agentMail(e)
	var sender, body, repo, account, username, display, correspondence, connector string
	err = t.row(`SELECT `+mailAgentLabel+`,m.body,m.repository_id,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')`+from+` AND m.id=?`, append(args, r.Key)...).Scan(&sender, &body, &repo, &account, &username, &display, &correspondence, &connector)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, fail("not_found", "unknown message")
	}
	if err != nil {
		return nil, err
	}
	out, err := attributedBody(r, "message_id", sender, body, repo, account, username, display, correspondence, connector)
	if err != nil {
		return nil, err
	}
	return out, t.markVotes(map[string]map[string]any{r.Key: out})
}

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
// Reaching Message through Execution(agent_id) -> Message(sender_execution_id) and
// Delivery(recipient_agent_id) -> Message(id) reads only pages of the agent's own mail,
// never scanning hidden messages or the shared MessageSearch index (ADR 048).
const agentMessageIDs = `SELECT ms.id FROM Execution xs JOIN Message ms ON ms.sender_execution_id=xs.id WHERE xs.agent_id=? UNION SELECT d.message_id FROM Delivery d WHERE d.recipient_agent_id=?`
const historyFrom = ` FROM Message m JOIN Execution x ON x.id=m.sender_execution_id JOIN Agent a ON a.id=x.agent_id LEFT JOIN Repository r ON r.id=m.repository_id WHERE m.id IN (` + agentMessageIDs + `)`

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

type historyEntry struct {
	item    map[string]any
	at      int64
	id      string
	subject string
	body    string
}

func parseHistoryCursor(agentID string, r Request) (historyCursor, error) {
	// Bind the cursor to the view without copying an arbitrarily long search into it.
	rawScope, _ := json.Marshal([]string{agentID, r.Q, r.Key})
	scope := sha256.Sum256(rawScope)
	cursor := historyCursor{Version: 1, Scope: scope}
	if r.Before != "" {
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		var decoded historyCursor
		if err != nil || json.Unmarshal(raw, &decoded) != nil || decoded.Version != 1 || decoded.Scope != scope || decoded.ID == "" {
			return historyCursor{}, fail("bad_request", "invalid history cursor or changed scope")
		}
		cursor = decoded
	}
	return cursor, nil
}

func (t *transaction) readAgentHistory(e execution, r Request, cursor historyCursor, match string, mem *sql.DB) (map[string]any, error) {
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
	if r.Before != "" {
		q += ` AND (m.created_ms<? OR (m.created_ms=? AND m.id<?))`
		args = append(args, cursor.At, cursor.At, cursor.ID)
	}
	limit := boundedLimit(r.Limit, 20, 100)
	maxMsgs, maxBytes := limit, 0
	if match != "" {
		maxMsgs, maxBytes = t.s.agentSearchBatchMessages, t.s.agentSearchBatchBytes
	}
	q += ` ORDER BY m.created_ms DESC,m.id DESC LIMIT ?`
	rows, err := t.rows(q, append(args, maxMsgs+1)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var candidates []historyEntry
	batchBytes := 0
	stoppedAtScanLimit := false
	for rows.Next() {
		var id, thread, sender, subject, body, repo, repoName, account, username, display, correspondence, connector string
		var created int64
		var sent bool
		rows.Scan(&id, &thread, &sender, &subject, &body, &created, &repo, &repoName, &sent, &account, &username, &display, &correspondence, &connector)
		msgBytes := len(subject) + len(body)
		if len(candidates) > 0 && (len(candidates) >= maxMsgs || (maxBytes > 0 && batchBytes+msgBytes > maxBytes)) {
			stoppedAtScanLimit = true
			break
		}
		batchBytes += msgBytes
		item := map[string]any{"message_id": id, "thread_id": thread, "sender": sender, "subject": subject, "body": body, "created_at": time.UnixMilli(created).UTC().Format(time.RFC3339Nano), "from_repository_id": repo, "from_repository": repoName, "cross_repository": repo != e.Repo, "sent": sent}
		messageAttribution(account, username, display, correspondence, connector, item)
		if sender == "human" {
			item["reply_address"] = "human:" + repo
		}
		candidates = append(candidates, historyEntry{item: item, at: created, id: id, subject: subject, body: body})
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	matched := candidates
	if match != "" && len(candidates) > 0 {
		hits, err := indexAndMatchSearchBatch(t.ctx, mem, match, candidates)
		if err != nil {
			return nil, err
		}
		matched = make([]historyEntry, 0, len(hits))
		for i, c := range candidates {
			if hits[i+1] {
				matched = append(matched, c)
			}
		}
	}
	byID := make(map[string]map[string]any, len(matched))
	for _, c := range matched {
		byID[c.id] = c.item
	}
	if err = t.markVotes(byID); err != nil {
		return nil, err
	}
	items := []map[string]any{}
	size := len(`{"messages":[],"next":""}`)
	next := ""
	pageOverflowed := false
	for _, c := range matched {
		raw, _ := json.Marshal(c.item)
		candidate := cursor
		candidate.At, candidate.ID = c.at, c.id
		cursorRaw, _ := json.Marshal(candidate)
		if len(items) == limit || (len(items) > 0 && size+len(raw)+1+base64.RawURLEncoding.EncodedLen(len(cursorRaw)) > inboxBudget) {
			raw, _ = json.Marshal(cursor)
			next = base64.RawURLEncoding.EncodeToString(raw)
			pageOverflowed = true
			break
		}
		size += len(raw) + 1
		items = append(items, c.item)
		cursor = candidate
	}
	if !pageOverflowed && stoppedAtScanLimit {
		last := candidates[len(candidates)-1]
		scanCursor := cursor
		scanCursor.At, scanCursor.ID = last.at, last.id
		raw, _ := json.Marshal(scanCursor)
		next = base64.RawURLEncoding.EncodeToString(raw)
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

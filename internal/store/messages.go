package store

import (
	"database/sql"
	"encoding/json"
	"errors"
	"time"
	"unicode/utf8"

	"github.com/mateusz-klatt/iris/internal/budget"
)

// inboxBudget bounds an inbox page's encoded size. A client reads at most 1 MiB of a response,
// and a page of 100 maximal bodies of characters JSON escapes six-fold would be about 10 MiB.
// The largest single delivery is about 100 KiB, so a page always has room for at least one.
const inboxBudget = 512 << 10

// mailAgentLabel projects the historical name from an Agent joined as a.
// Address resolution always uses the stored name or id of a current mailbox.
const mailAgentLabel = `CASE WHEN a.client='human' THEN 'human' WHEN a.retired_ms IS NOT NULL THEN a.name||' (retired)' ELSE a.name END`

// mailAddress is the ID of an Agent joined as a, if mail can go to that ID. A person's mailbox and a
// retired one have none.
const mailAddress = `CASE WHEN a.client='human' OR a.retired_ms IS NOT NULL THEN '' ELSE a.id END`

// duplicateOfLabel names the recipient that has the copy which stays, from its Agent joined as r,
// for a copy that a handover settled (D6). It is empty for every other delivery. Mail is handed over
// only between the mailboxes of one client process, so it never names a person.
const duplicateOfLabel = `CASE WHEN r.id=a.id THEN '' WHEN r.retired_ms IS NOT NULL THEN r.name||' (retired)' ELSE r.name END`

func (t *transaction) send(r Request) (map[string]any, error) {
	var e execution
	var err error
	var repo string
	if r.Source == "operator" {
		repo, err = t.operatorRepository(r)
	} else {
		e, err = t.live(r.ExecutionID, r.Generation)
	}
	if err != nil {
		return nil, err
	}
	if err = mailFits(r); err != nil {
		return nil, err
	}
	first := r
	if r.Source == "operator" {
		out, found, err := t.operatorCached(repo, r)
		if err != nil || found {
			return out, err
		}
		e, err = t.operatorSender(repo)
		if err != nil {
			return nil, err
		}
	} else if first, err = t.asFirstSent(e, r); err != nil {
		return nil, err
	}
	out, found, err := t.cached(e, r.Key, "message", first)
	if err != nil {
		return nil, err
	}
	if found {
		return out, t.replaySend(e, r, out)
	}
	if len(r.To) == 0 || len(r.To) > 100 {
		return nil, fail("bad_request", "provide 1 to 100 recipients")
	}
	// Addresses are resolved after the retry check, so a retry returns the deliveries
	// it made the first time even if a repository's contact has changed since (ADR 004).
	recipients, err := t.recipients(e, r.To)
	if err != nil {
		return nil, err
	}
	if err = t.limitCross(e, recipients); err != nil {
		return nil, err
	}
	thread, replyTo := "", r.ReplyTo
	if r.ReplyTo != "" {
		if thread, err = t.replyThread(e, r); err != nil {
			return nil, err
		}
		// Every recipient here is an agent or the shared address.
		private, err := t.peopleOnly(r.ReplyTo)
		if err != nil {
			return nil, err
		}
		if private {
			thread, replyTo = "", ""
		}
	}
	out, err = t.deliver(e, r, thread, replyTo, recipients)
	if err != nil {
		return nil, err
	}
	return out, t.remember(e, r.Key, "message", r, out)
}

func (t *transaction) replaySend(e execution, r Request, out map[string]any) error {
	if err := t.replayDeliveries(out, "unknown recipient"); err != nil {
		return err
	}
	if t.scope != nil && r.ReplyTo != "" {
		_, err := t.replyThread(e, r)
		return err
	}
	return nil
}

// replyThread returns the thread of r.ReplyTo when e may reply to it. A reply follows its thread
// across repositories, and only someone who wrote or received the message may reply to it; the
// operator oversees a repository, so it may reply to any message visible there.
func (t *transaction) replyThread(e execution, r Request) (string, error) {
	eligible := `(m.sender_execution_id IN (SELECT id FROM Execution WHERE agent_id=?) OR EXISTS (SELECT 1 FROM Delivery d WHERE d.message_id=m.id AND d.recipient_agent_id=?))`
	args := []any{r.ReplyTo, e.AgentID, e.AgentID}
	if r.Source == "operator" {
		var more []any
		eligible, more = visibleIn("m", e.Repo)
		args = append([]any{r.ReplyTo}, more...)
	}
	visible, more := t.scope.sql("m.repository_id", false)
	args = append(args, more...)
	var thread string
	if err := t.row(`SELECT m.thread_id FROM Message m WHERE m.id=? AND `+eligible+` AND `+visible, args...).Scan(&thread); err != nil {
		return "", missing(err, "you can reply only to a message you sent or received")
	}
	return thread, nil
}

// mailFits refuses a message that is too large to store.
func mailFits(r Request) error {
	if len(r.Body) > 16384 || len(r.Subject) > 1024 {
		return fail("too_large", "body is limited to 16 KiB and subject to 1024 bytes")
	}
	return nil
}

// recipients resolves addresses to mailboxes and names each mailbox once.
func (t *transaction) recipients(e execution, addresses []string) ([]recipient, error) {
	recipients := []recipient{}
	seen := map[string]bool{}
	for _, name := range addresses {
		a, err := t.resolve(e, name)
		if err != nil {
			return nil, err
		}
		if !seen[a.id] {
			recipients = append(recipients, a)
			seen[a.id] = true
		}
	}
	return recipients, nil
}

// limitCross counts recipients in other repositories against the credential's limit.
func (t *transaction) limitCross(e execution, recipients []recipient) error {
	cross := 0
	for _, a := range recipients {
		if a.repo != e.Repo {
			cross++
		}
	}
	// Counted before the inserts, so a send that then fails on storage still uses its
	// share. That errs on the side of the limit, and the count is in memory, not rolled back.
	if cross > 0 && !t.s.allowCross(principalOf(t.ctx), cross, t.s.clock.Now()) {
		return crossRefused()
	}
	return nil
}

// deliver stores e's message with r's subject and body, and wakes its recipients. An empty thread
// begins a new one.
func (t *transaction) deliver(e execution, r Request, thread, replyTo string, recipients []recipient) (map[string]any, error) {
	message := id("ms_")
	if thread == "" {
		thread = message
	}
	if _, err := t.exec("INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,reply_to) VALUES(?,?,?,?,?,?,?,NULLIF(?,''))", message, e.ID, r.Subject, r.Body, t.s.clock.Now().UnixMilli(), e.Repo, thread, replyTo); err != nil {
		return nil, err
	}
	deliveries := []map[string]any{}
	for _, a := range recipients {
		delivery := id("dl_")
		if _, err := t.exec("INSERT INTO Delivery(id,message_id,recipient_agent_id,attention) VALUES(?,?,?,1)", delivery, message, a.id); err != nil {
			return nil, err
		}
		if err := t.event(a.id, "", "inbox_changed", delivery); err != nil {
			return nil, err
		}
		d := map[string]any{"id": delivery, "recipient": a.name, "repository_id": a.repo}
		if a.name != "human" {
			// The sender learns that nobody can take the mail now: it waits for the next session.
			live, err := t.reachable(a.id)
			if err != nil {
				return nil, err
			}
			d["queued"] = !live
		}
		deliveries = append(deliveries, d)
	}
	return map[string]any{"message_id": message, "thread_id": thread, "deliveries": deliveries}, nil
}

// firstSenderSQL runs on every send of an agent, so it seeks one row of each table.
const firstSenderSQL = `SELECT x.id,x.generation FROM Operation o
 JOIN Message m ON m.id=json_extract(o.result_json,'$.message_id')
 JOIN Execution x ON x.id=m.sender_execution_id
 WHERE o.principal_agent_id=? AND o.key=? AND x.session_id=?`

// asFirstSent names the Execution that first sent r, when it was an earlier generation of the same
// session. A session that lost its lease before a retry has a new Execution, and the saved request
// names the old one, so the retry would look like a different request. A later session of the same
// mailbox gets no such help, because it can choose the same key for a message of its own.
func (t *transaction) asFirstSent(e execution, r Request) (Request, error) {
	err := t.row(firstSenderSQL, e.AgentID, r.Key, e.Session).Scan(&r.ExecutionID, &r.Generation)
	if errors.Is(err, sql.ErrNoRows) {
		return r, nil
	}
	return r, err
}
func boundedLimit(n, def, max int) int {
	if n <= 0 {
		return def
	}
	if n > max {
		return max
	}
	return n
}
func (t *transaction) inbox(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, 0)
	if err != nil {
		return nil, err
	}
	visible, args := t.scope.sql("m.repository_id", false)
	args = append(append([]any{e.AgentID, e.ID}, args...), boundedLimit(r.Limit, 20, 100))
	// The sender's repository comes from its Execution, never from the message (ADR 004).
	rows, err := t.rows(`SELECT d.id,d.attempt,`+mailAgentLabel+`,m.subject,m.body,m.created_ms,m.id,m.thread_id,m.repository_id,COALESCE(r.name,''),COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'') FROM Delivery d JOIN Message m ON m.id=d.message_id JOIN Execution sender ON sender.id=m.sender_execution_id JOIN Agent a ON a.id=sender.agent_id LEFT JOIN Repository r ON r.id=m.repository_id WHERE d.recipient_agent_id=? AND d.id NOT IN (SELECT delivery_id FROM Ack) AND (d.execution_id IS NULL OR d.execution_id=?) AND `+visible+` ORDER BY m.created_ms,d.id LIMIT ?`, args...)
	if err != nil {
		return nil, err
	}
	candidates := []map[string]any{}
	for rows.Next() {
		var delivery, sender, subject, body, message, thread, fromRepo, fromName, account, username, display, correspondence, connector string
		var attempt, created int64
		rows.Scan(&delivery, &attempt, &sender, &subject, &body, &created, &message, &thread, &fromRepo, &fromName, &account, &username, &display, &correspondence, &connector)
		item := map[string]any{"id": delivery, "message_id": message, "thread_id": thread, "attempt": attempt + 1, "sender": sender, "subject": subject, "body": body, "created_at": time.UnixMilli(created).UTC().Format(time.RFC3339Nano),
			"from_repository": fromName, "from_repository_id": fromRepo, "cross_repository": fromRepo != e.Repo}
		messageAttribution(account, username, display, correspondence, connector, item)
		if sender == "human" {
			item["reply_address"] = "human:" + fromRepo
		}
		candidates = append(candidates, item)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if err = t.markVotes(byMessage(candidates)); err != nil {
		return nil, err
	}
	out := []map[string]any{}
	// size counts the page as encoded: the envelope, then each delivery and its comma. Vote
	// fields are already attached so large option lists count toward the budget before any
	// delivery attempt is updated. A delivery that would pass the budget waits for the next
	// page, unless the page is empty.
	size := len(`{"deliveries":[],"more":false}`)
	for _, item := range candidates {
		raw, _ := json.Marshal(item) // strings, numbers and a bool always encode
		if len(out) > 0 && size+len(raw)+1 > inboxBudget {
			break
		}
		size += len(raw) + 1
		out = append(out, item)
	}
	// A fetch that asks for a receipt leaves the mail needing attention until the receipt says
	// the response arrived; one that does not, from a client before ADR 010, quiets it at once.
	due := sql.NullInt64{}
	if r.Receipt {
		due = sql.NullInt64{Int64: t.s.clock.Now().Add(receiptWindow).UnixMilli(), Valid: true}
	}
	for _, d := range out {
		if _, err = t.exec("UPDATE Delivery SET execution_id=?,attempt=?,attention=CASE WHEN ? THEN attention ELSE 0 END,receipt_due_ms=? WHERE id=?", e.ID, d["attempt"], due.Valid, due, d["id"]); err != nil {
			return nil, err
		}
	}
	// more says mail is waiting beyond this page. The page stays the caller's until it is
	// acknowledged, so the next page comes from fetching again after the acknowledgements.
	waiting, err := t.countMail(`SELECT COUNT(*) FROM Delivery WHERE recipient_agent_id=? AND id NOT IN (SELECT delivery_id FROM Ack) AND (execution_id IS NULL OR execution_id=?)`, e.AgentID, e.ID)
	if err != nil {
		return nil, err
	}
	return map[string]any{"deliveries": out, "more": waiting > len(out)}, nil
}

// receiptWindow is how long a fetch waits for its receipt before its mail is woken again.
const receiptWindow = 60 * time.Second

// inboxReceipt says the response to a fetch arrived: each named delivery still assigned to this
// Execution at that attempt, and awaiting a receipt, stops needing attention. It is not an
// acknowledgement; only ack settles. Anything else named, an older attempt, another Execution's
// delivery or one already received, changes nothing (ADR 010).
func (t *transaction) inboxReceipt(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	visible, scope := t.scope.mail()
	for _, d := range r.Receipts {
		args := append([]any{d.ID, e.ID, d.Attempt}, scope...)
		if _, err = t.exec("UPDATE Delivery SET attention=0,receipt_due_ms=NULL WHERE id=? AND execution_id=? AND attempt=? AND receipt_due_ms IS NOT NULL"+visible, args...); err != nil {
			return nil, err
		}
	}
	return map[string]any{}, nil
}

func (t *transaction) ack(r Request, delivery string) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	var recipient string
	var assigned sql.NullString
	var attempt int64
	// A handover's duplicate is settled, but nobody has acknowledged it, so it can't be handled
	// either. The Execution that it is assigned to has ended, so it gets the conflict below.
	var acked bool
	visible, args := t.scope.mail()
	if err = t.row("SELECT recipient_agent_id,execution_id,attempt,EXISTS(SELECT 1 FROM Ack WHERE delivery_id=Delivery.id AND duplicate_of IS NULL) FROM Delivery WHERE id=?"+visible, append([]any{delivery}, args...)...).Scan(&recipient, &assigned, &attempt, &acked); err != nil {
		return nil, missing(err, "unknown delivery")
	}
	if acked && r.Handled {
		// Handled is said once the work is done, often from a later Execution of the same
		// agent, so any of the recipient's live Executions may say it (ADR 005). It is
		// monotone: a repeat keeps the first time, and nothing takes it back.
		if recipient != e.AgentID {
			return nil, fail("not_found", "unknown delivery")
		}
		_, err = t.exec("UPDATE Ack SET handled_ms=? WHERE delivery_id=? AND handled_ms IS NULL", t.s.clock.Now().UnixMilli(), delivery)
		return map[string]any{}, err
	}
	if recipient != e.AgentID || !assigned.Valid || assigned.String != e.ID || attempt != r.Attempt || attempt <= 0 {
		return nil, fail("conflict", "acknowledgement is stale or belongs to another Execution")
	}
	if acked {
		return map[string]any{}, nil
	}
	now := t.s.clock.Now().UnixMilli()
	handled := sql.NullInt64{Int64: now, Valid: r.Handled}
	if _, err = t.exec("INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms,handled_ms) VALUES(?,?,?,?,?)", delivery, e.ID, r.Attempt, now, handled); err != nil {
		return nil, err
	}
	// An ack settles the delivery, so its fetch receipt is no longer awaited (ADR 010).
	_, err = t.exec("UPDATE Delivery SET receipt_due_ms=NULL WHERE id=?", delivery)
	return map[string]any{}, err
}

// receipts is what the sender of message may see of it: each recipient's name, repository
// and delivery state, and when it was acked or said handled (ADR 005). No subject or body.
// Undelivered mail flags a non-human recipient with no active Execution, as in delivery problems.
// A copy that a handover settled has the state and the flag of the copy that stays, and names that
// one's recipient, so the sender doesn't count one reader twice.
// Any Execution of the sending agent may ask; to anyone else the message does not exist. The message
// lies in that agent's own repository, but a handover can take it to a mailbox in another one, which
// a member's token may not see. That recipient is left out, and so is a copy with its state (ADR 051).
func (t *transaction) receipts(r Request, message string) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	var sender, account, username, display, correspondence, connector string
	if err = t.row("SELECT x.agent_id,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'') FROM Message m JOIN Execution x ON x.id=m.sender_execution_id WHERE m.id=?", message).Scan(&sender, &account, &username, &display, &correspondence, &connector); err != nil {
		return nil, missing(err, "unknown message")
	}
	if sender != e.AgentID {
		return nil, fail("not_found", "unknown message")
	}
	recipientScope, args := t.scope.sql("a.repository_id", false)
	readerScope, readerArgs := t.scope.sql("r.repository_id", false)
	args = append(append([]any{message}, args...), readerArgs...)
	rows, err := t.rows(`SELECT `+mailAgentLabel+`,a.repository_id,d.state,COALESCE(d.handled_ms,d.acked_ms),
 r.client<>'human' AND d.state IN ('pending','inflight') AND NOT EXISTS(SELECT 1 FROM Execution x WHERE x.agent_id=r.id AND x.state='active'),`+duplicateOfLabel+`
 FROM DeliveryState d JOIN Agent a ON a.id=d.recipient_agent_id JOIN Agent r ON r.id=d.reader_agent_id
 WHERE d.message_id=? AND `+recipientScope+` AND `+readerScope+` ORDER BY a.name`, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	recipients := []map[string]any{}
	for rows.Next() {
		var name, repo, state, duplicateOf string
		var at sql.NullInt64
		var unreachable bool
		rows.Scan(&name, &repo, &state, &at, &unreachable, &duplicateOf)
		recipient := map[string]any{"recipient": name, "repository_id": repo, "state": state, "at": timestamp(at)}
		putText(recipient, "duplicate_of", duplicateOf)
		if unreachable {
			recipient["unreachable"] = true
		}
		recipients = append(recipients, recipient)
	}
	out := map[string]any{"message_id": message, "recipients": recipients}
	messageAttribution(account, username, display, correspondence, connector, out)
	return out, rows.Err()
}

// readBody returns part of one delivery's body, from byte offset r.After, at most r.Limit bytes
// cut at a UTF-8 boundary, for a model whose client limits what a tool result may hold (ADR 008).
// Only the recipient may read it, and reading changes no attempt and settles nothing: only an
// ack does. next_offset is set while more remains.
func (t *transaction) readBody(r Request, delivery string) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, 0)
	if err != nil {
		return nil, err
	}
	visible, args := t.scope.sql("m.repository_id", false)
	var recipient, message, sender, body, repo, account, username, display, correspondence, connector string
	err = t.row(`SELECT d.recipient_agent_id,m.id,`+mailAgentLabel+`,m.body,m.repository_id,COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'') FROM Delivery d JOIN Message m ON m.id=d.message_id JOIN Execution x ON x.id=m.sender_execution_id JOIN Agent a ON a.id=x.agent_id WHERE d.id=? AND `+visible, append([]any{delivery}, args...)...).Scan(&recipient, &message, &sender, &body, &repo, &account, &username, &display, &correspondence, &connector)
	if errors.Is(err, sql.ErrNoRows) || (err == nil && recipient != e.AgentID) {
		return nil, fail("not_found", "unknown delivery")
	}
	if err != nil {
		return nil, err
	}
	r.Key = delivery
	out, err := attributedBody(r, "delivery_id", sender, body, repo, account, username, display, correspondence, connector)
	if err != nil {
		return nil, err
	}
	return out, t.markVotes(map[string]map[string]any{message: out})
}

func bodyPart(r Request, idField, sender, body string) (map[string]any, error) {
	if r.After < 0 || r.After > int64(len(body)) {
		return nil, fail("bad_request", "offset is outside the body")
	}
	start := runeStart(body, int(r.After))
	part := budget.Cut(body[start:], boundedLimit(r.Limit, budget.Bodies, budget.Bodies))
	out := map[string]any{idField: r.Key, "sender": sender, "body": part, "body_bytes": len(body), "offset": start}
	if end := start + len(part); end < len(body) {
		out["next_offset"] = end
	}
	return out, nil
}

// runeStart moves i back to the start of the character it falls in.
func runeStart(s string, i int) int {
	for i > 0 && i < len(s) && !utf8.RuneStart(s[i]) {
		i--
	}
	return i
}

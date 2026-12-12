package store

import (
	"crypto/sha256"
	"database/sql"
	"encoding/hex"
	"errors"
	"fmt"
	"strings"
	"time"
)

// What a connector grant may send, on top of the account's own limits (ADR 045). A hostile
// message can talk an assistant into sending, and these bound how far that goes.
const (
	connectorSendLimit      = 10 // new messages a minute
	connectorSendRecipients = 10
	// connectorSendWindow is how long the same call from the same grant counts as a retry.
	connectorSendWindow = 10 * time.Minute
)

// A connector's retry key is connectorKeyPrefix, connectorRequestDigest of grant and request, a colon
// and the connector clock in milliseconds as 20 digits. Hubs since ADR 045 slice 4 use this layout,
// so an older and a newer hub each find the other's records, after an upgrade or a rollback. Only
// the store makes keys in this namespace: consoleSend refuses one from the console.
const (
	connectorKeyPrefix = "connector:"
	// connectorKeyAt is the time in a key, and connectorKeyIn keeps to the namespace. Both are
	// spelled as in the indexes of migration 043, which serve no other spelling.
	connectorKeyAt = `CAST(substr(key,44,20) AS INTEGER)`
	connectorKeyIn = `key>='connector:' AND key<'connector;'`
	// connectorRetrySQL finds the latest first call of one request in the primary key.
	connectorRetrySQL = `SELECT key FROM ConsoleOperation WHERE account_id=? AND key>? AND key<? AND key GLOB ? ORDER BY key DESC LIMIT 1`
	// connectorRecentSQL reads an account's records from after a time, with no upper bound: after
	// an upgrade, sends that an older hub stored can be ahead of the resumed clock and must count.
	// Keys far ahead can only be the account's own console keys from an older hub, which the sweep
	// drops after a day of wall time.
	connectorRecentSQL = `SELECT key,request_hash FROM ConsoleOperation INDEXED BY console_operation_connector_account
 WHERE ` + connectorKeyIn + ` AND account_id=? AND ` + connectorKeyAt + `>? AND key GLOB ?`
)

// connectorKeyGlob matches a key in the layout with a valid time. A key in the namespace that a
// console stored before it was reserved, without one, is never read as a connector's and ages by
// the wall clock.
var connectorKeyGlob = connectorKeyPrefix + strings.Repeat("[0-9a-f]", 32) + ":" + strings.Repeat("[0-9]", 20)

// connectorRequestDigest binds a request to the grant that sent it. A stored record carries the
// request's digest, so the store can tell from it and the key which grant a record is from.
func connectorRequestDigest(grant string, request []byte) string {
	sum := sha256.Sum256([]byte(grant + " " + string(request)))
	return hex.EncodeToString(sum[:16])
}

// connectorSendKey is the retry key of a connector's send: the one a first call within
// connectorSendWindow was stored under, or else a new one at now, the connector clock. A step
// back of the wall clock does not move that clock. A key from after now counts too, as one from a
// hub that ran ahead would.
func (t *transaction) connectorSendKey(request [32]byte, now int64) (string, error) {
	mine := connectorKeyPrefix + connectorRequestDigest(t.connector.grant, request[:]) + ":"
	var key string
	err := t.row(connectorRetrySQL, t.console.ID, fmt.Sprintf("%s%020d", mine, now-connectorSendWindow.Milliseconds()), mine+";", connectorKeyGlob).Scan(&key)
	if errors.Is(err, sql.ErrNoRows) {
		return fmt.Sprintf("%s%020d", mine, now), nil
	}
	return key, err
}

// connectorSent is how many messages the grant sent since a minute before now, the connector
// clock. It counts the account's retry records whose key is this grant's digest of their own
// request, so a restart does not reset it and what an older hub stored counts. A refused send
// stores no record and adds nothing.
func (t *transaction) connectorSent(now int64) (int, error) {
	rows, err := t.rows(connectorRecentSQL, t.console.ID, now-time.Minute.Milliseconds(), connectorKeyGlob)
	if err != nil {
		return 0, err
	}
	defer func() { _ = rows.Close() }()
	sent := 0
	for rows.Next() {
		var key string
		var hash []byte
		rows.Scan(&key, &hash)
		if strings.HasPrefix(key, connectorKeyPrefix+connectorRequestDigest(t.connector.grant, hash)+":") {
			sent++
		}
	}
	return sent, rows.Err()
}

// consoleWriteRepository checks current records, including on a retry after a
// repair. An old request's repository ID is never authority for a new message.
func (t *transaction) consoleWriteRepository(repo string) error {
	return t.consoleWritable(repo, "unknown writable repository")
}

func (t *transaction) consoleWritable(repo, refusal string) error {
	var allowed bool
	err := t.row(`SELECT EXISTS(SELECT 1 FROM Repository r WHERE r.id=? AND (?='operator' OR EXISTS
 (SELECT 1 FROM ConsoleRepositoryAccess g WHERE g.account_id=? AND g.repository_id=r.id AND g.mode='rw')))`, repo, t.console.Role, t.console.ID).Scan(&allowed)
	if err != nil {
		return err
	}
	if !allowed {
		return fail("not_found", refusal)
	}
	return nil
}

// messageAttribution contains only the immutable public author snapshots. Old
// shared mail deliberately has no person attributed to it. An empty
// correspondence language is omitted so agent-written mail and unlabeled
// person mail do not grow a field.
func messageAttribution(account, username, display, correspondence, connector string, out map[string]any) {
	if account != "" {
		out["sender_account_id"] = account
		out["sender_username"] = username
		out["sender_display_name"] = display
		if correspondence != "" {
			out["sender_correspondence_locale"] = correspondence
		}
		if connector != "" {
			out["sender_connector"] = connector
		}
	}
}

func (t *transaction) consoleSend(r Request) (map[string]any, error) {
	request := consoleMessageRequest{RepositoryID: r.RepositoryID, To: r.To, Subject: r.Subject, Body: r.Body, ReplyTo: r.ReplyTo, People: r.People}
	operation := "send"
	if r.ReplyTo != "" {
		operation = "reply"
	}
	var connectorNow int64
	if t.connector != nil {
		// An assistant brings no retry key it could be trusted to keep, so the store derives one.
		// The send records the connector clock it ran at, so a restart resumes from there and
		// keeps its key inside the retry window and the limit's minute.
		var err error
		if connectorNow, err = t.persistConnectorClock(); err != nil {
			return nil, err
		}
		if r.Key, err = t.connectorSendKey(consoleFingerprint(operation, request), connectorNow); err != nil {
			return nil, err
		}
	} else if strings.HasPrefix(r.Key, connectorKeyPrefix) {
		return nil, fail("bad_request", "retry keys starting with "+connectorKeyPrefix+" are reserved")
	}
	saved, err := t.consoleOperation(t.console.ID, r.Key, operation, request)
	if err != nil {
		return nil, err
	}
	if saved != nil {
		return t.consoleReplay(saved)
	}
	if len(r.Body) > 16384 || len(r.Subject) > 1024 {
		return nil, fail("too_large", "body is limited to 16 KiB and subject to 1024 bytes")
	}
	if count := len(r.To) + len(r.People); count == 0 || count > 100 {
		return nil, fail("bad_request", "provide 1 to 100 recipients")
	}
	if t.connector != nil && len(r.To)+len(r.People) > connectorSendRecipients {
		return nil, fail("bad_request", fmt.Sprintf("a connector message takes at most %d recipients", connectorSendRecipients))
	}
	// Naming a person takes a consent of its own (ADR 046).
	if t.connector != nil && len(r.People) > 0 && !scopeHas(t.connector.scopes, ConnectorScopePeople) {
		return nil, fail("insufficient_scope", "the connector's scopes do not allow this")
	}
	repo := r.RepositoryID
	// A connector names the sending repository and each agent by its ID, whatever the person's
	// role, so a name in a message can never pick who receives the mail.
	explicit := t.console.Role == "member" || t.connector != nil
	if repo == "" && (explicit || len(r.People) > 0) {
		return nil, fail("bad_request", "repository_id is required: name the sending repository")
	}
	if !explicit {
		repo, err = t.operatorRepository(r)
		if err != nil {
			return nil, err
		}
	}
	if err = t.consoleWriteRepository(repo); err != nil {
		return nil, err
	}
	// Resolve the entire batch before writing any mailbox, message or delivery.
	recipients := []recipient{}
	seen := map[string]bool{}
	for _, address := range r.To {
		var a recipient
		if explicit {
			err = t.row("SELECT id,name,repository_id FROM Agent WHERE id=? AND client<>'human' AND retired_ms IS NULL", address).Scan(&a.id, &a.name, &a.repo)
			err = missing(err, "unknown recipient")
		} else {
			a, err = t.resolve(execution{Repo: repo}, address)
		}
		if err != nil {
			return nil, err
		}
		// The refusal is an unknown ID's, so it does not confirm that a hidden agent exists.
		if err = t.consoleWritable(a.repo, "unknown recipient"); err != nil {
			return nil, err
		}
		if !seen[a.id] {
			recipients = append(recipients, a)
			seen[a.id] = true
		}
	}
	people, err := t.namedPeople(repo, r.People)
	if err != nil {
		return nil, err
	}
	message := id("ms_")
	thread, replyTo := message, r.ReplyTo
	if r.ReplyTo != "" {
		visible, args := visibleIn("m", repo)
		if err = t.row("SELECT m.thread_id FROM Message m WHERE m.id=? AND "+visible, append([]any{r.ReplyTo}, args...)...).Scan(&thread); err != nil {
			return nil, missing(err, "unknown reply in the sending repository")
		}
		private, err := t.peopleOnly(r.ReplyTo)
		if err != nil {
			return nil, err
		}
		if private && len(recipients) > 0 {
			thread, replyTo = message, ""
		}
	}
	cross := 0
	for _, a := range recipients {
		if a.repo != repo {
			cross++
		}
	}
	// Account identity survives logout/relogin. Retries consume no send quota. Every limit is
	// checked before any is charged, so a send one of them refuses costs nothing under the
	// others. The account's quotas are conservative on a subsequent storage failure, as machine
	// cross-repository quotas already are, and are intentionally reset on restart. The grant's
	// limit is counted from its stored sends, so it holds across a restart. It comes last, because
	// it is the one that reads the database.
	now := t.s.clock.Now()
	if !t.s.windowRoom("console-send:"+t.console.ID, 1, crossLimit, now) {
		return nil, fail("rate_limited", "console sends are limited to 120 a minute per account; retry later")
	}
	if cross > 0 && !t.s.windowRoom("console-cross:"+t.console.ID, cross, crossLimit, now) {
		return nil, crossRefused()
	}
	if t.connector != nil {
		sent, err := t.connectorSent(connectorNow)
		if err != nil {
			return nil, err
		}
		if sent >= connectorSendLimit {
			return nil, fail("rate_limited", fmt.Sprintf("a connector may send %d messages a minute; retry later", connectorSendLimit))
		}
	}
	t.s.chargeWindow("console-send:"+t.console.ID, 1, now)
	if cross > 0 {
		t.s.chargeWindow("console-cross:"+t.console.ID, cross, now)
	}
	// Leases, claims and receipts expire only once the send is accepted. A refused send and an
	// exact repeat leave them to the next operation, so they neither repeat that work under the
	// writer lock nor commit it and wake anyone. Nothing checked above depends on it.
	if err = t.expire(); err != nil {
		return nil, err
	}
	connector := ""
	if t.connector != nil {
		connector = t.connector.clientName
	}
	e, err := t.operatorSender(repo)
	if err != nil {
		return nil, err
	}
	if _, err = t.exec(`INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,reply_to,sender_account_id,sender_username,sender_display_name,sender_correspondence_locale,sender_connector)
 VALUES(?,?,?,?,?,?,?,NULLIF(?,''),?,?,?,NULLIF(?,''),NULLIF(?,''))`, message, e.ID, r.Subject, r.Body, t.s.clock.Now().UnixMilli(), repo, thread, replyTo, t.console.ID, t.console.Username, t.console.DisplayName, t.console.CorrespondenceLocale, connector); err != nil {
		return nil, err
	}
	result := consoleSendResult{MessageID: message, ThreadID: thread, Deliveries: []consoleDeliveryResult{}}
	for _, a := range recipients {
		d := consoleDeliveryResult{ID: id("dl_"), Recipient: a.name, RepositoryID: a.repo}
		if _, err = t.exec("INSERT INTO Delivery(id,message_id,recipient_agent_id,attention) VALUES(?,?,?,1)", d.ID, message, a.id); err != nil {
			return nil, err
		}
		if err = t.event(a.id, "", "inbox_changed", d.ID); err != nil {
			return nil, err
		}
		if a.name != "human" {
			live, err := t.reachable(a.id)
			if err != nil {
				return nil, err
			}
			d.Queued = !live
		}
		result.Deliveries = append(result.Deliveries, d)
	}
	for _, account := range people {
		if _, err = t.exec("INSERT INTO PersonDelivery(message_id,account_id,thread_id) VALUES(?,?,?)", message, account, thread); err != nil {
			return nil, err
		}
	}
	if err = t.rememberConsoleOperation(t.console.ID, r.Key, operation, request, result); err != nil {
		return nil, err
	}
	out := consoleSendProjection(result, repo, t.console.ID, t.console.Username, t.console.DisplayName, t.console.CorrespondenceLocale, connector)
	return out, t.markPeople(map[string]map[string]any{message: out})
}

func consoleSendProjection(result consoleSendResult, repo, account, username, display, correspondence, connector string) map[string]any {
	deliveries := []map[string]any{}
	for _, d := range result.Deliveries {
		deliveries = append(deliveries, map[string]any{"id": d.ID, "recipient": d.Recipient, "repository_id": d.RepositoryID, "queued": d.Queued})
	}
	out := map[string]any{"message_id": result.MessageID, "thread_id": result.ThreadID, "deliveries": deliveries, "reply_address": "human:" + repo}
	messageAttribution(account, username, display, correspondence, connector, out)
	return out
}

func (t *transaction) consoleReplay(saved *consoleOperation) (map[string]any, error) {
	var repo, account, username, display, correspondence, connector string
	if err := t.row(`SELECT repository_id,COALESCE(sender_account_id,''),COALESCE(sender_username,''),COALESCE(sender_display_name,''),COALESCE(sender_correspondence_locale,''),COALESCE(sender_connector,'') FROM Message WHERE id=? AND sender_account_id=?`, saved.MessageID, t.console.ID).Scan(&repo, &account, &username, &display, &correspondence, &connector); err != nil {
		return nil, missing(err, consoleResultGone)
	}
	// Losing the right to write from the origin reads as a deleted result too.
	if err := t.consoleWritable(repo, consoleResultGone); err != nil {
		return nil, err
	}
	if err := t.recheckPeople(saved.MessageID); err != nil {
		return nil, err
	}
	// Re-read current destinations without re-resolving request addresses. Repair
	// may move a mailbox; contact/name changes may never redirect an exact retry.
	// A recipient that can no longer be written to is refused as a deleted one is, so a
	// retry cannot tell whether a recipient became invisible or was removed.
	for _, recipient := range saved.RecipientIDs {
		var currentRepo, client string
		if err := t.row("SELECT repository_id,client FROM Agent WHERE id=?", recipient).Scan(&currentRepo, &client); err != nil {
			return nil, missing(err, consoleResultGone)
		}
		if t.console.Role == "member" && client == "human" {
			return nil, fail("not_found", consoleResultGone)
		}
		if err := t.consoleWritable(currentRepo, consoleResultGone); err != nil {
			return nil, err
		}
	}
	for i := range saved.Result.Deliveries {
		d := &saved.Result.Deliveries[i]
		var client string
		if err := t.row(`SELECT `+mailAgentLabel+`,a.repository_id,a.client FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id WHERE d.id=? AND d.message_id=?`, d.ID, saved.MessageID).Scan(&d.Recipient, &d.RepositoryID, &client); err != nil {
			return nil, missing(err, consoleResultGone)
		}
		if t.console.Role == "member" && client == "human" {
			return nil, fail("not_found", consoleResultGone)
		}
		if err := t.consoleWritable(d.RepositoryID, consoleResultGone); err != nil {
			return nil, err
		}
	}
	out := consoleSendProjection(saved.Result, repo, account, username, display, correspondence, connector)
	return out, t.markPeople(map[string]map[string]any{saved.MessageID: out})
}

// The nullable columns are coalesced at query boundaries, keeping legacy mail
// unattributed while the helper also serves paged body projections.
func attributedBody(r Request, idField, sender, body, repo, account, username, display, correspondence, connector string) (map[string]any, error) {
	out, err := bodyPart(r, idField, sender, body)
	if err != nil {
		return nil, err
	}
	messageAttribution(account, username, display, correspondence, connector, out)
	if sender == "human" {
		out["reply_address"] = "human:" + repo
	}
	return out, nil
}

package store

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"

	"github.com/mateusz-klatt/iris/internal/consoleauth"
)

// nameableSQL is whether account a can be named on mail from m.repository_id: it is enabled and
// can read that repository now. Every use of a PersonDelivery checks it, so losing access hides
// the delivery and getting it back shows it as it was (ADR 046).
const nameableSQL = `(a.disabled=0 AND (a.role='operator' OR (a.role='member' AND EXISTS
 (SELECT 1 FROM ConsoleRepositoryAccess ng WHERE ng.account_id=a.id AND ng.repository_id=m.repository_id AND ng.mode IN ('ro','rw')))))`

const peopleSQL = `SELECT a.id,a.username,a.display_name FROM (SELECT ?1 AS repository_id) m JOIN ConsoleAccount a ON ` + nameableSQL + `
 WHERE a.login_key>?2 ORDER BY a.login_key LIMIT ?3`

// consolePeople is a page of the accounts that can be named on mail from one repository. A
// member cannot list accounts, so it needs the right to write there.
func (t *transaction) consolePeople(r Request) (map[string]any, error) {
	if r.RepositoryID == "" {
		return nil, fail("bad_request", "repository_id is required")
	}
	if err := t.consoleWriteRepository(r.RepositoryID); err != nil {
		return nil, err
	}
	after := ""
	if r.Before != "" {
		// The cursor is a username, not an account ID: resolving an ID would tell accounts
		// this list leaves out from ones that do not exist.
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		if err == nil {
			after, err = consoleauth.LoginKey(string(raw))
		}
		if err != nil {
			return nil, fail("bad_request", "invalid people cursor")
		}
	}
	limit := boundedLimit(r.Limit, 50, 100)
	rows, err := t.rows(peopleSQL, r.RepositoryID, after, limit+1)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	people := []map[string]any{}
	out := map[string]any{}
	last := ""
	for rows.Next() {
		if len(people) == limit {
			out["next"] = base64.RawURLEncoding.EncodeToString([]byte(last))
			break
		}
		var id, username, display string
		rows.Scan(&id, &username, &display)
		people = append(people, map[string]any{"id": id, "username": username, "display_name": display})
		last = username
	}
	out["people"] = people
	return out, rows.Err()
}

const nameableInSQL = `SELECT EXISTS(SELECT 1 FROM (SELECT ?1 AS repository_id) m JOIN ConsoleAccount a ON a.id=?2 AND ` + nameableSQL + `)`

// unknownPerson refuses an account that does not exist, is disabled or cannot read the
// repository in the same words, so a refusal confirms no account.
func unknownPerson() error {
	return fail("not_found", "a named person cannot receive mail from this repository")
}

// namedPeople resolves the people a message names, each once.
func (t *transaction) namedPeople(repo string, accounts []string) ([]string, error) {
	people := []string{}
	seen := map[string]bool{}
	for _, account := range accounts {
		var nameable bool
		if err := t.row(nameableInSQL, repo, account).Scan(&nameable); err != nil {
			return nil, err
		}
		if !nameable {
			return nil, unknownPerson()
		}
		if !seen[account] {
			people = append(people, account)
			seen[account] = true
		}
	}
	return people, nil
}

const lostPeopleSQL = `SELECT EXISTS(SELECT 1 FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id
 JOIN ConsoleAccount a ON a.id=pd.account_id WHERE pd.message_id=? AND NOT ` + nameableSQL + `)`

// recheckPeople refuses to replay a send to someone who can no longer be named on it.
func (t *transaction) recheckPeople(message string) error {
	var lost bool
	if err := t.row(lostPeopleSQL, message).Scan(&lost); err != nil {
		return err
	}
	if lost {
		return unknownPerson()
	}
	return nil
}

// peopleOnly is whether a message went to people and to no agent or shared address. A thread's
// ID is its first message's, so a reply that brings in another kind of recipient must start a
// thread of its own: otherwise an agent would learn the ID of a message it must not see.
func (t *transaction) peopleOnly(message string) (bool, error) {
	var only bool
	err := t.row(`SELECT EXISTS(SELECT 1 FROM PersonDelivery WHERE message_id=?1) AND NOT EXISTS(SELECT 1 FROM Delivery WHERE message_id=?1)`, message).Scan(&only)
	return only, err
}

// markedPeopleSQL is what the reading account ?1, of role ?2, may know about the people named
// on the messages in the JSON array ?3: all of them where it could list them for the message's
// own repository, and otherwise only itself.
const markedPeopleSQL = `SELECT pd.message_id,a.id,a.username,a.display_name,pd.read_ms,
 ?2='operator' OR (?2='member' AND EXISTS(SELECT 1 FROM ConsoleRepositoryAccess w WHERE w.account_id=?1 AND w.repository_id=m.repository_id AND w.mode='rw')) AS lists
 FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.message_id IN (SELECT value FROM json_each(?3)) AND (a.id=?1 OR lists) ORDER BY a.login_key`

// peopleReader is the role that decides which people this reader is shown. A connector needs
// iris.people to be shown any but its own person.
func (t *transaction) peopleReader() string {
	if t.connector != nil && !scopeHas(t.connector.scopes, ConnectorScopePeople) {
		return "connector"
	}
	return t.console.Role
}

// markPeople adds to each message, by its ID, the people it names and the reader's own mark.
// Other people's read marks are theirs, so they are not shown. A read without an account is
// nobody's, and is told nothing.
func (t *transaction) markPeople(messages map[string]map[string]any) error {
	if t.console == nil || len(messages) == 0 {
		return nil
	}
	ids, _ := json.Marshal(slices.Collect(maps.Keys(messages))) // strings always encode
	rows, err := t.rows(markedPeopleSQL, t.console.ID, t.peopleReader(), string(ids))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var message, account, username, display string
		var read sql.NullInt64
		var lists bool
		rows.Scan(&message, &account, &username, &display, &read, &lists)
		out := messages[message]
		if account == t.console.ID {
			out["to_you"] = map[string]any{"read_at": timestamp(read)}
		}
		if lists {
			people, _ := out["people"].([]map[string]any)
			out["people"] = append(people, map[string]any{"id": account, "username": username, "display_name": display})
		}
	}
	return rows.Err()
}

// threadPeopleSQL is the people named in each thread of the JSON array ?3, on the messages that
// repository view ?4 shows and the reader could list people for. Such a reader can read the
// message, so the account's own visibility needs no second check. Each thread lists at most ?5
// people, the first by login; a negative ?5 lists them all.
const threadPeopleSQL = `SELECT thread_id,id,username,display_name FROM (SELECT m.thread_id,a.id,a.username,a.display_name,
 ROW_NUMBER() OVER (PARTITION BY m.thread_id ORDER BY a.login_key) AS n
 FROM Message m JOIN PersonDelivery pd ON pd.message_id=m.id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE m.thread_id IN (SELECT value FROM json_each(?3))
 AND (?2='operator' OR (?2='member' AND EXISTS(SELECT 1 FROM ConsoleRepositoryAccess w WHERE w.account_id=?1 AND w.repository_id=m.repository_id AND w.mode='rw')))
 AND (?4='' OR m.repository_id=?4 OR EXISTS(SELECT 1 FROM Delivery dv JOIN Agent av ON av.id=dv.recipient_agent_id WHERE dv.message_id=m.id AND av.repository_id=?4))
 GROUP BY m.thread_id,a.id) WHERE ?5<0 OR n<=?5 ORDER BY thread_id,n`

// threadToYouSQL counts the reader's own deliveries in each thread. Like a read mark, it takes
// the repository view as the message's own repository, so what it counts is what marking reads.
const threadToYouSQL = `SELECT pd.thread_id,COUNT(*),SUM(pd.read_ms IS NULL)
 FROM PersonDelivery pd CROSS JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=?1 AND pd.thread_id IN (SELECT value FROM json_each(?2)) AND (?3='' OR m.repository_id=?3) GROUP BY pd.thread_id`

// threadsToYouSQL keeps the threads that hold mail to account ? in repository view ?, the same
// deliveries that threadToYouSQL counts.
const threadsToYouSQL = ` AND m.thread_id IN (SELECT m.thread_id
 FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=? AND (?='' OR m.repository_id=?))`

// threadsUnreadSQL keeps the threads whose row says that the account has something unread: mail to
// the reader or, unless the list holds only that, mail to the shared human address. Both parts count
// the deliveries that a row's to_you and unread count. CROSS JOIN makes SQLite start at the few
// unread deliveries, as in newestPersonMailSQL.
func (t *transaction) threadsUnreadSQL(r Request) (string, []any) {
	q := ` AND m.thread_id IN (SELECT pd.thread_id
 FROM PersonDelivery pd CROSS JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=? AND pd.read_ms IS NULL AND (?='' OR m.repository_id=?)`
	args := []any{t.console.ID, r.RepositoryID, r.RepositoryID}
	if !r.ToYou {
		human, humanArgs := t.repositoryVisibleSQL("a.repository_id")
		visible, visibleArgs := t.visibleIn("mu", r.RepositoryID)
		q += ` UNION ALL SELECT mu.thread_id FROM Agent a CROSS JOIN Delivery d ON d.recipient_agent_id=a.id CROSS JOIN Message mu ON mu.id=d.message_id
 WHERE a.client='human' AND d.acked=0 AND (?='' OR a.repository_id=?) AND ` + human + " AND " + visible
		args = append(append(append(args, r.RepositoryID, r.RepositoryID), humanArgs...), visibleArgs...)
	}
	return q + ")", args
}

// threadToYouMessages bounds the messages a filtered thread names one by one. Its count and
// unread say when there are more.
const threadToYouMessages = 32

// threadToYouMessagesSQL is the last stored of those deliveries in one thread: the clock can
// step back. CROSS JOIN makes it walk the reader's own from the newest and stop at the limit,
// however long the thread is.
const threadToYouMessagesSQL = `SELECT pd.message_id,pd.read_ms
 FROM PersonDelivery pd CROSS JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=?1 AND pd.thread_id=?2 AND (?3='' OR m.repository_id=?3) ORDER BY pd.rowid DESC LIMIT ?4`

// threadToYouList names the newest messages of one thread that are to the reader.
func (t *transaction) threadToYouList(thread, repo string) ([]map[string]any, error) {
	rows, err := t.rows(threadToYouMessagesSQL, t.console.ID, thread, repo, threadToYouMessages)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	messages := []map[string]any{}
	for rows.Next() {
		var message string
		var read sql.NullInt64
		rows.Scan(&message, &read)
		messages = append(messages, map[string]any{"message_id": message, "read_at": timestamp(read)})
	}
	return messages, rows.Err()
}

// markThreadPeople adds to each thread the people it names and how much of it is to the reader.
func (t *transaction) markThreadPeople(threads []map[string]any, r Request) error {
	if t.console == nil || len(threads) == 0 {
		return nil
	}
	byID := map[string]map[string]any{}
	for _, thread := range threads {
		byID[thread["id"].(string)] = thread
	}
	ids, _ := json.Marshal(slices.Collect(maps.Keys(byID))) // strings always encode
	// A connector's summary names at most 32 people and marks the row truncated, as it does its
	// participants and authors, so that one large thread cannot exceed the response cap.
	rows, err := t.rows(threadPeopleSQL, t.console.ID, t.peopleReader(), string(ids), r.RepositoryID, t.connectorListLimit(connectorThreadPeopleLimit))
	if err != nil {
		return err
	}
	defer func(rows *queryRows) { _ = rows.Close() }(rows)
	for rows.Next() {
		var id, account, username, display string
		rows.Scan(&id, &account, &username, &display)
		people, _ := byID[id]["people"].([]map[string]any)
		if t.connectorTruncated(byID[id], len(people)+1, connectorThreadPeopleLimit) {
			continue
		}
		byID[id]["people"] = append(people, map[string]any{"id": account, "username": username, "display_name": display})
	}
	if err = rows.Err(); err != nil {
		return err
	}
	rows, err = t.rows(threadToYouSQL, t.console.ID, string(ids), r.RepositoryID)
	if err != nil {
		return err
	}
	defer func(rows *queryRows) { _ = rows.Close() }(rows)
	for rows.Next() {
		var id string
		var count, unread int64
		rows.Scan(&id, &count, &unread)
		byID[id]["to_you"] = map[string]any{"count": count, "unread": unread}
	}
	if err = rows.Err(); err != nil || !r.ToYou {
		return err
	}
	for id, thread := range byID {
		toYou := thread["to_you"].(map[string]any)
		if toYou["messages"], err = t.threadToYouList(id, r.RepositoryID); err != nil {
			return err
		}
	}
	return nil
}

const toYouFromSQL = ` FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=? AND pd.read_ms IS NULL`

const unreadToYouSQL = `SELECT COUNT(*)` + toYouFromSQL

// Only an account names people, so the message always has an author. The newest is the last
// stored, because the clock can step back.
const newestToYouSQL = `SELECT m.id,m.thread_id,m.repository_id,m.sender_account_id,m.sender_username,m.sender_display_name,
 COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')` + toYouFromSQL + ` ORDER BY m.rowid DESC LIMIT 1`

// overviewToYou adds the reader's unread mail, apart from the shared human_unread and
// newest_mail, whose meaning an older console tab relies on.
func (t *transaction) overviewToYou(out map[string]any) error {
	if t.console == nil {
		return nil
	}
	var unread int
	if err := t.row(unreadToYouSQL, t.console.ID).Scan(&unread); err != nil {
		return err
	}
	out["unread_to_you"] = unread
	if unread == 0 {
		return nil
	}
	var message, thread, repo, account, username, display, correspondence, connector string
	if err := t.row(newestToYouSQL, t.console.ID).Scan(&message, &thread, &repo, &account, &username, &display, &correspondence, &connector); err != nil {
		return err
	}
	newest := map[string]any{"id": message, "thread_id": thread, "repository_id": repo}
	messageAttribution(account, username, display, correspondence, connector, newest)
	out["newest_to_you"] = newest
	return nil
}

// readToYouSQL finds the caller's own unread deliveries first, and looks at the message only for
// those, so someone else's message costs what a missing one does. Each + keeps SQLite from using
// an index on that column, which would read all of the caller's deliveries in the thread: it
// seeks the IDs given instead.
const readToYouSQL = `UPDATE PersonDelivery AS pd SET read_ms=?1
 WHERE pd.account_id=?2 AND +pd.read_ms IS NULL AND pd.message_id IN (SELECT value FROM json_each(?3)) AND +pd.thread_id=?4
 AND EXISTS(SELECT 1 FROM Message m JOIN ConsoleAccount a ON a.id=?2 AND ` + nameableSQL + ` WHERE m.id=pd.message_id AND (?5='' OR m.repository_id=?5))`

// shownMessages bounds the messages one action marks read.
const shownMessages = 100

// shownIDs are the messages a console showed and marks read, as json_each takes them.
func shownIDs(r Request) (string, error) {
	if len(r.MessageIDs) == 0 || len(r.MessageIDs) > shownMessages {
		return "", fail("bad_request", "provide 1 to 100 message_ids")
	}
	ids, _ := json.Marshal(r.MessageIDs) // strings always encode
	return string(ids), nil
}

// readToYou marks read the person's own mail among the messages their console or connector named,
// in one thread and repository view. It names each message, because no position in a thread says
// what was shown: a merge can put mail before it that was not. A named person adds no repository
// to a message, so the view that marks it is the message's own repository or none. An ID that is
// not the person's to mark changes nothing, and is not pointed out. Reading a thread and readThread
// leave this mail unread; a connector needs iris.mark_read (ADR 053).
func (t *transaction) readToYou(r Request) (map[string]any, error) {
	ids, err := shownIDs(r)
	if err != nil {
		return nil, err
	}
	if err = t.chargeConnectorWrite("mark-read", connectorMarkReadLimit); err != nil {
		return nil, err
	}
	result, err := t.exec(readToYouSQL, t.s.clock.Now().UnixMilli(), t.console.ID, ids, r.Key, r.RepositoryID)
	if err != nil {
		return nil, err
	}
	if t.connector != nil {
		if err = t.consoleAction(t.console.ID, t.console.ID, "ui_read_to_you"); err != nil {
			return nil, err
		}
	}
	n, _ := result.RowsAffected() // modernc's sqlite always reports it
	return map[string]any{"read": n}, nil
}

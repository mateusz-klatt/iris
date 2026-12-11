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
// message, so the account's own visibility needs no second check.
const threadPeopleSQL = `SELECT m.thread_id,a.id,a.username,a.display_name
 FROM Message m JOIN PersonDelivery pd ON pd.message_id=m.id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE m.thread_id IN (SELECT value FROM json_each(?3))
 AND (?2='operator' OR (?2='member' AND EXISTS(SELECT 1 FROM ConsoleRepositoryAccess w WHERE w.account_id=?1 AND w.repository_id=m.repository_id AND w.mode='rw')))
 AND (?4='' OR m.repository_id=?4 OR EXISTS(SELECT 1 FROM Delivery dv JOIN Agent av ON av.id=dv.recipient_agent_id WHERE dv.message_id=m.id AND av.repository_id=?4))
 GROUP BY m.thread_id,a.id ORDER BY a.login_key`

// threadToYouSQL counts the reader's own deliveries in each thread. Like a read mark, it takes
// the repository view as the message's own repository, so what it counts is what marking reads.
const threadToYouSQL = `SELECT m.thread_id,COUNT(*),SUM(pd.read_ms IS NULL)
 FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=?1 AND m.thread_id IN (SELECT value FROM json_each(?2)) AND (?3='' OR m.repository_id=?3) GROUP BY m.thread_id`

// threadsToYouSQL keeps the threads that hold mail to account ? in repository view ?, the same
// deliveries that threadToYouSQL counts.
const threadsToYouSQL = ` AND m.thread_id IN (SELECT m.thread_id
 FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=? AND (?='' OR m.repository_id=?))`

// threadToYouMessages bounds the messages a filtered thread names one by one. Its count and
// unread say when there are more.
const threadToYouMessages = 32

// threadToYouMessagesSQL is the newest of those deliveries in each thread, as stored.
const threadToYouMessagesSQL = `SELECT thread_id,id,read_ms FROM (SELECT m.thread_id,m.id,pd.read_ms,m.rowid AS stored,
 ROW_NUMBER() OVER (PARTITION BY m.thread_id ORDER BY m.rowid DESC) AS place
 FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.account_id=?1 AND m.thread_id IN (SELECT value FROM json_each(?2)) AND (?3='' OR m.repository_id=?3))
 WHERE place<=?4 ORDER BY stored DESC`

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
	rows, err := t.rows(threadPeopleSQL, t.console.ID, t.peopleReader(), string(ids), r.RepositoryID)
	if err != nil {
		return err
	}
	defer func(rows *queryRows) { _ = rows.Close() }(rows)
	for rows.Next() {
		var id, account, username, display string
		rows.Scan(&id, &account, &username, &display)
		people, _ := byID[id]["people"].([]map[string]any)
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
	rows, err = t.rows(threadToYouMessagesSQL, t.console.ID, string(ids), r.RepositoryID, threadToYouMessages)
	if err != nil {
		return err
	}
	defer func(rows *queryRows) { _ = rows.Close() }(rows)
	for rows.Next() {
		var id, message string
		var read sql.NullInt64
		rows.Scan(&id, &message, &read)
		toYou := byID[id]["to_you"].(map[string]any)
		messages, _ := toYou["messages"].([]map[string]any)
		toYou["messages"] = append(messages, map[string]any{"message_id": message, "read_at": timestamp(read)})
	}
	return rows.Err()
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

// shownMessageSQL finds message ?4 of thread ?5, if account ?2 of role ?3 can read it and
// repository view ?1 shows it: its own repository, or a recipient's (ADR 004).
const shownMessageSQL = `SELECT m.rowid FROM Message m WHERE m.id=?4 AND m.thread_id=?5
 AND (?1='' OR m.repository_id=?1 OR EXISTS(SELECT 1 FROM Delivery dv JOIN Agent av ON av.id=dv.recipient_agent_id WHERE dv.message_id=m.id AND av.repository_id=?1))
 AND (?3='operator' OR EXISTS(SELECT 1 FROM ConsoleRepositoryAccess g WHERE g.account_id=?2 AND g.mode IN ('ro','rw')
  AND (g.repository_id=m.repository_id OR g.repository_id IN (SELECT av.repository_id FROM Delivery dv JOIN Agent av ON av.id=dv.recipient_agent_id WHERE dv.message_id=m.id))))`

const readToYouSQL = `UPDATE PersonDelivery SET read_ms=?1 WHERE account_id=?2 AND read_ms IS NULL AND message_id IN
 (SELECT m.id FROM Message m JOIN ConsoleAccount a ON a.id=?2 AND ` + nameableSQL + `
 WHERE m.thread_id=?3 AND m.rowid<=?4 AND (?5='' OR m.repository_id=?5))`

// readToYou marks the person's own mail in one thread and repository view as read, through the
// last message the console showed, in the order the hub stored them. A named person adds no
// repository to a message, so the view that marks it is the message's own repository or none.
// Nothing else marks it: not reading it, not readThread and not a connector.
func (t *transaction) readToYou(r Request) (map[string]any, error) {
	var last int64
	if err := t.row(shownMessageSQL, r.RepositoryID, t.console.ID, t.console.Role, r.LastMessageID, r.Key).Scan(&last); err != nil {
		return nil, missing(err, "unknown message in thread")
	}
	result, err := t.exec(readToYouSQL, t.s.clock.Now().UnixMilli(), t.console.ID, r.Key, last, r.RepositoryID)
	if err != nil {
		return nil, err
	}
	n, _ := result.RowsAffected() // modernc's sqlite always reports it
	return map[string]any{"read": n}, nil
}

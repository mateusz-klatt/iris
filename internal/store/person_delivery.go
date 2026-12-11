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
 ?2='operator' OR EXISTS(SELECT 1 FROM ConsoleRepositoryAccess w WHERE w.account_id=?1 AND w.repository_id=m.repository_id AND w.mode='rw') AS lists
 FROM PersonDelivery pd JOIN Message m ON m.id=pd.message_id JOIN ConsoleAccount a ON a.id=pd.account_id AND ` + nameableSQL + `
 WHERE pd.message_id IN (SELECT value FROM json_each(?3)) AND (a.id=?1 OR lists) ORDER BY a.login_key`

// hidesPeople is whether this reader is told nothing about named people. A connector needs
// iris.people for that, which no grant holds yet, and a read without an account is nobody's.
func (t *transaction) hidesPeople() bool { return t.console == nil || t.connector != nil }

// markPeople adds to each message, by its ID, the people it names and the reader's own mark.
// Other people's read marks are theirs, so they are not shown.
func (t *transaction) markPeople(messages map[string]map[string]any) error {
	if t.hidesPeople() || len(messages) == 0 {
		return nil
	}
	ids, _ := json.Marshal(slices.Collect(maps.Keys(messages))) // strings always encode
	rows, err := t.rows(markedPeopleSQL, t.console.ID, t.console.Role, string(ids))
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

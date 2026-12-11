package store

import (
	"encoding/base64"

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

package store

import (
	"fmt"

	"github.com/mateusz-klatt/iris/internal/budget"
	"github.com/mateusz-klatt/iris/internal/display"
	"golang.org/x/text/cases"
	"golang.org/x/text/unicode/norm"
)

// pathKey is what claims compare. path stays as written, for display. A folded key is the
// Unicode canonical caseless match, because APFS treats far more names as equal than
// strings.EqualFold does: ß and SS, ligatures, and NFC and NFD forms of one name.
func pathKey(p, policy string) string {
	if policy != "folded" {
		return p
	}
	return norm.NFD.String(cases.Fold().String(norm.NFD.String(p)))
}

// rekeyRepository follows a change of case policy.
func (t *transaction) rekeyRepository(repo string) error {
	if err := t.rekey("c.repository_id=?", repo); err != nil {
		return err
	}
	// A waiter's key follows the old case policy. Dropping it costs one wake, at most.
	_, err := t.exec("DELETE FROM Waiter WHERE repository_id=?", repo)
	return err
}

// fillMissingKeys runs at every start, not only at the migration: a binary from before the
// key writes claims without one if the hub is rolled back, and an empty key on a prefix claim
// would read as repository-wide. Only a repository-wide claim really has an empty path.
func (t *transaction) fillMissingKeys() error {
	return t.rekey("c.path_key='' AND c.path<>''")
}

// rekey recomputes keys. Revoked claims are included because recovery reads the same rows.
func (t *transaction) rekey(where string, args ...any) error {
	rows, err := t.rows("SELECT c.fence,c.path,r.case_policy FROM Claim c JOIN Repository r ON r.id=c.repository_id WHERE "+where, args...)
	if err != nil {
		return err
	}
	type entry struct {
		fence int64
		key   string
	}
	var entries []entry
	for rows.Next() {
		var e entry
		var p, policy string
		rows.Scan(&e.fence, &p, &policy)
		e.key = pathKey(p, policy)
		entries = append(entries, e)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, e := range entries {
		if _, err = t.exec("UPDATE Claim SET path_key=? WHERE fence=?", e.key, e.fence); err != nil {
			return err
		}
	}
	return nil
}

// heldBy names both spellings when they differ, so that a refused agent can see why a path
// it did not write the same way is taken. The refused model reads it, and a path from git
// can hold a newline, so each value is escaped onto one line. Each is also cut short, so a very
// long path cannot push the holder's name out of a message that has a limit.
func heldBy(c map[string]any) string {
	path, holder, claimed := inlineShort(c["path"]), inlineShort(c["holder"]), inlineShort(c["claimed_path"])
	if c["path"] == c["claimed_path"] {
		return fmt.Sprintf("%s is held by %s", path, holder)
	}
	return fmt.Sprintf("%s is held by %s as %s", path, holder, claimed)
}

// inlineShort is a value as a message names it: on one line and at most guardStringBudget bytes
// inside a JSON string. It counts the text as written, because one DEL byte becomes an escape of
// seven. A cut falls between two characters of the value, so no escape is left half written.
func inlineShort(v any) string {
	const mark = "…"
	s := fmt.Sprint(v)
	used, end := 0, 0
	for i, r := range s {
		if used <= guardStringBudget-budget.Encoded(mark) {
			end = i
		}
		if used += budget.Encoded(display.Inline(string(r))); used > guardStringBudget {
			return display.Inline(s[:end]) + mark
		}
	}
	return display.Inline(s)
}

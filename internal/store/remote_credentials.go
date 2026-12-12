package store

import (
	"regexp"
	"slices"
	"strconv"
	"strings"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

func (r Request) withoutRemoteCredentials() (Request, bool) {
	remote := gitinfo.StripRemoteCredentials(r.RemoteURL)
	changed := remote != r.RemoteURL
	r.RemoteURL = remote
	if r.Checkout != nil {
		if remote := gitinfo.StripRemoteCredentials(r.Checkout.RemoteURL); remote != r.Checkout.RemoteURL {
			checkout := *r.Checkout
			checkout.RemoteURL = remote
			r.Checkout, changed = &checkout, true
		}
	}
	copied := false
	for i, group := range r.Groups {
		if remote := gitinfo.StripRemoteCredentials(group.RemoteURL); remote != group.RemoteURL {
			if !copied {
				r.Groups, copied = slices.Clone(r.Groups), true
			}
			r.Groups[i].RemoteURL, changed = remote, true
		}
	}
	return r, changed
}

// The first three fields are Go-quoted host and path strings. Keep their exact
// spelling so an older hub can still look up the cleaned alias.
var checkoutPrefix = regexp.MustCompile(`^checkout:(?:"(?:[^"\\]|\\.)*":){3}`)

func cleanRepositoryAlias(alias string) string {
	prefix := checkoutPrefix.FindString(alias)
	field := alias[len(prefix):]
	if strings.HasPrefix(field, `"literal:`) {
		literal, _ := strconv.Unquote(field) // a damaged quoted field supplies no remote
		remote := strings.TrimPrefix(literal, "literal:")
		return prefix + strconv.Quote("literal:"+gitinfo.StripRemoteCredentials(remote))
	}
	return alias
}

// cleanStoredRemotes runs before startup commits or opens for requests. The
// alias key includes repository_id, so REPLACE only coalesces duplicate
// spellings within one repository. A collision across repositories stays
// ambiguous and cannot silently move an Execution or claim.
func (t *transaction) cleanStoredRemotes() error {
	for _, field := range []struct {
		read, write string
		clean       func(string) string
	}{
		{"SELECT rowid,alias FROM RepositoryAlias WHERE alias GLOB 'checkout:*@*'",
			"UPDATE OR REPLACE RepositoryAlias SET alias=? WHERE rowid=?", cleanRepositoryAlias},
		{"SELECT rowid,remote_url FROM WorktreeAlias WHERE instr(remote_url,'@')>0",
			"UPDATE WorktreeAlias SET remote_url=? WHERE rowid=?", gitinfo.StripRemoteCredentials},
		{`SELECT rowid,name FROM Repository WHERE instr(name,'@')>0 AND NOT EXISTS
            (SELECT 1 FROM RepositoryAlias WHERE repository_id=Repository.id AND alias GLOB 'outside:*')`,
			"UPDATE Repository SET name=? WHERE rowid=?", cleanRepositoryName},
		{`SELECT rowid,result_json FROM Operation WHERE key GLOB 'touch_files:*'
            AND instr(result_json,' in repository ')>0 AND instr(result_json,'@')>0`,
			"UPDATE Operation SET result_json=? WHERE rowid=?", cleanCachedGroupedRefusal},
	} {
		rows, err := t.rows(field.read)
		if err != nil {
			return err
		}
		type change struct {
			id    int64
			value string
		}
		var changes []change
		for rows.Next() {
			var id int64
			var value string
			rows.Scan(&id, &value)
			if clean := field.clean(value); clean != value {
				changes = append(changes, change{id, clean})
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return err
		}
		for _, change := range changes {
			if _, err := t.exec(field.write, change.value, change.id); err != nil {
				return err
			}
		}
	}
	return nil
}

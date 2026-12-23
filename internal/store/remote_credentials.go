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
const quotedCheckoutField = `"(?:[^"\\]|\\.)*"`

var checkoutPrefix = regexp.MustCompile(`^checkout:` + quotedCheckoutField + `:(` + quotedCheckoutField + `):(` + quotedCheckoutField + `):`)

func cleanRepositoryAlias(alias string) string {
	prefix := checkoutPrefix.FindString(alias)
	field := alias[len(prefix):]
	if !strings.HasPrefix(field, `"literal:`) && !strings.HasPrefix(field, `"remote:`) {
		return alias
	}
	value, _ := strconv.Unquote(field) // a damaged quoted field supplies no remote
	kind, remote, _ := strings.Cut(value, ":")
	if remote = gitinfo.StripRemoteCredentials(remote); remote == "" {
		kind = "literal" // as checkoutRepositoryAlias records an absent remote
	}
	return prefix + strconv.Quote(kind+":"+remote)
}

// cleanStoredRemotes runs before startup commits or opens for requests. The
// alias key includes repository_id, so REPLACE only coalesces duplicate
// spellings within one repository. A collision across repositories stays
// ambiguous and cannot silently move an Execution or claim.
func (t *transaction) cleanStoredRemotes() error {
	// Evidence can include a remote that is about to be cleaned, so the name
	// check uses the same credential removal as an incoming registration.
	renamed, err := t.cleanStoredRepositoryNames()
	if err != nil {
		return err
	}
	type remoteField struct {
		read, write string
		clean       func(string) string
	}
	fields := []remoteField{
		{"SELECT rowid,alias FROM RepositoryAlias WHERE alias GLOB 'checkout:*'",
			"UPDATE OR REPLACE RepositoryAlias SET alias=? WHERE rowid=?", cleanRepositoryAlias},
		// A shared alias is a host and a path, which hold no userinfo. One that cleaning changes
		// was made from a remote that now counts as absent, and an absent remote has no such alias.
		{"SELECT rowid,substr(alias,8) FROM RepositoryAlias WHERE alias GLOB 'remote:*'",
			"DELETE FROM RepositoryAlias WHERE rowid=?2", gitinfo.StripRemoteCredentials},
		{"SELECT rowid,remote_url FROM WorktreeAlias",
			"UPDATE WorktreeAlias SET remote_url=? WHERE rowid=?", gitinfo.StripRemoteCredentials},
	}
	if len(renamed) > 0 {
		fields = append(fields, remoteField{
			`SELECT rowid,result_json FROM Operation WHERE key GLOB 'touch_files:*'
				AND instr(result_json,' in repository ')>0 AND instr(result_json,'@')>0`,
			"UPDATE Operation SET result_json=? WHERE rowid=?",
			func(raw string) string { return cleanCachedGroupedRefusal(raw, renamed) },
		})
	}
	for _, field := range fields {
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

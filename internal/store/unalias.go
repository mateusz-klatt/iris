package store

import (
	"fmt"
	"regexp"
	"slices"
	"strings"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

// unalias removes exact alias mappings from one repository: the owner's repair for aliases a
// repository learned from another checkout, a submodule or another project (ADR 032). It
// removes only that repository's mapping of each alias, never another repository's mapping of
// the same spelling. A dry run reports the same answer and changes nothing.
func (t *transaction) unalias(r Request) (map[string]any, error) {
	if r.RepositoryID == "" || len(r.Aliases) == 0 {
		return nil, fail("bad_request", "repository_id and aliases are required")
	}
	var known int
	if err := t.row("SELECT COUNT(*) FROM Repository WHERE id=?", r.RepositoryID).Scan(&known); err != nil {
		return nil, err
	}
	if known == 0 {
		return nil, fail("not_found", "unknown repository")
	}
	for _, alias := range r.Aliases {
		if strings.HasPrefix(alias, outsidePrefix) {
			return nil, fail("conflict", "the marker of a host's context of sessions outside git cannot be removed (ADR 034)")
		}
	}
	removed, absent := []string{}, []string{}
	seen := map[string]bool{}
	for i, alias := range r.Aliases {
		alias = cleanRepositoryAlias(alias)
		if seen[alias] {
			continue
		}
		seen[alias] = true
		var held int
		if err := t.row("SELECT COUNT(*) FROM RepositoryAlias WHERE alias=? AND repository_id=?", alias, r.RepositoryID).Scan(&held); err != nil {
			return nil, err
		}
		if held == 0 {
			absent = append(absent, shownAlias(alias, i+1))
			continue
		}
		removed = append(removed, shownAlias(alias, i+1))
		if !r.DryRun {
			if _, err := t.exec("DELETE FROM RepositoryAlias WHERE alias=? AND repository_id=?", alias, r.RepositoryID); err != nil {
				return nil, err
			}
		}
	}
	return map[string]any{"repository_id": r.RepositoryID, "dry_run": r.DryRun, "removed": removed, "absent": absent}, nil
}

// Only in the form that Iris writes is it clear where the paths end and the remote begins, which
// cleanRepositoryAlias has cleaned. A host ID can contain an @, but no colon and no backslash.
var ownCheckout = regexp.MustCompile(`^checkout:"[^":\\]*":(` + quotedCheckoutField + `):(` + quotedCheckoutField + `):"(?:literal|remote):`)

// webDAVPort is what Windows puts after a server's name for a share that it reaches over HTTPS or
// another port, as in \\server@SSL@8443\share. Behind a host ID, that reads like a login name. Behind
// what typedAddress matches, it can be one, as in https://token@ssl/repo.
var (
	webDAVPort   = regexp.MustCompile(`^[^:/]+://[^:/@]+(@(?i:SSL(?:@[0-9]+)?|[0-9]+))(?:/|$)`)
	typedAddress = regexp.MustCompile(`^(?i:https?|ssh|git|ftps?|file|svn|[^:]*\+[^:]*):`)
)

// shownAlias repeats an alias without a credential that someone typed into it or that an older
// version stored. Paths and addresses may contain an @. An alias that can't be repeated is named by
// its number in the request.
func shownAlias(alias string, number int) string {
	switch kind, value, _ := strings.Cut(alias, ":"); kind {
	case "local", "gitdir":
		if port := webDAVPort.FindStringSubmatchIndex(value); port != nil && !typedAddress.MatchString(value) && !holdsCredential(value[:port[2]]+value[port[3]:]) {
			return alias
		}
		fallthrough
	case "root", "isolated", "remote":
		return strings.TrimSuffix(alias, value) + gitinfo.StripRemoteCredentials(value)
	case "checkout":
		fields := ownCheckout.FindStringSubmatch(alias)
		if fields == nil || slices.ContainsFunc(fields[1:], holdsCredential) {
			return fmt.Sprintf("checkout:(malformed, alias %d)", number)
		}
		return alias
	}
	return gitinfo.StripRemoteCredentials(alias)
}

func holdsCredential(text string) bool { return gitinfo.StripRemoteCredentials(text) != text }

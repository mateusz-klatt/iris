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
	if err := t.row("SELECT COUNT(*) FROM Repository WHERE id=? AND "+notResources("id"), r.RepositoryID).Scan(&known); err != nil {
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
		_, value, _ := strings.Cut(alias, ":")
		host, _, _ := strings.Cut(value, ":")
		var held int
		var knownHost bool
		if err := t.row("SELECT COUNT(*),EXISTS(SELECT 1 FROM Agent WHERE host=?) FROM RepositoryAlias WHERE alias=? AND repository_id=?", host, alias, r.RepositoryID).Scan(&held, &knownHost); err != nil {
			return nil, err
		}
		shown := shownAlias(alias, i+1, knownHost)
		if held == 0 {
			absent = append(absent, shown)
			continue
		}
		removed = append(removed, shown)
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

// ownClone is the form of cloneAliases: a host, a path and the address of the origin.
var ownClone = regexp.MustCompile(`^clone:"[^":\\]*":(` + quotedCheckoutField + `):(` + quotedCheckoutField + `)$`)

// webDAVPort is what Windows puts after a server's name for a share that it reaches over HTTPS or
// another port, as in \\server@SSL@8443\share. Behind a host ID, that reads like a login name.
var webDAVPort = regexp.MustCompile(`^[^:/]+://[^:/@]+(@(?i:SSL(?:@[0-9]+)?|[0-9]+))(?:/|$)`)

// shownAlias repeats an alias without a credential that someone typed into it or that an older
// version stored. Paths and addresses may contain an @. An alias that can't be repeated is named by
// its number in the request.
//
// Iris writes the path of a checkout only behind a host that has an agent. Behind any other name,
// what looks like a share can be an address with a token, as in https://token@ssl/repo.
func shownAlias(alias string, number int, knownHost bool) string {
	switch kind, value, _ := strings.Cut(alias, ":"); kind {
	case "local", "gitdir":
		if port := webDAVPort.FindStringSubmatchIndex(value); port != nil && knownHost && !holdsCredential(value[:port[2]]+value[port[3]:]) {
			return alias
		}
		fallthrough
	case "root", "isolated", "remote":
		return strings.TrimSuffix(alias, value) + gitinfo.StripRemoteCredentials(value)
	case "checkout", "clone":
		form := ownCheckout
		if kind == "clone" {
			form = ownClone
		}
		fields := form.FindStringSubmatch(alias)
		if fields == nil || slices.ContainsFunc(fields[1:], holdsCredential) {
			return fmt.Sprintf("%s:(malformed, alias %d)", kind, number)
		}
		return alias
	}
	return gitinfo.StripRemoteCredentials(alias)
}

func holdsCredential(text string) bool { return gitinfo.StripRemoteCredentials(text) != text }

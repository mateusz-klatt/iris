package store

import (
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
	for _, alias := range r.Aliases {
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
			absent = append(absent, shownAlias(alias))
			continue
		}
		removed = append(removed, alias)
		if !r.DryRun {
			if _, err := t.exec("DELETE FROM RepositoryAlias WHERE alias=? AND repository_id=?", alias, r.RepositoryID); err != nil {
				return nil, err
			}
		}
	}
	return map[string]any{"repository_id": r.RepositoryID, "dry_run": r.DryRun, "removed": removed, "absent": absent}, nil
}

// shownAlias repeats an alias that no repository has, without a credential typed into it.
func shownAlias(alias string) string {
	switch kind, value, _ := strings.Cut(alias, ":"); kind {
	case "local", "gitdir", "root", "isolated":
		return alias // paths and ids, which may contain an @
	case "remote":
		return "remote:" + gitinfo.StripRemoteCredentials(value)
	case "checkout":
		if checkoutPrefix.MatchString(alias) || !strings.Contains(alias, "@") {
			return alias // cleanRepositoryAlias has cleaned the remote in it
		}
		return "checkout:(malformed)"
	}
	return gitinfo.StripRemoteCredentials(alias)
}

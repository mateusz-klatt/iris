package store

import (
	"database/sql"
	"fmt"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/display"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

// ClaimGroup is the paths of one tool call that lie in one checkout, relative to that
// checkout's worktree, with what the hook read of the checkout (ADR 033).
type ClaimGroup struct {
	Worktree   string `json:"worktree"`
	WorktreeID string `json:"worktree_id,omitempty"`
	CommonDir  string `json:"common_dir,omitempty"`
	RemoteURL  string `json:"remote_url,omitempty"`
	// OriginFolder is where the checkout was cloned from, if that is a folder on the same host (#986).
	OriginFolder string `json:"origin_folder,omitempty"`
	RootCommit   string `json:"root_commit,omitempty"`
	// Branch is the checkout's branch when the client observed one. An older client
	// omits it; the claim then says the branch is unknown rather than borrowing the
	// session's branch (ADR 037).
	Branch string      `json:"branch,omitempty"`
	Paths  []string    `json:"paths"`
	Claims []ClaimSpec `json:"claims,omitempty"`
	// Prefix is where an explicit claim's checkout lies in the session's worktree; the claim's path
	// is relative to the session's repository and starts with it.
	Prefix string `json:"prefix,omitempty"`
}

// checkout is g's checkout on host, as a registration from there would describe it.
func (g ClaimGroup) checkout(host string) Request {
	return Request{Host: host, Cwd: g.Worktree, Worktree: g.Worktree, WorktreeID: g.WorktreeID, CommonDir: g.CommonDir, RemoteURL: g.RemoteURL, OriginFolder: g.OriginFolder, RootCommit: g.RootCommit}
}

// pathPlan is one exact path a place will grant, with the checkout it was read
// from. A duplicate whose checkouts do not agree has an empty location, so the
// one repository-scoped claim does not wear the first checkout.
type pathPlan struct {
	path string
	loc  claimLocation
}

// filePlace is one repository's share of a grouped touch. Under repository the
// share is the whole repository, and each path keeps its own checkout. Under
// worktree the share is one checkout.
type filePlace struct {
	repo, policy, action string
	scope                string
	loc                  claimLocation
	grants               []pathPlan
	byPath               map[string]int
	ignored              []string
	reuse                map[string]claim
	advisories           []map[string]any
}

// touchFiles is touch for a tool call whose paths are grouped by the checkout each file lies in
// (ADR 033). Every group is placed in its own repository, and the whole call is still one
// transaction: every missing claim is granted, or, on any conflict, none is.
func (t *transaction) touchFiles(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if e.Outside {
		return nil, noClaims()
	}
	if r.ToolCallID == "" {
		return nil, fail("bad_request", "tool_call_id is required")
	}
	if len(r.Groups) == 0 {
		return nil, fail("bad_request", "at least one group is required")
	}
	if err = t.requireGroups(e, r.Groups...); err != nil {
		return nil, err
	}
	key := "touch_files:" + r.ToolCallID
	cached, found, err := t.cached(e, key, "touch_files", r)
	if isKeyReused(err) {
		return t.reusedGroupedTouch(e, r.Groups, err)
	}
	if err != nil {
		return nil, err
	}
	if found {
		return t.replayGroupedTouch(e, cached)
	}
	var places []*filePlace
	byPlace := map[string]*filePlace{}
	scopeOf := map[string]string{}
	unclaimed := []string{}
	seen := map[string]bool{}
	for _, g := range r.Groups {
		repo, worktree, err := t.fileRepository(e, g)
		if err != nil {
			return nil, err
		}
		if repo == "" {
			unclaimed = append(unclaimed, g.Worktree)
			continue
		}
		scope, ok := scopeOf[repo]
		if !ok {
			scope, err = t.claimScope(repo)
			if err != nil {
				return nil, err
			}
			scopeOf[repo] = scope
		}
		// The group's own checkout, not the session's. fileRepository folds an alias
		// to the path this host first named and returns that path in display form.
		// An omitted WorktreeID has no key, and that claim stays repository-wide.
		// The branch is the group's, or unknown when an older client left it out.
		loc := claimLocation{path: worktree, branch: g.Branch}
		if g.WorktreeID != "" {
			// The session's own checkout records the key on the Execution too, so a
			// later shell release names the same checkout as this grant.
			loc.key, err = t.adoptExecutionKey(&e, worktree, g.WorktreeID)
			if err != nil {
				return nil, err
			}
		}
		// This edit shows the branch of every other claim in the checkout too.
		if err = t.observeBranch(e.Host, loc.key, "", loc.path, g.Branch); err != nil {
			return nil, err
		}
		// Under repository, equal paths across groups stay one claim. Under worktree,
		// /wt1, /wt2 and a submodule of the same path are different claims.
		id := repo
		seenKey := repo + "\x00"
		if scope == "worktree" {
			id += "\x00" + loc.key
			seenKey = id + "\x00"
		}
		p := byPlace[id]
		if p == nil {
			policy, action, err := t.policy(repo)
			if err != nil {
				return nil, err
			}
			p = &filePlace{repo: repo, policy: policy, action: action, scope: scope, loc: loc, byPath: map[string]int{}, reuse: map[string]claim{}}
			byPlace[id] = p
			places = append(places, p)
		}
		for _, raw := range g.Paths {
			if err := refuseControl(raw); err != nil {
				return nil, err
			}
			clean, err := cleanPath(raw, false)
			if err != nil {
				return nil, err
			}
			k := pathKey(clean, p.policy)
			if seen[seenKey+k] {
				// The same path in two checkouts is one claim under repository.
				// The checkouts disagree, so the claim stays repository-wide
				// instead of keeping the first group's key. After opt-in that
				// key would make the second checkout look exempt.
				if i, ok := p.byPath[k]; ok && p.scope != "worktree" && !sameProvenance(p.grants[i].loc, loc) {
					p.grants[i].loc = ambiguousLocation()
				}
				continue
			}
			seen[seenKey+k] = true
			if defaultIgnored(k) {
				p.ignored = append(p.ignored, clean)
			} else {
				p.byPath[k] = len(p.grants)
				p.grants = append(p.grants, pathPlan{path: clean, loc: loc})
			}
		}
	}
	if len(seen) == 0 && len(unclaimed) == 0 {
		return nil, fail("bad_request", "at least one path is required")
	}
	conflicts := []map[string]any{}
	action := "allow"
	for _, p := range places {
		found, err := t.fileConflicts(e, p, &conflicts)
		if err != nil {
			return nil, err
		}
		if found {
			action = stricter(action, p.action)
		}
	}
	// Planned grants are not rows yet. A real conflict already denies the
	// whole call, so the pair scan is not required for that answer. Repository
	// scope has folded each path to one grant. What remains is a worktree
	// scope whose grants may share a fence or an exempt pair.
	if action != "deny" {
		if act := plannedOverlap(e.WorktreeKey, places, &conflicts); act != "" {
			action = stricter(action, act)
		}
	}
	ignored := []map[string]any{}
	for _, p := range places {
		for _, path := range p.ignored {
			item := map[string]any{"repository_id": p.repo, "path": path}
			if p.scope == "worktree" {
				item["claim_scope"], item["worktree_key"] = p.scope, p.loc.key
			}
			ignored = append(ignored, item)
		}
	}
	out := map[string]any{"action": "allow", "granted": []map[string]any{}, "ignored": ignored, "conflicts": conflicts, "unclaimed": unclaimed, "message": ""}
	var notes []string
	if len(ignored) > 0 {
		notes = append(notes, "Iris: ignored paths are advisory only and did not take automatic claims.")
	}
	if len(conflicts) > 0 {
		if action == "ask" && e.Client != "claude" {
			action = "deny"
		}
		out["action"] = action
		c := conflicts[0]
		place, err := t.elsewhere(e, c)
		if err != nil {
			return nil, err
		}
		text := groupedConflictText(c, place)
		text += " Do not bypass this with a shell command."
		if action == "deny" {
			text += " Ask the human if you need help resolving this conflict."
		}
		notes = append([]string{text}, notes...)
		// No paths are granted on any conflict, even when policy permits proceeding.
		// An advisory on another path does not split or weaken that refusal.
	} else {
		if out["granted"], err = t.grantFiles(e, places); err != nil {
			return nil, err
		}
		var advisories []map[string]any
		for _, p := range places {
			advisories = append(advisories, p.advisories...)
		}
		if len(advisories) > 0 {
			out["advisories"] = advisories
			notes = append([]string{advisoryMessage(advisories)}, notes...)
		}
	}
	for _, w := range unclaimed {
		notes = append(notes, fmt.Sprintf("Iris: the hub cannot tell which repository %s belongs to, so its paths were not claimed; ask the owner to repair the split with iris admin merge.", display.Inline(w)))
	}
	out["message"] = strings.Join(notes, " ")
	if out["attention"], err = t.attention(e); err != nil {
		return nil, err
	}
	if err = t.remember(e, key, "touch_files", r, out); err != nil {
		return nil, err
	}
	return out, nil
}

// fileRepository places one group's checkout and returns the display path to store.
// The Execution's own worktree is its repository. Another checkout is resolved by the
// registration rules (D11, ADR 012), never from the session. One that matches no
// repository allocates one, as a session started there would, so a later session in
// that checkout meets the claim. An ambiguous one answers "": allocating there could
// only add one more candidate (ADR 032).
//
// The path is the one this host first named for the directory, then the display form:
// slashes, no trailing separator, and an upper-case Windows drive letter. A later
// spelling of the same directory, including a different case, does not replace it.
// The comparison that places the checkout still uses the alias path, not the display form.
func (t *transaction) fileRepository(e execution, g ClaimGroup) (string, string, error) {
	if g.Worktree == "" {
		return "", "", fail("bad_request", "every group needs its worktree")
	}
	r := g.checkout(e.Host)
	if err := t.canonicalWorktree(&r); err != nil {
		return "", "", err
	}
	shown := canonicalDisplayPath(r.Worktree)
	if sameWorktree(r.Worktree, e.Worktree) {
		// The Execution's checkout still has to be the history its repository records, as a
		// registration from there checks: an event from elsewhere did not check it.
		var root string
		if err := t.row("SELECT root_commit FROM Repository WHERE id=?", e.Repo).Scan(&root); err != nil {
			return "", "", err
		}
		if root != "" && r.RootCommit != "" && root != r.RootCommit {
			return "", "", fail("conflict", "this active Execution belongs to another repository history; end the session or ask the owner to repair the split with iris admin merge")
		}
		// It is the Execution's own worktree, so its repository learns from it as a registration
		// from there would (ADR 032), without redirecting any checkout continuity.
		_, err := t.rememberRepository(r, e.Repo)
		return e.Repo, shown, err
	}
	repo, ambiguous, err := t.resolveRepository(r)
	if err == nil {
		// requireGroups asked before the call placed anything. A group before this one can have
		// stored another path for this worktree ID since.
		err = t.scope.requireWrite(repo)
	}
	if err != nil || (repo == "" && ambiguous) {
		return "", "", err
	}
	if repo == "" {
		repo, err = t.repository(r)
		return repo, shown, err
	}
	return repo, shown, t.adoptRepository(r, repo)
}

// fileConflicts adds every conflict of p's paths to conflicts, and records that e waits for
// each conflicting path in p's repository. It reports whether p had one.
func (t *transaction) fileConflicts(e execution, p *filePlace, conflicts *[]map[string]any) (bool, error) {
	cs, err := t.claimRows(p.repo)
	if err != nil {
		return false, err
	}
	found := false
	type checked struct {
		path, key string
		claim     bool
	}
	var paths []checked
	for _, g := range p.grants {
		paths = append(paths, checked{g.path, g.loc.key, true})
	}
	// Ignored paths take no automatic claim, but another session's explicit claim on one
	// still applies (D10), so every requested path is checked for conflicts.
	for _, path := range p.ignored {
		paths = append(paths, checked{path, p.loc.key, false})
	}
	for _, item := range paths {
		k := pathKey(item.path, p.policy)
		for _, c := range cs {
			if !overlaps(k, "exact", c.Key, c.Kind) {
				continue
			}
			if c.Execution == e.ID {
				if reusesOwn(p.scope, c.Origin, c.WorktreeKey, item.key) {
					if item.claim {
						p.reuse[item.path] = c
					}
					continue
				}
				if exemptAutoOverlap(p.scope, c.Origin, c.WorktreeKey, "auto", item.key) {
					p.advisories = append(p.advisories, advisoryOf(c, item.path, p.repo))
					continue
				}
			} else {
				family, err := t.related(e.ID, c.Execution)
				if err != nil {
					return false, err
				}
				if family {
					continue
				}
				if exemptAutoOverlap(p.scope, c.Origin, c.WorktreeKey, "auto", item.key) {
					p.advisories = append(p.advisories, advisoryOf(c, item.path, p.repo))
					continue
				}
			}
			v, err := t.conflict(c)
			if err != nil {
				return false, err
			}
			v["path"] = item.path
			v["repository_id"] = p.repo
			*conflicts = append(*conflicts, v)
			found = true
			// The holder's release of this path is what this session waits for.
			// An overlap with this Execution's own other checkout does not wait on itself.
			if c.Execution != e.ID {
				if err = t.wait(e, p.repo, k, "exact", item.key); err != nil {
					return false, err
				}
			}
		}
	}
	return found, nil
}

// sameProvenance is whether two observations of one path are the same checkout.
// A known key matches only that key. Two observations with no key match only
// when the display paths do; otherwise the duplicate is ambiguous.
func sameProvenance(a, b claimLocation) bool {
	if a.key != b.key {
		return false
	}
	if a.key != "" {
		return true
	}
	return worktreePathsEqual(a.path, b.path)
}

// plan is one grant this request would make, after fileConflicts has named the
// fence it reuses. A zero fence is a row that does not exist yet.
type plan struct {
	path, repo, scope, policy, action string
	loc                               claimLocation
	reuse                             claim
	reused, own                       bool
}

// cover is the checkout a plan holds once reused fences have been adopted.
// ok is false when adoption narrows a shared fence to a different checkout.
type cover struct {
	key string
	ok  bool
}

// plannedOverlap classifies grants this request would make against each other.
// Reused fences are resolved first: two grants of one explicit fence are that
// fence, and a null automatic fence that adoption narrows covers only the
// checkout it adopts. A keyed grant and an unkeyed grant with no shared fence
// are a real conflict. An exempt automatic pair may both be granted. Repository
// scope does not reach here. The caller grants nothing when this returns an action.
func plannedOverlap(worktreeKey string, places []*filePlace, conflicts *[]map[string]any) string {
	buckets := map[string][]plan{}
	for _, p := range places {
		if p.scope != "worktree" {
			continue
		}
		for _, g := range p.grants {
			c, ok := p.reuse[g.path]
			item := plan{
				path: g.path, repo: p.repo, scope: p.scope, policy: p.policy, action: p.action,
				loc: g.loc, reuse: c, reused: ok, own: g.loc.key != "" && g.loc.key == worktreeKey,
			}
			k := p.repo + "\x00" + pathKey(g.path, p.policy)
			buckets[k] = append(buckets[k], item)
		}
	}
	action := ""
	for _, group := range buckets {
		if len(group) < 2 {
			continue
		}
		held := coverOf(group)
		for i := range group {
			for j := i + 1; j < len(group); j++ {
				if !plannedConflict(group[i], group[j], held[i], held[j]) {
					continue
				}
				action = stricter(action, group[i].action)
				*conflicts = append(*conflicts, map[string]any{
					"path":          group[i].path,
					"claimed_path":  group[j].path,
					"origin":        "auto",
					"kind":          "exact",
					"repository_id": group[i].repo,
				})
			}
		}
	}
	return action
}

func plannedConflictText(c map[string]any, place string) string {
	paths := inlineShort(c["path"])
	if c["path"] != c["claimed_path"] {
		paths += " and " + inlineShort(c["claimed_path"])
	}
	return fmt.Sprintf("Iris: this request names overlapping grants for %s across checkouts%s. Edit one checkout at a time, or work on something else.", paths, place)
}

func groupedConflictText(c map[string]any, place string) string {
	if _, held := c["fence"]; held {
		return claimConflictText(c, place) + " Message them with the send tool, or work on something else."
	}
	return plannedConflictText(c, place)
}

// coverOf is the coverage each plan has after a shared fence is adopted once.
// Grants are compared against the fence as it is now, not against a key a
// previous grant in this call would already have written.
func coverOf(group []plan) []cover {
	out := make([]cover, len(group))
	byFence := map[int64][]int{}
	for i, g := range group {
		out[i] = cover{key: g.loc.key, ok: true}
		if !g.reused {
			continue
		}
		out[i].key = g.reuse.WorktreeKey
		byFence[g.reuse.Fence] = append(byFence[g.reuse.Fence], i)
	}
	for _, idxs := range byFence {
		stored := group[idxs[0]].reuse
		if stored.Origin != "auto" || stored.WorktreeKey != "" {
			for _, i := range idxs {
				out[i].ok = true
				out[i].key = stored.WorktreeKey
				if stored.Origin != "auto" {
					out[i].key = ""
				}
			}
			continue
		}
		adopted := ""
		split := false
		for _, i := range idxs {
			if !adoptsFence(stored, group[i]) {
				continue
			}
			if adopted == "" {
				adopted = group[i].loc.key
			} else if adopted != group[i].loc.key {
				split = true
			}
		}
		for _, i := range idxs {
			switch {
			case split || (adopted != "" && group[i].loc.key != adopted):
				out[i].ok = false
			case adopted != "":
				out[i].key = adopted
				out[i].ok = true
			default:
				out[i].key = ""
				out[i].ok = true
			}
		}
	}
	return out
}

// adoptsFence is renewAuto's adoption decision for a null automatic fence.
// The Execution's own checkout adopts a legacy row. Any observation adopts a
// row whose recorded path is that observation. A keyed fence is not moved.
func adoptsFence(stored claim, g plan) bool {
	legacy := stored.WorktreePath == "" && g.own
	recorded := stored.WorktreePath != "" && worktreePathsEqual(stored.WorktreePath, g.loc.path)
	return g.loc.key != "" && (legacy || recorded)
}

// plannedConflict reports whether two plans of one path cannot both be granted.
// Two plans covered by one fence are that fence. Anything else conflicts unless
// the two automatic keys are an exempt pair.
func plannedConflict(a, b plan, ca, cb cover) bool {
	if a.reused && b.reused && a.reuse.Fence == b.reuse.Fence {
		return !ca.ok || !cb.ok
	}
	ak, bk := a.loc.key, b.loc.key
	if a.reused && ca.ok {
		ak = ca.key
	}
	if b.reused && cb.ok {
		bk = cb.key
	}
	return !exemptAutoOverlap(a.scope, "auto", ak, "auto", bk)
}

// grantFiles takes or renews every path of places for e, within the claim limit, and returns
// them with their repositories.
func (t *transaction) grantFiles(e execution, places []*filePlace) ([]map[string]any, error) {
	fresh := 0
	for _, p := range places {
		fresh += len(p.grants) - len(p.reuse)
	}
	if err := t.claimLimit(e, fresh); err != nil {
		return nil, err
	}
	granted := []map[string]any{}
	expiry := t.s.clock.Now().Add(10 * time.Minute).UnixMilli()
	for _, p := range places {
		for _, g := range p.grants {
			k := pathKey(g.path, p.policy)
			c, ok := p.reuse[g.path]
			if !ok {
				fence, err := t.insertClaim(e, p.repo, "exact", g.path, k, "auto", sql.NullInt64{Int64: expiry, Valid: true}, g.loc)
				if err != nil {
					return nil, err
				}
				c.Fence = fence
			} else if c.Origin == "auto" {
				// own is this Execution's checkout. Another checkout may renew a
				// null key it already recorded, and must not adopt a different one.
				own := g.loc.key != "" && g.loc.key == e.WorktreeKey
				if err := t.renewAuto(c.Fence, expiry, g.loc, p.scope, own); err != nil {
					return nil, err
				}
			}
			if err := t.took(e, p.repo, k, g.loc.key); err != nil {
				return nil, err
			}
			// The key this grant promised. A later adoption can change the fence,
			// and a replay has to match the checkout that was granted, not the
			// fence's key at replay time. A missing key on an older cached allow
			// still means the fence's current key.
			var grantedKey sql.NullString
			if err := t.row("SELECT worktree_key FROM Claim WHERE fence=?", c.Fence).Scan(&grantedKey); err != nil {
				return nil, err
			}
			result := map[string]any{"repository_id": p.repo, "path": g.path, "fence": c.Fence, "worktree_key": grantedKey.String}
			if p.scope == "worktree" {
				result["claim_scope"] = p.scope
			}
			granted = append(granted, result)
		}
	}
	return granted, nil
}

// elsewhere names the repository of a conflict outside e's own, whose path is relative to a
// checkout the session may know by another name, such as a submodule's directory.
func (t *transaction) elsewhere(e execution, c map[string]any) (string, error) {
	repo := c["repository_id"].(string)
	if repo == e.Repo {
		return "", nil
	}
	var name string
	err := t.row("SELECT name FROM Repository WHERE id=?", repo).Scan(&name)
	return " in repository " + display.Inline(name), err
}

// stricter is the more restrictive of two conflict actions: deny, then ask, then warn.
func stricter(a, b string) string {
	rank := map[string]int{"allow": 0, "warn": 1, "ask": 2, "deny": 3}
	if rank[b] > rank[a] {
		return b
	}
	return a
}

// sameWorktree is whether two worktree paths spell one directory. A path with a drive letter, a
// network path and one with the \\?\ prefix are Windows ones: their separators, a trailing separator
// and their case are folded, as Windows reads them. A POSIX path loses only a trailing slash, and
// keeps its case and any backslash, which there is a character of a name, so it never matches a
// Windows one. A verbatim \\?\ path stays distinct from a non-verbatim //?/ path, and a dot or a
// space at the end of a name stays, because such a root names another directory than its sibling.
func sameWorktree(a, b string) bool {
	if windowsDisplay(a) || windowsDisplay(b) {
		if windowsDisplay(a) != windowsDisplay(b) || isVerbatimDisplay(a) != isVerbatimDisplay(b) {
			return false
		}
		fold := func(p string) string { return strings.TrimRight(strings.ReplaceAll(p, "\\", "/"), "/") }
		return strings.EqualFold(fold(a), fold(b))
	}
	return strings.TrimRight(a, "/") == strings.TrimRight(b, "/")
}

// normalizeExplicitPath folds Win32 trailing dots and spaces on an explicit claim's path in a
// Windows checkout, matching the paths edit hooks report (gitinfo.WindowsNames). A prefix claim
// names a directory, so its last name loses only what Windows strips from a name with more after
// it. An empty repo-wide prefix and POSIX checkouts stay as given.
func normalizeExplicitPath(p, kind, worktree string) string {
	if p == "" || !windowsDisplay(worktree) {
		return p
	}
	return strings.Join(gitinfo.WindowsNames(strings.Split(p, "/"), kind == "prefix"), "/")
}

// checkoutPath is an explicit claim's path inside its checkout: the part of p, which is relative to
// the session's repository, below the checkout's place there (ADR 033). A literal prefix match is
// stripped first so a verbatim Windows nested checkout whose prefix ends in a single dot (such as
// "sub." below \\?\C:\outer \) keeps its prefix intact while names inside it still fold by Win32
// rules. Otherwise, on a Windows checkout, Win32 dot/space aliases on the prefix itself (such as
// "frontend./src./x.ts" for "frontend") are folded before matching.
func checkoutPath(p, kind, prefix, worktree string) (string, bool) {
	if rest, ok := strings.CutPrefix(p, prefix+"/"); ok {
		return normalizeExplicitPath(rest, kind, worktree), true
	}
	if !windowsDisplay(worktree) {
		return "", false
	}
	return strings.CutPrefix(normalizeExplicitPath(p, kind, worktree), prefix+"/")
}

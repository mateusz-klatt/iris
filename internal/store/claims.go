package store

import (
	"context"
	"database/sql"
	"fmt"
	"path"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/display"
)

type claim struct {
	Fence                            int64
	Execution, Repo, Kind, Path, Key string
	Origin, Holder                   string
	Epoch                            int64
	Expiry                           sql.NullInt64
	// WorktreeKey is empty when the claim is repository-wide. WorktreePath and Branch
	// are the checkout that was observed; they are display, not identity (ADR 037).
	// Host is the holding Execution's host, so two equal display paths can be told apart.
	WorktreeKey, WorktreePath, Branch, Host string
}

func (c claim) public() map[string]any {
	return map[string]any{"fence": c.Fence, "path": c.Path, "kind": c.Kind, "holder": c.Holder, "origin": c.Origin, "expires_at": timestamp(c.Expiry)}
}

// listed is one claim as the console and GET /v1/claims show it (ADR 037).
// An empty worktree path is a legacy row, and an ambiguous marker is the same
// unknown location: neither is the holder's current checkout. effective_scope is
// worktree only for an automatic claim with a key while the repository has opted
// in. A null key or an explicit claim stays repository-wide even when a display
// path is recorded.
func (c claim) listed(scope string) map[string]any {
	out := c.public()
	out["worktree_path"] = c.WorktreePath
	if c.WorktreePath == ambiguousWorktree {
		out["worktree_path"] = ""
	}
	out["branch"] = c.Branch
	out["host"] = c.Host
	out["effective_scope"] = "repository"
	if scope == "worktree" && c.Origin == "auto" && c.WorktreeKey != "" {
		out["effective_scope"] = "worktree"
	}
	return out
}
func (t *transaction) conflict(c claim) (map[string]any, error) {
	var deadline int64
	var recovery sql.NullInt64
	if err := t.row("SELECT deadline_tick_ms,recovery_deadline FROM Execution WHERE id=?", c.Execution).Scan(&deadline, &recovery); err != nil {
		return nil, err
	}
	expiry := t.s.clock.Now().UnixMilli() + deadline - t.s.clock.Tick()
	if recovery.Valid {
		expiry = recovery.Int64
	}
	if c.Expiry.Valid && c.Expiry.Int64 < expiry {
		expiry = c.Expiry.Int64
	}
	out := c.public()
	out["claimed_path"] = c.Path
	// Keep the effective lapse time for existing clients and report the claim's own expiry too.
	out["claim_expires_at"] = out["expires_at"]
	out["expires_at"] = timestamp(sql.NullInt64{Int64: expiry, Valid: true})
	return out, nil
}

func claimConflictText(c map[string]any, place string) string {
	text := fmt.Sprintf("Iris: %s%s (%s claim). ", heldBy(c), place, c["origin"])
	if expiry := c["claim_expires_at"]; expiry != nil {
		return text + fmt.Sprintf("The claim expires at %s and may end sooner if the holder stops renewing.", expiry)
	}
	return text + "The claim has no fixed expiry and may end if the holder stops renewing."
}

// claimsSQL selects a repository's unrevoked claims whose holder is recorded as active. The
// caller appends any further condition and the order.
const claimsSQL = `SELECT c.fence,c.execution_id,c.repository_id,c.kind,c.path,c.path_key,c.origin,a.name,c.boot_epoch,c.expires_ms,COALESCE(c.worktree_key,''),COALESCE(c.worktree_path,''),COALESCE(c.branch,''),COALESCE(e.host_id,'') FROM Claim c JOIN Execution e ON e.id=c.execution_id JOIN Agent a ON a.id=e.agent_id WHERE c.repository_id=? AND c.revoked_ms IS NULL AND e.state='active'`

func (t *transaction) claimRows(repo string) ([]claim, error) {
	return t.queryClaims(claimsSQL+" ORDER BY c.fence", repo)
}
func (t *transaction) queryClaims(q string, args ...any) ([]claim, error) {
	rows, err := t.rows(q, args...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	out := []claim{}
	for rows.Next() {
		var c claim
		rows.Scan(&c.Fence, &c.Execution, &c.Repo, &c.Kind, &c.Path, &c.Key, &c.Origin, &c.Holder, &c.Epoch, &c.Expiry, &c.WorktreeKey, &c.WorktreePath, &c.Branch, &c.Host)
		out = append(out, c)
	}
	return out, rows.Err()
}
func (t *transaction) claims(repo string) ([]map[string]any, error) {
	return t.listClaims(repo, claimsSQL+" ORDER BY c.fence", repo)
}

// listClaims shows the claims in repo that q selects.
func (t *transaction) listClaims(repo, q string, args ...any) ([]map[string]any, error) {
	cs, err := t.queryClaims(q, args...)
	if err != nil {
		return nil, err
	}
	out := []map[string]any{}
	if len(cs) == 0 {
		return out, nil
	}
	scope, err := t.claimScope(repo)
	if err != nil {
		return nil, err
	}
	for _, c := range cs {
		out = append(out, c.listed(scope))
	}
	return out, nil
}

// ownClaimsElsewhere appends the calling session's live claims in other repositories, such as a
// submodule or another project's checkout it edits (ADR 033). Its claims tool otherwise showed
// only its own repository, and missed the claims a commit there is refused for (#570). Each one
// names its repository_id.
func (t *transaction) ownClaimsElsewhere(out []map[string]any, execution, repo string) ([]map[string]any, error) {
	rows, err := t.rows("SELECT DISTINCT repository_id FROM Claim WHERE execution_id=? AND repository_id<>? AND revoked_ms IS NULL ORDER BY repository_id", execution, repo)
	if err != nil {
		return nil, err
	}
	var others []string
	for rows.Next() {
		var id string
		rows.Scan(&id)
		others = append(others, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	for _, other := range others {
		scope, err := t.claimScope(other)
		if err != nil {
			return nil, err
		}
		cs, err := t.claimRows(other)
		if err != nil {
			return nil, err
		}
		for _, c := range cs {
			if c.Execution == execution {
				listed := c.listed(scope)
				listed["repository_id"] = other
				out = append(out, listed)
			}
		}
	}
	return out, nil
}

// refuseControl keeps control characters out of claims, the paths an agent names.
// A claim path reaches other models in context, and a newline in it could start a
// line that reads as Iris's own. Paths that git reports are not refused here, so a
// repository with such a file still reconciles; they are escaped where shown. Every
// C0 and C1 control character is refused, tab included, since no claim needs one.
func refuseControl(raw string) error {
	if display.HasControl(raw) {
		return fail("bad_request", "claim path must not contain control characters such as a newline")
	}
	return nil
}

func cleanExplicitPath(raw, kind string, wide bool) (string, error) {
	if err := refuseControl(raw); err != nil {
		return "", err
	}
	if strings.ContainsAny(raw, "*?[]") {
		return "", fail("bad_request", "explicit claim paths cannot contain *, ?, [ or ]. To cover a directory, use a prefix claim with the directory path")
	}
	if strings.Contains(raw, ":") {
		return "", fail("bad_request", "explicit claim paths cannot contain a colon")
	}
	p, err := cleanPath(raw, true)
	if err == nil && p == "" && (kind != "prefix" || !wide) {
		return "", fail("bad_request", "empty prefix needs repo_wide=true")
	}
	return p, err
}

// cleanPath treats paths reported by tools and Git as literal, repository-relative names.
// Only an explicit repository-wide prefix may name the root.
func cleanPath(raw string, allowRoot bool) (string, error) {
	if strings.ContainsAny(raw, "\\\x00") || path.IsAbs(raw) {
		return "", fail("bad_request", "path must be a relative POSIX path")
	}
	for _, part := range strings.Split(raw, "/") {
		if part == ".." {
			return "", fail("bad_request", "path must not contain a parent traversal")
		}
	}
	p := path.Clean(raw)
	if _, _, drive := drivePath(p); drive {
		return "", fail("bad_request", "path must not have a Windows drive prefix")
	}
	if p == "." {
		if !allowRoot {
			return "", fail("bad_request", "path must not be empty")
		}
		return "", nil
	}
	return p, nil
}
func overlaps(a, ak, b, bk string) bool {
	return a == b || (ak == "prefix" && (a == "" || strings.HasPrefix(b, a+"/"))) || (bk == "prefix" && (b == "" || strings.HasPrefix(a, b+"/")))
}
func defaultIgnored(p string) bool {
	base := strings.ToLower(path.Base(p))
	switch base {
	case "go.sum", "package-lock.json", "pnpm-lock.yaml", "cargo.lock", "yarn.lock", "npm-shrinkwrap.json":
		return true
	}
	if strings.HasPrefix(base, "changelog") {
		return true
	}
	for _, part := range strings.Split(p, "/") {
		switch part {
		case "generated", "dist", "build", "node_modules":
			return true
		}
	}
	return false
}
func (t *transaction) related(a, b string) (bool, error) {
	var count int
	err := t.row(`WITH RECURSIVE lineage(id,parent_id) AS (SELECT id,parent_id FROM Execution WHERE id=? UNION ALL SELECT e.id,e.parent_id FROM Execution e JOIN lineage l ON e.id=l.parent_id) SELECT COUNT(*) FROM lineage WHERE id=?`, a, b).Scan(&count)
	if err != nil || count > 0 {
		return count > 0, err
	}
	err = t.row(`WITH RECURSIVE lineage(id,parent_id) AS (SELECT id,parent_id FROM Execution WHERE id=? UNION ALL SELECT e.id,e.parent_id FROM Execution e JOIN lineage l ON e.id=l.parent_id) SELECT COUNT(*) FROM lineage WHERE id=?`, b, a).Scan(&count)
	return count > 0, err
}
func (t *transaction) policy(repo string) (casePolicy, action string, err error) {
	err = t.row("SELECT case_policy,conflict_action FROM Repository WHERE id=?", repo).Scan(&casePolicy, &action)
	return
}

// SetRepositoryPolicy configures a repository. Changing the case policy rekeys its claims.
// Two live claims that now share a key both stay: only a new claim can conflict.
func (s *Store) SetRepositoryPolicy(ctx context.Context, repo, casePolicy, action string) error {
	if casePolicy != "sensitive" && casePolicy != "folded" {
		return fail("bad_request", "invalid case policy")
	}
	if action != "deny" && action != "ask" && action != "warn" {
		return fail("bad_request", "invalid conflict action")
	}
	return s.transact(ctx, func(t *transaction) error {
		old, _, err := t.policy(repo)
		if err != nil {
			return err
		}
		if _, err = t.exec("UPDATE Repository SET case_policy=?,conflict_action=? WHERE id=?", casePolicy, action, repo); err != nil || old == casePolicy {
			return err
		}
		return t.rekeyRepository(repo)
	})
}

// autoClaimScope is the only writer of Repository.auto_claim_scope (ADR 037).
// The owner sets it. Other operations ignore the field, and this write does not
// rekey or rewrite claims.
func (t *transaction) autoClaimScope(r Request) (map[string]any, error) {
	if r.ClaimAutoScope != "repository" && r.ClaimAutoScope != "worktree" {
		return nil, fail("bad_request", "claim auto scope must be repository or worktree")
	}
	var repo string
	if err := t.row("SELECT id FROM Repository WHERE id=?", r.RepositoryID).Scan(&repo); err != nil {
		return nil, missing(err, "unknown repository")
	}
	if _, err := t.exec("UPDATE Repository SET auto_claim_scope=? WHERE id=?", r.ClaimAutoScope, repo); err != nil {
		return nil, err
	}
	return map[string]any{"repository_id": repo, "claim_auto_scope": r.ClaimAutoScope}, t.event("", "", "changed", "")
}

func (t *transaction) touch(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if e.Outside {
		return nil, noClaims()
	}
	key := "touch:" + r.ToolCallID
	if r.ToolCallID == "" {
		return nil, fail("bad_request", "tool_call_id is required")
	}
	paths := append([]string{}, r.Paths...)
	if r.RenameFrom != "" {
		paths = append(paths, r.RenameFrom)
	}
	if r.RenameTo != "" {
		paths = append(paths, r.RenameTo)
	}
	cached, found, err := t.cached(e, key, "touch", r)
	if isKeyReused(err) {
		replay := touchReplay{repos: make(map[string]*replayRepository)}
		if checkErr := t.checkReusedPaths(e, e.Repo, e.WorktreeKey, paths, &replay); checkErr != nil {
			return nil, checkErr
		}
		if len(replay.conflicts) > 0 {
			return replay.result(e, map[string]any{})
		}
	}
	if err != nil {
		return nil, err
	}
	if found {
		return t.replayPlainTouch(e, cached)
	}
	policy, action, err := t.policy(e.Repo)
	if err != nil {
		return nil, err
	}
	scope, err := t.claimScope(e.Repo)
	if err != nil {
		return nil, err
	}
	loc := e.location()
	if len(paths) == 0 {
		return nil, fail("bad_request", "at least one path is required")
	}
	seen := map[string]bool{}
	normalized := []string{}
	ignored := []string{}
	for _, raw := range paths {
		if err := refuseControl(raw); err != nil {
			return nil, err
		}
		p, err := cleanPath(raw, false)
		if err != nil {
			return nil, err
		}
		key := pathKey(p, policy)
		if seen[key] {
			continue
		}
		seen[key] = true
		if defaultIgnored(key) {
			ignored = append(ignored, p)
		} else {
			normalized = append(normalized, p)
		}
	}
	cs, err := t.claimRows(e.Repo)
	if err != nil {
		return nil, err
	}
	conflicts := []map[string]any{}
	advisories := []map[string]any{}
	reuse := map[string]claim{}
	// Ignored paths take no automatic claim, but another session's explicit claim on one
	// still applies (D10), so every requested path is checked for conflicts.
	for _, p := range append(append([]string{}, normalized...), ignored...) {
		for _, c := range cs {
			if !overlaps(pathKey(p, policy), "exact", c.Key, c.Kind) {
				continue
			}
			if c.Execution == e.ID {
				if reusesOwn(scope, c.Origin, c.WorktreeKey, loc.key) {
					reuse[p] = c
					continue
				}
				if exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, "auto", loc.key) {
					advisories = append(advisories, advisoryOf(c, p, e.Repo))
					continue
				}
			} else {
				family, err := t.related(e.ID, c.Execution)
				if err != nil {
					return nil, err
				}
				if family {
					continue
				}
				if exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, "auto", loc.key) {
					advisories = append(advisories, advisoryOf(c, p, e.Repo))
					continue
				}
			}
			v, err := t.conflict(c)
			if err != nil {
				return nil, err
			}
			v["path"] = p
			conflicts = append(conflicts, v)
			// The holder's release of this path is what this session waits for.
			// A conflict with this Execution's own other claim does not wait on itself.
			if c.Execution != e.ID {
				if err = t.wait(e, e.Repo, pathKey(p, policy), "exact", loc.key); err != nil {
					return nil, err
				}
			}
		}
	}
	out := map[string]any{"action": "allow", "granted": []string{}, "ignored": ignored, "conflicts": conflicts, "message": ""}
	if len(ignored) > 0 {
		out["message"] = "Iris: ignored paths are advisory only and did not take automatic claims."
	}
	if len(conflicts) > 0 {
		if action == "ask" && e.Client != "claude" {
			action = "deny"
		}
		out["action"] = action
		out["message"] = claimConflictText(conflicts[0], "") + " Message them with the send tool, or work on something else. Do not bypass this with a shell command."
		if action == "deny" {
			out["message"] = out["message"].(string) + " Ask the human if you need help resolving this conflict."
		}
		// No paths are granted on any conflict, even when policy permits proceeding.
		// An advisory does not weaken that refusal, so it is left out of the response.
	} else {
		if err = t.claimLimit(e, len(normalized)-len(reuse)); err != nil {
			return nil, err
		}
		expiry := t.s.clock.Now().Add(10 * time.Minute).UnixMilli()
		for _, p := range normalized {
			if c, ok := reuse[p]; ok {
				if c.Origin == "auto" {
					if err = t.renewAuto(c.Fence, expiry, loc, scope, true); err != nil {
						return nil, err
					}
				}
				continue
			}
			if _, err = t.insertClaim(e, e.Repo, "exact", p, pathKey(p, policy), "auto", sql.NullInt64{Int64: expiry, Valid: true}, loc); err != nil {
				return nil, err
			}
		}
		for _, p := range normalized {
			if err = t.took(e, e.Repo, pathKey(p, policy), loc.key); err != nil {
				return nil, err
			}
		}
		out["granted"] = normalized
		if scope == "worktree" {
			out["worktree_key"] = loc.key
		}
		if len(advisories) > 0 {
			out["advisories"] = advisories
			text := advisoryMessage(advisories)
			if note, _ := out["message"].(string); note != "" {
				text += " " + note
			}
			out["message"] = text
		}
	}
	if out["attention"], err = t.attention(e); err != nil {
		return nil, err
	}
	if err = t.remember(e, key, "touch", r, out); err != nil {
		return nil, err
	}
	return out, nil
}

// claimLimit only stops growth. An upgrade can leave an Execution above the limit,
// and it must still be able to touch paths it already holds.
func (t *transaction) claimLimit(e execution, extra int) error {
	if extra == 0 {
		return nil
	}
	var count int
	if err := t.row("SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL", e.ID).Scan(&count); err != nil {
		return err
	}
	if count+extra > maxClaims {
		return &Error{
			Code:    "too_large",
			Message: fmt.Sprintf("maximum %d live claims per Execution", maxClaims),
			Details: map[string]any{"limit": "claim_limit"},
		}
	}
	return nil
}
func (t *transaction) fenceToken(c claim) string {
	return fmt.Sprintf("%s:%d:%d:%s", t.s.stream, c.Epoch, c.Fence, c.Execution)
}
func (t *transaction) explicit(r Request) (map[string]any, error) { return t.explicitIn(r, "claim") }

// explicitFile is an explicit claim on a path of another checkout than the Execution's own, such
// as a submodule's, made relative to that checkout and claimed in its repository (ADR 033).
func (t *transaction) explicitFile(r Request) (map[string]any, error) {
	return t.explicitIn(r, "claim_files")
}

// explicitIn makes an explicit claim, in the Execution's repository on route claim, or in the
// repository of the request's checkout on route claim_files, which an older hub refuses.
func (t *transaction) explicitIn(r Request, route string) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if e.Outside {
		return nil, noClaims()
	}
	out, found, err := t.cached(e, r.Key, route, r)
	if err != nil {
		return nil, err
	}
	if found {
		var n int
		// Recovery rotates the numeric fence; merge preserves it and its epoch.
		// The stream changes only at a start, which also raises the epoch, so a
		// live current-epoch fence also proves that its saved token belongs to
		// this boot.
		if err = t.row("SELECT COUNT(*) FROM Claim WHERE fence=? AND execution_id=? AND boot_epoch=? AND revoked_ms IS NULL", out["fence"], e.ID, t.s.epoch).Scan(&n); err != nil {
			return nil, err
		}
		if n == 0 {
			return nil, fail("lost", "cached claim is no longer live")
		}
		return out, nil
	}
	if r.Kind != "exact" && r.Kind != "prefix" {
		return nil, fail("bad_request", "kind must be exact or prefix")
	}
	if r.TTLS < 0 || r.TTLS > 86400*365 {
		return nil, fail("bad_request", "ttl_s is outside the supported range")
	}
	repo := e.Repo
	shown := ""
	if route == "claim_files" {
		if r.Checkout == nil {
			return nil, fail("bad_request", "checkout is required")
		}
		if repo, shown, err = t.fileRepository(e, *r.Checkout); err != nil {
			return nil, err
		}
		if repo == "" {
			return nil, fail("ambiguous", "the hub cannot tell which repository this checkout belongs to, so the path was not claimed; ask the owner to repair the split with iris admin merge")
		}
	}
	policy, _, err := t.policy(repo)
	if err != nil {
		return nil, err
	}
	scope, err := t.claimScope(repo)
	if err != nil {
		return nil, err
	}
	loc := e.location()
	if route == "claim_files" {
		loc.key, err = t.ensureWorktreeKey(e.Host, r.Checkout.WorktreeID)
		if err != nil {
			return nil, err
		}
		// shown is the alias-folded display path. The raw checkout spelling is not stored.
		loc.path, loc.branch = shown, r.Checkout.Branch
	}
	p, err := cleanExplicitPath(r.Path, r.Kind, r.RepoWide)
	if err != nil {
		return nil, err
	}
	if route == "claim_files" {
		// The path was validated as the session gave it, relative to its repository. Below the
		// checkout's place in that worktree, it is the checkout's own path (ADR 033). A Windows
		// checkout's names lose the trailing dots and spaces Windows strips, as the hook's paths
		// and the checkout's prefix already have.
		if w := r.Checkout.Worktree; len(w) >= 2 && w[1] == ':' {
			p = win32Path(p)
		}
		rest, ok := strings.CutPrefix(p, r.Checkout.Prefix+"/")
		if r.Checkout.Prefix == "" || !ok {
			return nil, fail("bad_request", "the path does not lie in its checkout")
		}
		p = rest
	}
	key := pathKey(p, policy)
	cs, err := t.claimRows(repo)
	if err != nil {
		return nil, err
	}
	conflicts := []map[string]any{}
	var reuse *claim
	for _, c := range cs {
		if !overlaps(key, r.Kind, c.Key, c.Kind) {
			continue
		}
		if c.Execution == e.ID {
			// An incoming explicit claim never uses the automatic exemption, including
			// against this Execution's automatic row in another worktree. That row is
			// not a conflict with itself; an exact grant selects it only by checkout key.
			if c.Kind == r.Kind && c.Key == key && explicitSelects(scope, r.Kind, c.Origin, c.WorktreeKey, loc.key) {
				copy := c
				reuse = &copy
			}
			continue
		}
		family, err := t.related(e.ID, c.Execution)
		if err != nil {
			return nil, err
		}
		if !family {
			v, err := t.conflict(c)
			if err != nil {
				return nil, err
			}
			v["path"] = p
			conflicts = append(conflicts, v)
			// An explicit wait is repository-wide, so it stores no worktree key.
			if err = t.wait(e, repo, key, r.Kind, ""); err != nil {
				return nil, err
			}
		}
	}
	if len(conflicts) > 0 {
		// The refusal is returned after the commit, so the waiter it leaves is kept.
		// The original automatic claim is unchanged: nothing was revoked.
		t.refused = &Error{"conflict", "claim overlaps another Execution", map[string]any{"conflicts": conflicts}}
		return nil, nil
	}
	if err = t.took(e, repo, key, ""); err != nil {
		return nil, err
	}
	expiry := sql.NullInt64{}
	if r.TTLS > 0 {
		expiry = sql.NullInt64{Int64: t.s.clock.Now().Add(time.Duration(r.TTLS) * time.Second).UnixMilli(), Valid: true}
	}
	var c claim
	if reuse != nil {
		c = *reuse
		c.Origin = "explicit"
		c.Expiry = expiry
		c.WorktreeKey = ""
		// The row becomes explicit and drops its key. Its display location stays.
		if _, err = t.exec("UPDATE Claim SET origin='explicit',expires_ms=?,worktree_key=NULL WHERE fence=?", expiry, c.Fence); err != nil {
			return nil, err
		}
	} else {
		if err = t.claimLimit(e, 1); err != nil {
			return nil, err
		}
		// An explicit claim has a null key and keeps the checkout it was made from.
		loc.key = ""
		f, err := t.insertClaim(e, repo, r.Kind, p, key, "explicit", expiry, loc)
		if err != nil {
			return nil, err
		}
		c = claim{Fence: f, Execution: e.ID, Repo: repo, Kind: r.Kind, Path: p, Origin: "explicit", Epoch: t.s.epoch, Expiry: expiry}
	}
	if r.Kind == "exact" {
		n, err := t.revokeAutoSiblings(e.ID, repo, key, c.Fence)
		if err != nil {
			return nil, err
		}
		// The revoked siblings run a normal release. The new repository-wide explicit
		// row still blocks overlapping waiters, so a sibling's waiter does not wake.
		if n > 0 {
			if err = t.released(repo, e.ID); err != nil {
				return nil, err
			}
		}
	}
	out = map[string]any{"fence": c.Fence, "token": t.fenceToken(c), "expires_at": timestamp(c.Expiry)}
	if err = t.remember(e, r.Key, route, r, out); err != nil {
		return nil, err
	}
	return out, nil
}
func (t *transaction) release(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if !r.All {
		if r.Fence <= 0 {
			return nil, fail("bad_request", "fence is required unless all=true; token only validates a supplied fence")
		}
		var owner string
		var epoch int64
		if err = t.row("SELECT execution_id,boot_epoch FROM Claim WHERE fence=?", r.Fence).Scan(&owner, &epoch); err != nil {
			return nil, absent(err, "conflict", "unknown fence")
		}
		if owner != e.ID || epoch != t.s.epoch {
			return nil, fail("conflict", "fence owner or epoch does not match")
		}
		if r.Token != "" && r.Token != fmt.Sprintf("%s:%d:%d:%s", t.s.stream, epoch, r.Fence, e.ID) {
			return nil, fail("conflict", "invalid fence token")
		}
	}
	where := " WHERE execution_id=? AND revoked_ms IS NULL"
	args := []any{e.ID}
	if !r.All {
		where += " AND fence=?"
		args = append(args, r.Fence)
	}
	return map[string]any{}, t.revokeClaims(e.ID, where, args)
}

func (t *transaction) revokeClaims(executionID, where string, args []any) error {
	// A claim lies in the repository of its file, which need not be the Execution's own (ADR 033), so each
	// repository it freed is told, and its waiters woken.
	rows, err := t.rows("SELECT DISTINCT repository_id FROM Claim"+where+" ORDER BY repository_id", args...)
	if err != nil {
		return err
	}
	var repos []string
	for rows.Next() {
		var repo string
		rows.Scan(&repo)
		repos = append(repos, repo)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	if _, err = t.exec("UPDATE Claim SET revoked_ms=?"+where, append([]any{t.s.clock.Now().UnixMilli()}, args...)...); err != nil {
		return err
	}
	for _, repo := range repos {
		if err = t.released(repo, executionID); err != nil {
			return err
		}
	}
	return nil
}

// released records a release for every agent in repo, which the console and
// the claims tool show, and wakes only the sessions that were waiting for it.
func (t *transaction) released(repo, object string) error {
	if err := t.repoEvent(repo, "claim_released", object); err != nil {
		return err
	}
	return t.wakeWaiters(repo)
}

package store

import (
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/base64"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

func fixtureExecutionRef(t *testing.T, f *connectorFixture) Request {
	t.Helper()
	var id string
	var gen int64
	if err := f.s.db.QueryRow("SELECT id,generation FROM Execution WHERE agent_id=? ORDER BY rowid DESC LIMIT 1", f.agent).Scan(&id, &gen); err != nil {
		t.Fatal(err)
	}
	return Request{ExecutionID: id, Generation: gen}
}

func TestConnectorClaimsPagesOver100LiveClaimsExcludesLapsedAndWithholdsFence(t *testing.T) {
	f := newConnectorFixture(t)
	agentID := func(out map[string]any) string { return out["agent"].(map[string]any)["id"].(string) }

	// Second readable repository (opted into worktree auto-claim scope) + one unreadable repository.
	_, secondOut := thirdReadRepository(t, f.s, "second-claims-repo")
	secondRepo := secondOut["repository_id"].(string)
	grantNamed(t, f.s, f.account, secondRepo, "ro")
	setScope(t, f.s, secondRepo, "worktree")

	_, hiddenOut := thirdReadRepository(t, f.s, "hidden-claims-repo")
	hiddenRepo := hiddenOut["repository_id"].(string)

	// Holder 1 (fixture's initial session): recovering within window, labeled, holding 60 explicit claims.
	holder1Ref := fixtureExecutionRef(t, f)
	if _, err := f.s.db.Exec("UPDATE Agent SET label='Claim Owner' WHERE id=?", f.agent); err != nil {
		t.Fatal(err)
	}
	for i := range 60 {
		call(t, f.s, "claim", claimRequest(holder1Ref, fmt.Sprintf("h1-%03d", i), fmt.Sprintf("pkg/h1/file-%03d.go", i), "exact"))
	}

	// Insert 250 private claims in hiddenRepo right between holder 1 and holder 2 to verify
	// that neither claim rows nor cursor size/structure expose global fence jumps.
	hiddenRef := Request{ExecutionID: hiddenOut["execution_id"].(string), Generation: hiddenOut["generation"].(int64)}
	for i := range 250 {
		call(t, f.s, "claim", claimRequest(hiddenRef, fmt.Sprintf("priv-%03d", i), fmt.Sprintf("secret/file-%03d.go", i), "exact"))
	}

	// Holder 2: live in f.repo, holding 55 claims including a >1,200-byte multi-byte Unicode path,
	// one future-expiring claim, one already-expired claim (must be excluded), and one revoked claim.
	h2Req, h2Out := session(t, f.s, 2)
	h2ID := agentID(h2Out)
	longUnicodePath := "unicode/" + strings.Repeat("ścieżka-żółć-", 85) + "end.go"
	if len(longUnicodePath) <= 1200 {
		t.Fatalf("expected long Unicode path >1200 bytes, got %d", len(longUnicodePath))
	}
	longClaim := claimRequest(h2Req, "h2-unicode", longUnicodePath, "exact")
	call(t, f.s, "claim", longClaim)
	for i := range 53 {
		call(t, f.s, "claim", claimRequest(h2Req, fmt.Sprintf("h2-%03d", i), fmt.Sprintf("pkg/h2/file-%03d.go", i), "exact"))
	}
	futureClaim := claimRequest(h2Req, "h2-future", "pkg/h2/timed-live.go", "exact")
	futureClaim.TTLS = 1800
	call(t, f.s, "claim", futureClaim)

	expiredClaim := claimRequest(h2Req, "h2-expired", "pkg/h2/timed-expired.go", "exact")
	expiredClaim.TTLS = 60
	call(t, f.s, "claim", expiredClaim)

	revokedOut := call(t, f.s, "claim", claimRequest(h2Req, "h2-revoked", "pkg/h2/revoked.go", "exact"))
	call(t, f.s, "release", Request{ExecutionID: h2Req.ExecutionID, Generation: h2Req.Generation, Fence: revokedOut["fence"].(int64)})

	// Holder 3: lapsed stored-active Execution (lease expires when clock advances 2m below without expire() running).
	h3Req, _ := session(t, f.s, 3)
	call(t, f.s, "claim", claimRequest(h3Req, "h3-lapsed", "pkg/h3/lapsed.go", "exact"))

	// Holder 4: explicitly ended Execution.
	h4Req, _ := session(t, f.s, 4)
	call(t, f.s, "claim", claimRequest(h4Req, "h4-ended", "pkg/h4/ended.go", "exact"))
	call(t, f.s, "end", h4Req)

	// ADR 037 worktree-scoped duplicate claims on the exact same path in secondRepo across two worktrees,
	// plus an explicit repository-wide claim and an ambiguousWorktree legacy display path.
	secondRef := Request{ExecutionID: secondOut["execution_id"].(string), Generation: secondOut["generation"].(int64)}
	call(t, f.s, "claim", claimRequest(secondRef, "s-explicit", "shared/explicit.go", "exact"))
	if _, err := f.s.db.Exec(
		`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,worktree_key,worktree_path,branch)
		 VALUES(?,?,'exact','shared/dup.go','shared/dup.go','auto',?,'wt_1','/repo/wt1','feat-a'),
		       (?,?,'exact','shared/dup.go','shared/dup.go','auto',?,'wt_2','/repo/wt2','feat-b'),
		       (?,?,'exact','shared/ambig.go','shared/ambig.go','auto',?,'',?,'feat-c')`,
		secondRef.ExecutionID, secondRepo, f.s.epoch,
		secondRef.ExecutionID, secondRepo, f.s.epoch,
		secondRef.ExecutionID, secondRepo, f.s.epoch, ambiguousWorktree,
	); err != nil {
		t.Fatal(err)
	}

	// Advance 14m, refresh h2, secondOut and hiddenOut leases, then advance 2m more with NO writes
	// so h3Req's 15m lease and expiredClaim's 60s TTL are both expired while h3Req's stored state stays 'active'.
	f.clock.advance(14 * time.Minute)
	futureTick := f.clock.Tick() + int64((20*time.Minute)/time.Millisecond)
	if _, err := f.s.db.Exec("UPDATE Execution SET deadline_tick_ms=? WHERE id IN (?,?,?)", futureTick, h2Req.ExecutionID, secondRef.ExecutionID, hiddenRef.ExecutionID); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(2 * time.Minute)
	// Put holder 1 into a valid post-restart recovery window (old boot_epoch, future recovery_deadline).
	if _, err := f.s.db.Exec("UPDATE Execution SET state='active',boot_epoch=boot_epoch-1,recovery_deadline=? WHERE id=?", f.clock.Now().Add(time.Minute).UnixMilli(), holder1Ref.ExecutionID); err != nil {
		t.Fatal(err)
	}

	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	// Expected live claims: 60 (holder 1) + 1 (longUnicodePath) + 53 (h2) + 1 (futureClaim) + 4 (secondRepo) = 119.
	const wantTotal = 119
	var all []map[string]any
	before := ""
	for pages := 0; ; pages++ {
		if pages > 15 {
			t.Fatal("claims pagination did not terminate")
		}
		out, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Limit: 25, Before: before})
		if err != nil {
			t.Fatal(err)
		}
		if asOf, _ := out["as_of"].(string); asOf == "" {
			t.Fatalf("missing as_of on page %d", pages)
		}
		for _, c := range out["claims"].([]map[string]any) {
			if _, hasFence := c["fence"]; hasFence {
				t.Fatalf("claim exposed global fence counter: %v", c)
			}
			repo := c["repository_id"].(string)
			path := c["path"].(string)
			if repo == hiddenRepo || strings.HasPrefix(path, "secret/") || path == "pkg/h2/timed-expired.go" ||
				path == "pkg/h2/revoked.go" || path == "pkg/h3/lapsed.go" || path == "pkg/h4/ended.go" {
				t.Fatalf("leaked hidden, expired, revoked or lapsed claim: %v", c)
			}
			all = append(all, c)
		}
		next, ok := out["next"].(string)
		if !ok {
			break
		}
		if len(next) != 50 {
			t.Fatalf("expected constant 50-char AES-GCM cursor, got len=%d (%q)", len(next), next)
		}
		before = next
	}
	if len(all) != wantTotal {
		t.Fatalf("paged %d live claims, want %d", len(all), wantTotal)
	}

	// Verify holder_id, holder_label, long Unicode path boundary paging, timed claim expires_at,
	// and ADR 037 worktree effective_scope + ambiguousWorktree normalization.
	if all[0]["holder_id"] != f.agent || all[0]["holder_label"] != "Claim Owner" || all[0]["expires_at"] != nil {
		t.Fatalf("unexpected holder 1 claim shape: %v", all[0])
	}
	if all[60]["holder_id"] != h2ID || all[60]["path"] != longUnicodePath || all[60]["holder_label"] != nil {
		t.Fatalf("expected long Unicode claim at index 60, got %v", all[60])
	}
	if all[114]["path"] != "pkg/h2/timed-live.go" || all[114]["expires_at"] == nil {
		t.Fatalf("expected future-expiring claim at index 114, got %v", all[114])
	}
	// Page across the long Unicode claim with Limit: 1 to prove cursor size stays 50 chars.
	uPage1, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{ConnectorAgentID: h2ID, Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	uCursor := uPage1["next"].(string)
	if len(uCursor) != 50 || uPage1["claims"].([]map[string]any)[0]["path"] != longUnicodePath {
		t.Fatalf("long Unicode page 1 wrong: cursor=%q (%d) page=%v", uCursor, len(uCursor), uPage1)
	}
	uPage2, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{ConnectorAgentID: h2ID, Limit: 1, Before: uCursor})
	if err != nil || uPage2["claims"].([]map[string]any)[0]["path"] != "pkg/h2/file-000.go" {
		t.Fatalf("long Unicode page 2 wrong: %v %v", uPage2, err)
	}

	// Verify ADR 037 secondRepo rows (including both duplicate worktree claims on shared/dup.go).
	var secondClaims []map[string]any
	sBefore := ""
	for {
		page, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{RepositoryID: secondRepo, Limit: 1, Before: sBefore})
		if err != nil {
			t.Fatal(err)
		}
		secondClaims = append(secondClaims, page["claims"].([]map[string]any)...)
		next, ok := page["next"].(string)
		if !ok {
			break
		}
		sBefore = next
	}
	if len(secondClaims) != 4 {
		t.Fatalf("expected 4 secondRepo claims with Limit=1 across duplicate paths, got %d: %v", len(secondClaims), secondClaims)
	}
	if secondClaims[0]["path"] != "shared/explicit.go" || secondClaims[0]["effective_scope"] != "repository" {
		t.Fatalf("explicit claim scope wrong: %v", secondClaims[0])
	}
	if secondClaims[1]["path"] != "shared/dup.go" || secondClaims[1]["effective_scope"] != "worktree" || secondClaims[1]["worktree_path"] != "/repo/wt1" ||
		secondClaims[2]["path"] != "shared/dup.go" || secondClaims[2]["effective_scope"] != "worktree" || secondClaims[2]["worktree_path"] != "/repo/wt2" {
		t.Fatalf("worktree duplicate claims wrong: %v %v", secondClaims[1], secondClaims[2])
	}
	if secondClaims[3]["path"] != "shared/ambig.go" || secondClaims[3]["effective_scope"] != "repository" || secondClaims[3]["worktree_path"] != "" {
		t.Fatalf("ambiguous worktree claim wrong: %v", secondClaims[3])
	}

	// Default limit=50, cap >100 -> 100, exact boundary omits next, and single clock snapshot.
	defOut, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{})
	if err != nil || len(defOut["claims"].([]map[string]any)) != 50 || defOut["next"] == nil {
		t.Fatalf("default limit wrong: len=%d next=%v err=%v", len(defOut["claims"].([]map[string]any)), defOut["next"], err)
	}
	capOut, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Limit: 250})
	if err != nil || len(capOut["claims"].([]map[string]any)) != 100 || capOut["next"] == nil {
		t.Fatalf("capped limit wrong: len=%d next=%v err=%v", len(capOut["claims"].([]map[string]any)), capOut["next"], err)
	}
	exactOut, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{RepositoryID: secondRepo, Limit: 4})
	if err != nil || len(exactOut["claims"].([]map[string]any)) != 4 || exactOut["next"] != nil {
		t.Fatalf("exact boundary emitted next cursor: %v %v", exactOut, err)
	}

	tracer := traceConnectorReads(t, f)
	f.s.clock = steppingClock{f.clock}
	tracer.reset(true)
	snap, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	var liveNow, claimNow int64
	for _, rec := range tracer.snapshot() {
		if strings.Contains(rec.SQL, "FROM Claim c") {
			// holderVisibleArgs (1) + visibleArgs (1) + liveArgs (now, epoch, tick) + claim expires_ms (now).
			liveNow = rec.Args[2].(int64)
			claimNow = rec.Args[5].(int64)
		}
	}
	wantAsOf := time.UnixMilli(liveNow).UTC().Format(time.RFC3339Nano)
	if liveNow != claimNow || snap["as_of"] != wantAsOf {
		t.Fatalf("clock snapshot mismatch: as_of=%v liveNow=%d claimNow=%d", snap["as_of"], liveNow, claimNow)
	}
}

func TestConnectorClaimsFiltersCasePolicyAndPathValidation(t *testing.T) {
	f := newConnectorFixture(t)
	// Make f.repo case-sensitive so we test both sensitive and folded repositories side by side.
	if _, err := f.s.db.Exec("UPDATE Repository SET case_policy='sensitive' WHERE id=?", f.repo); err != nil {
		t.Fatal(err)
	}
	holder1 := fixtureExecutionRef(t, f)
	h2Req, h2Out := session(t, f.s, 2)
	h2ID := h2Out["agent"].(map[string]any)["id"].(string)
	h2Name := h2Out["agent"].(map[string]any)["name"].(string)

	// Folded repository (default case_policy='folded': APFS Unicode NFD caseless matching) + hidden repository.
	_, foldedOut := thirdReadRepository(t, f.s, "folded-claims-repo")
	foldedRepo := foldedOut["repository_id"].(string)
	foldedRef := Request{ExecutionID: foldedOut["execution_id"].(string), Generation: foldedOut["generation"].(int64)}
	grantNamed(t, f.s, f.account, foldedRepo, "ro")

	_, hiddenOut := thirdReadRepository(t, f.s, "hidden-filter-repo")
	hiddenRepo := hiddenOut["repository_id"].(string)
	hiddenRef := Request{ExecutionID: hiddenOut["execution_id"].(string), Generation: hiddenOut["generation"].(int64)}
	call(t, f.s, "claim", claimRequest(hiddenRef, "hid", "src/secret.go", "exact"))

	// Third readable repository holding a repo-wide prefix "" claim, so holder1 and h2Req in f.repo don't conflict with it.
	_, wideOut := thirdReadRepository(t, f.s, "wide-claims-repo")
	wideRepo := wideOut["repository_id"].(string)
	wideRef := Request{ExecutionID: wideOut["execution_id"].(string), Generation: wideOut["generation"].(int64)}
	grantNamed(t, f.s, f.account, wideRepo, "ro")
	wide := claimRequest(wideRef, "c-wide", "", "prefix")
	wide.RepoWide = true
	call(t, f.s, "claim", wide)

	// Sensitive repo claims: directory prefix "internal" (holder1), plus non-overlapping h2Req claims
	// ("internal/store/api.go" also on holder1 so it overlaps its own prefix cleanly), non-prefix exact "doc",
	// sibling "internal2/x.go", and literal SQL wildcard paths.
	call(t, f.s, "claim", claimRequest(holder1, "c-dir", "internal", "prefix"))
	call(t, f.s, "claim", claimRequest(holder1, "c-exact", "internal/store/api.go", "exact"))
	call(t, f.s, "claim", claimRequest(h2Req, "c-doc-exact", "doc", "exact"))
	call(t, f.s, "claim", claimRequest(h2Req, "c-sib", "internal2/x.go", "exact"))
	call(t, f.s, "touch", touchRequest(h2Req, "c-wild-hit", "wild%_dir/file%_1.go"))
	call(t, f.s, "touch", touchRequest(h2Req, "c-wild-miss", "wildXYdir/fileXY1.go"))
	call(t, f.s, "touch", touchRequest(h2Req, "c-sens-case", "Src/Straße.go"))

	// Folded repo claims: Unicode ß / SS caseless match.
	call(t, f.s, "touch", touchRequest(foldedRef, "f-case", "Src/Straße.go"))
	call(t, f.s, "claim", claimRequest(foldedRef, "f-dir", "Pkg/Sub", "prefix"))

	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	pathsOf := func(req Request) []string {
		t.Helper()
		out, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", req)
		if err != nil {
			t.Fatalf("ui_claims(%+v): %v", req, err)
		}
		var got []string
		for _, c := range out["claims"].([]map[string]any) {
			got = append(got, c["path"].(string))
		}
		return got
	}

	// Filter by agent_id, holder, kind and origin.
	if got := pathsOf(Request{ConnectorAgentID: f.agent}); !slices.Equal(got, []string{"internal", "internal/store/api.go"}) {
		t.Fatalf("agent_id filter wrong: %v", got)
	}
	if got := pathsOf(Request{Agent: h2Name, ConnectorClaimOrigin: "explicit"}); !slices.Equal(got, []string{"doc", "internal2/x.go"}) {
		t.Fatalf("holder+origin=explicit wrong: %v", got)
	}
	if got := pathsOf(Request{ConnectorAgentID: h2ID, ConnectorClaimOrigin: "auto", Kind: "exact"}); !slices.Equal(got, []string{"wild%_dir/file%_1.go", "wildXYdir/fileXY1.go", "Src/Straße.go"}) {
		t.Fatalf("agent_id+origin=auto+kind=exact wrong: %v", got)
	}
	if got := pathsOf(Request{RepositoryID: f.repo, Kind: "prefix"}); !slices.Equal(got, []string{"internal"}) {
		t.Fatalf("kind=prefix wrong: %v", got)
	}

	// Repo-wide empty prefix "" covers arbitrary paths and subtrees in wideRepo.
	if got := pathsOf(Request{RepositoryID: wideRepo, Path: "any/deep/file.go"}); !slices.Equal(got, []string{""}) {
		t.Fatalf("repo-wide path coverage wrong: %v", got)
	}
	if got := pathsOf(Request{RepositoryID: wideRepo, ConnectorPathPrefix: "any/deep"}); !slices.Equal(got, []string{""}) {
		t.Fatalf("repo-wide path_prefix coverage wrong: %v", got)
	}

	// path filter: matches exact path plus enclosing directory prefix, not siblings.
	if got := pathsOf(Request{RepositoryID: f.repo, Path: "internal/store/api.go"}); !slices.Equal(got, []string{"internal", "internal/store/api.go"}) {
		t.Fatalf("path coverage filter wrong: %v", got)
	}
	// An exact claim on "doc" does NOT cover "doc/readme.md".
	if got := pathsOf(Request{RepositoryID: f.repo, Path: "doc/readme.md"}); len(got) != 0 {
		t.Fatalf("non-prefix parent matched child path: %v", got)
	}

	// path_prefix filter: matches subtree children, exact dir match, and enclosing prefixes.
	if got := pathsOf(Request{RepositoryID: f.repo, ConnectorPathPrefix: "internal/store/"}); !slices.Equal(got, []string{"internal", "internal/store/api.go"}) {
		t.Fatalf("path_prefix subtree filter wrong: %v", got)
	}
	if got := pathsOf(Request{RepositoryID: f.repo, ConnectorPathPrefix: "doc/sub"}); len(got) != 0 {
		t.Fatalf("path_prefix matched non-prefix parent exact claim: %v", got)
	}

	// Literal % and _ in path and path_prefix never act as SQL LIKE wildcards.
	if got := pathsOf(Request{RepositoryID: f.repo, Path: "wild%_dir/file%_1.go"}); !slices.Equal(got, []string{"wild%_dir/file%_1.go"}) {
		t.Fatalf("path wildcard literal check wrong: %v", got)
	}
	if got := pathsOf(Request{RepositoryID: f.repo, ConnectorPathPrefix: "wild%_dir"}); !slices.Equal(got, []string{"wild%_dir/file%_1.go"}) {
		t.Fatalf("path_prefix wildcard literal check wrong: %v", got)
	}

	// Case policy: sensitive repository rejects wrong-case match, while folded repository matches Unicode caselessly (ß == SS).
	if got := pathsOf(Request{RepositoryID: f.repo, Path: "src/STRASSE.GO"}); len(got) != 0 {
		t.Fatalf("sensitive repo matched folded case: %v", got)
	}
	if got := pathsOf(Request{RepositoryID: foldedRepo, Path: "src/STRASSE.GO"}); !slices.Equal(got, []string{"Src/Straße.go"}) {
		t.Fatalf("folded repo failed Unicode caseless path match: %v", got)
	}
	if got := pathsOf(Request{RepositoryID: foldedRepo, ConnectorPathPrefix: "pkg/sub/deep"}); !slices.Equal(got, []string{"Pkg/Sub"}) {
		t.Fatalf("folded repo failed caseless enclosing prefix match: %v", got)
	}

	// Invalid filters return bad_request; unknown/unreadable repository_id returns not_found before cursor check.
	for _, bad := range []Request{
		{Kind: "glob"},
		{ConnectorClaimOrigin: "manual"},
		{Path: "../escape.go"},
		{Path: "/abs.go"},
		{Path: "bad\nline.go"},
		{Path: "c:/win.go"},
		{ConnectorPathPrefix: "../escape"},
		{ConnectorPathPrefix: `back\slash`},
		{ConnectorPathPrefix: "tab\there"},
	} {
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", bad)
		consoleError(t, err, "bad_request")
	}
	for _, badRepo := range []string{hiddenRepo, "rp_missing"} {
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{RepositoryID: badRepo, Before: "!!!"})
		consoleError(t, err, "not_found")
	}

	// Revoking repository access between pages drops that repository's claims immediately.
	// With wideRepo ("") and foldedRepo ("Src/Straße.go") both matching path="src/STRASSE.GO", page 1 returns wideRepo's "" and a continuation cursor.
	page1, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Path: "src/STRASSE.GO", Limit: 1})
	if err != nil || len(page1["claims"].([]map[string]any)) != 1 || page1["next"] == nil {
		t.Fatalf("expected 2-repo page 1 with continuation, got %v %v", page1, err)
	}
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", f.account.ID, foldedRepo); err != nil {
		t.Fatal(err)
	}
	page2, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Path: "src/STRASSE.GO", Limit: 1, Before: page1["next"].(string)})
	if err != nil || len(page2["claims"].([]map[string]any)) != 0 || page2["next"] != nil {
		t.Fatalf("revoked foldedRepo leaked on page 2: %v %v", page2, err)
	}
}

func TestConnectorClaimsCrossRepositoryHolderScope(t *testing.T) {
	f := newConnectorFixture(t)
	readableHolder := fixtureExecutionRef(t, f)
	var readableName string
	if err := f.s.db.QueryRow("SELECT name FROM Agent WHERE id=?", f.agent).Scan(&readableName); err != nil {
		t.Fatal(err)
	}

	// Unreadable repository with a labeled agent.
	_, hiddenOut := thirdReadRepository(t, f.s, "cross-hidden-home")
	hiddenAgentID := hiddenOut["agent"].(map[string]any)["id"].(string)
	hiddenAgentName := hiddenOut["agent"].(map[string]any)["name"].(string)
	hiddenRef := Request{ExecutionID: hiddenOut["execution_id"].(string), Generation: hiddenOut["generation"].(int64)}
	if _, err := f.s.db.Exec("UPDATE Agent SET label='Private Home Label' WHERE id=?", hiddenAgentID); err != nil {
		t.Fatal(err)
	}

	// Direction 1 (ADR 033): hidden agent places a cross-repository claim in readable f.repo.
	call(t, f.s, "claim_batch", batchRequest(hiddenRef, "cross-into-readable", nil, ClaimGroup{
		Worktree:   "/repo/readable-sub",
		WorktreeID: "dev:readable-sub",
		RemoteURL:  "https://example.com/team/project.git",
		RootCommit: "root",
		Claims:     []ClaimSpec{{Kind: "exact", Path: "sub/from-hidden.go"}},
	}))

	// Direction 2 (ADR 033): readable agent places a cross-repository claim in unreadable hiddenRepo.
	call(t, f.s, "claim_batch", batchRequest(readableHolder, "cross-into-hidden", nil, ClaimGroup{
		Worktree:   "/repo/hidden-sub",
		WorktreeID: "dev:hidden-sub",
		RemoteURL:  "https://example.invalid/cross-hidden-home.git",
		RootCommit: "cross-hidden-home",
		Claims:     []ClaimSpec{{Kind: "exact", Path: "sub/into-hidden.go"}},
	}))

	memberPrincipal := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	// Member sees the claim in readable f.repo (with holder name), NEVER sees holder_id or holder_label
	// from hiddenRepo, and NEVER sees readableHolder's claim in unreadable hiddenRepo.
	out, err := f.s.CallAuthorized(t.Context(), memberPrincipal, "ui_claims", Request{})
	if err != nil {
		t.Fatal(err)
	}
	rows := out["claims"].([]map[string]any)
	if len(rows) != 1 || rows[0]["repository_id"] != f.repo || rows[0]["path"] != "sub/from-hidden.go" ||
		rows[0]["holder"] != hiddenAgentName || rows[0]["holder_id"] != nil || rows[0]["holder_label"] != nil {
		t.Fatalf("unexpected cross-repo member projection: %v", rows)
	}

	// Filtering by hiddenAgentID returns 0 claims for member (no hidden ag_... oracle),
	// and filtering by readableHolder (f.agent / readableName) returns 0 claims because its claim is in hiddenRepo.
	for _, req := range []Request{
		{ConnectorAgentID: hiddenAgentID},
		{ConnectorAgentID: f.agent},
		{Agent: readableName},
	} {
		filtered, err := f.s.CallAuthorized(t.Context(), memberPrincipal, "ui_claims", req)
		if err != nil || len(filtered["claims"].([]map[string]any)) != 0 {
			t.Fatalf("req %+v leaked cross-repo state: %v %v", req, filtered, err)
		}
	}
	// Filtering by visible holder name matches the visible claim in f.repo while still withholding holder_id/holder_label.
	byHolder, err := f.s.CallAuthorized(t.Context(), memberPrincipal, "ui_claims", Request{Agent: hiddenAgentName})
	if err != nil || len(byHolder["claims"].([]map[string]any)) != 1 || byHolder["claims"].([]map[string]any)[0]["holder_id"] != nil {
		t.Fatalf("byHolder cross-repo wrong: %v %v", byHolder, err)
	}

	// An operator (who can read both repositories) sees both claims, including hiddenAgentID and holder_label.
	operator := createTestConsoleAccount(t, f.s, "Cross Operator", "operator")
	opOut, err := f.s.CallConsole(t.Context(), readConsolePrincipal(t, f.s, operator), "ui_claims", Request{ConnectorAgentID: hiddenAgentID})
	if err != nil {
		t.Fatal(err)
	}
	opRows := opOut["claims"].([]map[string]any)
	if len(opRows) != 1 || opRows[0]["holder_id"] != hiddenAgentID || opRows[0]["holder_label"] != "Private Home Label" {
		t.Fatalf("operator missed cross-repo holder_id/holder_label: %v", opRows)
	}
}

func TestConnectorClaimsCursorEncryptionScopeAndTamperRejection(t *testing.T) {
	f := newConnectorFixture(t)
	holder := fixtureExecutionRef(t, f)
	call(t, f.s, "claim", claimRequest(holder, "c1", "a.go", "exact"))
	call(t, f.s, "claim", claimRequest(holder, "c2", "b.go", "exact"))

	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	other := f.anotherPerson(t, 1)
	grantNamed(t, f.s, other.account, f.repo, "ro")
	pOther := ConnectorPrincipalFor(other.tokens(t, ConnectorScopeRead, 2).AccessToken, connectorTestResource)

	page1, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	validCursor := page1["next"].(string)

	raw, err := base64.RawURLEncoding.DecodeString(validCursor)
	if err != nil {
		t.Fatal(err)
	}
	flippedBody := slices.Clone(raw)
	flippedBody[14] ^= 0x80
	flippedTag := slices.Clone(raw)
	flippedTag[len(flippedTag)-1] ^= 0x01

	// Construct valid AEAD ciphertexts under the store's actual key for wrong version (v=2) and fence=0.
	var storeKey []byte
	if err := f.s.db.QueryRow("SELECT key FROM ConnectorKey WHERE id=1").Scan(&storeKey); err != nil {
		t.Fatal(err)
	}
	aead := claimsCursorAEAD(storeKey)
	rawScope, _ := json.Marshal([]string{"ui-claims", f.account.ID, "", "", "", "", "", "", ""})
	scopeHash := sha256.Sum256(rawScope)

	var v2Plain [connectorClaimsCursorPlainLen]byte
	v2Plain[0] = 2
	binary.BigEndian.PutUint64(v2Plain[1:], 1)
	var nonce [12]byte
	_, _ = rand.Read(nonce[:])
	wrongVersionCursor := base64.RawURLEncoding.EncodeToString(aead.Seal(nonce[:], nonce[:], v2Plain[:], scopeHash[:]))
	zeroFenceCursor := encodeClaimsCursor(aead, scopeHash, 0)

	for name, tc := range map[string]struct {
		principal Principal
		req       Request
	}{
		"malformed base64":    {p, Request{Before: "!!!"}},
		"short cursor":        {p, Request{Before: base64.RawURLEncoding.EncodeToString([]byte("short"))}},
		"wrong version":       {p, Request{Before: wrongVersionCursor}},
		"tampered ciphertext": {p, Request{Before: base64.RawURLEncoding.EncodeToString(flippedBody)}},
		"tampered tag":        {p, Request{Before: base64.RawURLEncoding.EncodeToString(flippedTag)}},
		"authenticated zero":  {p, Request{Before: zeroFenceCursor}},
		"changed repo":        {p, Request{RepositoryID: f.repo, Before: validCursor}},
		"changed agent_id":    {p, Request{ConnectorAgentID: f.agent, Before: validCursor}},
		"changed holder":      {p, Request{Agent: "other", Before: validCursor}},
		"changed path":        {p, Request{Path: "a.go", Before: validCursor}},
		"changed path_prefix": {p, Request{ConnectorPathPrefix: "src", Before: validCursor}},
		"changed kind":        {p, Request{Kind: "exact", Before: validCursor}},
		"changed origin":      {p, Request{ConnectorClaimOrigin: "explicit", Before: validCursor}},
		"different account":   {pOther, Request{Before: validCursor}},
	} {
		if _, err := f.s.CallAuthorized(t.Context(), tc.principal, "ui_claims", tc.req); err == nil {
			t.Errorf("%s: accepted invalid cursor", name)
		} else {
			consoleError(t, err, "bad_request")
		}
	}

	// Normal restart preserves ConnectorKey and recovering claim liveness, so restartCursor still works via console session.
	consolePrincipal := readConsolePrincipal(t, f.s, f.account)
	consolePage1, err := f.s.CallConsole(t.Context(), consolePrincipal, "ui_claims", Request{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	restartCursor := consolePage1["next"].(string)
	f.s = restart(t, f.s, f.file, f.clock)
	consolePage2, err := f.s.CallConsole(t.Context(), consolePrincipal, "ui_claims", Request{Limit: 1, Before: restartCursor})
	if err != nil || len(consolePage2["claims"].([]map[string]any)) != 1 || consolePage2["claims"].([]map[string]any)[0]["path"] != "b.go" {
		t.Fatalf("cursor did not survive normal restart: %v %v", consolePage2, err)
	}
}

func TestConnectorClaimsBoundsSQLAndAuthorization(t *testing.T) {
	f := newConnectorFixture(t)
	holder := fixtureExecutionRef(t, f)
	call(t, f.s, "messages", sendTo(holder, "m1", "unrelated mail", "human"))
	call(t, f.s, "claim", claimRequest(holder, "c1", "src/a.go", "exact"))
	call(t, f.s, "claim", claimRequest(holder, "c2", "src/b.go", "exact"))
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	page1, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Limit: 1})
	if err != nil {
		t.Fatal(err)
	}
	cursor := page1["next"].(string)

	// Zero Message or Delivery queries on ui_claims; continuation uses INTEGER PRIMARY KEY seek on Claim.
	tracer := traceConnectorReads(t, f)
	tracer.reset(true)
	if _, err := f.s.CallAuthorized(t.Context(), p, "ui_claims", Request{Before: cursor, Limit: 1}); err != nil {
		t.Fatal(err)
	}
	var claimQuery sqlStatementRecord
	for _, rec := range tracer.snapshot() {
		for _, table := range []string{"Message", "Delivery"} {
			if strings.Contains(rec.SQL, "FROM "+table) || strings.Contains(rec.SQL, "JOIN "+table) {
				t.Errorf("ui_claims touched unrelated table %s: %s", table, rec.SQL)
			}
		}
		if strings.Contains(rec.SQL, "FROM Claim c") {
			claimQuery = rec
		}
	}
	if claimQuery.SQL == "" {
		t.Fatal("ui_claims did not execute Claim query")
	}
	details := queryPlan(t, f.s, claimQuery.SQL, claimQuery.Args...)
	if !slices.Contains(details, "SEARCH c USING INTEGER PRIMARY KEY (rowid>?)") {
		t.Fatalf("expected INTEGER PRIMARY KEY rowid seek on continuation, got %v", details)
	}
	for _, step := range details {
		if strings.Contains(step, "USE TEMP B-TREE") {
			t.Fatalf("unexpected temp B-tree sort in ui_claims plan: %v", details)
		}
	}

	// Authorization & cancellation.
	expectError(t, f.s, "ui_claims", Request{}, "forbidden")
	_, err = f.s.CallAuthorized(t.Context(), Principal{Kind: OwnerPrincipal}, "ui_claims", Request{})
	consoleError(t, err, "forbidden")
	other := f.anotherAssistant(t)
	noRead := ConnectorPrincipalFor(other.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	if _, err := f.s.db.Exec("UPDATE ConnectorGrant SET access_scopes='offline_access' WHERE client_id=?", other.client.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), noRead, "ui_claims", Request{})
	consoleError(t, err, "insufficient_scope")

	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracer.setQueryHook(func(q string) {
		if strings.Contains(q, "FROM Claim c") {
			cancel()
		}
	})
	if out, err := f.s.CallAuthorized(ctx, p, "ui_claims", Request{}); out != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ui_claims returned (%v, %v), want (nil, Canceled)", out, err)
	}
}

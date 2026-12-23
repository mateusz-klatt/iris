package store

import (
	"context"
	"errors"
	"fmt"
	"slices"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

func batchRequest(r Request, key string, claims []ClaimSpec, groups ...ClaimGroup) Request {
	r.Key = key
	r.Claims = claims
	r.Groups = groups
	return r
}

func TestExplicitBatchClaimsAndRelease(t *testing.T) {
	s, clock, _ := testStore(t)
	a, ar := session(t, s, 1)
	b, _ := session(t, s, 2)
	repo := ar["repository_id"].(string)

	req := batchRequest(a, "batch-1", []ClaimSpec{
		{Kind: "exact", Path: "a.go"},
		{Kind: "prefix", Path: "pkg/sub/"},
	})
	req.TTLS = 120
	out := call(t, s, "claim_batch", req)
	claims := out["claims"].([]map[string]any)
	if len(claims) != 2 {
		t.Fatalf("got %d claims, want 2: %v", len(claims), out)
	}
	if claims[0]["repository_id"] != repo || claims[0]["kind"] != "exact" || claims[0]["path"] != "a.go" {
		t.Fatalf("claim[0]=%v", claims[0])
	}
	if claims[1]["repository_id"] != repo || claims[1]["kind"] != "prefix" || claims[1]["path"] != "pkg/sub" {
		t.Fatalf("claim[1]=%v", claims[1])
	}
	if claims[0]["fence"] == claims[1]["fence"] || claims[0]["token"] == claims[1]["token"] {
		t.Fatalf("expected distinct fence and token per path: %v", claims)
	}
	wantExpiry := clock.Now().Add(120 * time.Second).UTC().Format(time.RFC3339)
	if claims[0]["expires_at"] != wantExpiry || claims[1]["expires_at"] != wantExpiry {
		t.Fatalf("expires_at mismatch: %v, want %s", claims, wantExpiry)
	}

	// Both paths block another Execution.
	expectError(t, s, "claim", claimRequest(b, "c1", "a.go", "exact"), "conflict")
	expectError(t, s, "claim", claimRequest(b, "c2", "pkg/sub/file.go", "exact"), "conflict")

	// Release first claim by its fence and token; second stays held.
	call(t, s, "release", Request{
		ExecutionID: a.ExecutionID,
		Generation:  a.Generation,
		Fence:       number(claims[0]["fence"]),
		Token:       claims[0]["token"].(string),
	})
	call(t, s, "claim", claimRequest(b, "c3", "a.go", "exact"))
	expectError(t, s, "claim", claimRequest(b, "c4", "pkg/sub/file.go", "exact"), "conflict")

	// Release remaining via all=true.
	call(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, All: true})
	call(t, s, "claim", claimRequest(b, "c5", "pkg/sub/file.go", "exact"))
}

func TestExplicitBatchAllOrNothingConflictsAcrossRepos(t *testing.T) {
	s, _, _ := testStore(t)
	parent, parentRepo := register(t, s, "parent", "/src/snapper", superRemote, "snapper-root")
	otherSuper, _ := register(t, s, "other-super", "/src/other", superRemote, "snapper-root")
	child, childRepo := register(t, s, "child", "/src/frontend", frontendRemote, "frontend-root")

	// Hold one path in superproject and one path in submodule.
	call(t, s, "claim", claimRequest(otherSuper, "hold-super", "held.go", "exact"))
	call(t, s, "touch", touchRequest(child, "hold-child", "src/held.ts"))

	// Request 4 paths: 2 free, 2 conflicting (1 super, 1 submodule).
	feGroup := submodule()
	feGroup.Prefix = "frontend"
	feGroup.Claims = []ClaimSpec{
		{Kind: "exact", Path: "frontend/src/free.ts"},
		{Kind: "exact", Path: "frontend/src/held.ts"},
	}
	batch := batchRequest(parent, "all-or-nothing", []ClaimSpec{
		{Kind: "exact", Path: "free.go"},
		{Kind: "exact", Path: "held.go"},
	}, feGroup)

	_, err := s.Call(context.Background(), "claim_batch", batch)
	var e *Error
	if !errors.As(err, &e) || e.Code != "conflict" {
		t.Fatalf("got %v, want conflict", err)
	}
	if !strings.Contains(e.Message, "(2 conflicts in total.)") || !strings.Contains(e.Message, "No paths were claimed.") {
		t.Fatalf("unexpected conflict message: %q", e.Message)
	}
	details := e.Details.(map[string]any)
	conflicts := details["conflicts"].([]map[string]any)
	if len(conflicts) != 2 {
		t.Fatalf("got %d conflicts, want 2: %v", len(conflicts), conflicts)
	}
	if conflicts[0]["repository_id"] != parentRepo || conflicts[0]["path"] != "held.go" || conflicts[0]["claimed_path"] != "held.go" {
		t.Fatalf("conflict[0]=%v", conflicts[0])
	}
	if conflicts[1]["repository_id"] != childRepo || conflicts[1]["path"] != "src/held.ts" || conflicts[1]["claimed_path"] != "src/held.ts" {
		t.Fatalf("conflict[1]=%v", conflicts[1])
	}
	for _, c := range conflicts {
		for _, field := range []string{"fence", "holder", "origin", "expires_at", "claim_expires_at", "kind"} {
			if _, ok := c[field]; !ok {
				t.Fatalf("conflict missing %q: %v", field, c)
			}
		}
	}

	// Zero claims were granted: the free paths remain unclaimed.
	if n := count(t, s, "SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL", parent.ExecutionID); n != 0 {
		t.Fatalf("parent holds %d claims after refused batch, want 0", n)
	}
	call(t, s, "claim", claimRequest(otherSuper, "take-free-super", "free.go", "exact"))
	call(t, s, "claim", claimRequest(child, "take-free-fe", "src/free.ts", "exact"))

	// Single-conflict message branch (no "(N conflicts in total.)").
	singleConflict := batchRequest(parent, "one-conflict", []ClaimSpec{{Kind: "exact", Path: "free.go"}})
	_, err = s.Call(context.Background(), "claim_batch", singleConflict)
	if !errors.As(err, &e) || e.Code != "conflict" || strings.Contains(e.Message, "conflicts in total") || !strings.Contains(e.Message, "No paths were claimed.") {
		t.Fatalf("unexpected single-conflict error: %v", err)
	}

	// Waiter was persisted on refusal and wakes when the holder releases.
	call(t, s, "release", Request{ExecutionID: otherSuper.ExecutionID, Generation: otherSuper.Generation, All: true})
	att := call(t, s, "events", Request{ExecutionID: parent.ExecutionID, Generation: parent.Generation, Attention: true})["attention"].(map[string]any)
	if att["available"] == 0 {
		t.Fatalf("expected waiter wake after holder release, got attention=%v", att)
	}
}

func TestExplicitBatchSubmoduleGroupingAndWin32Paths(t *testing.T) {
	s, _, _ := testStore(t)
	parent, parentRepo := register(t, s, "parent", "/src/snapper", superRemote, "snapper-root")
	_, childRepo := register(t, s, "child", "/src/frontend", frontendRemote, "frontend-root")

	// In a Windows checkout the names lose the endings that Windows strips before the prefix is cut.
	// It keeps the space of a name in the middle of a path.
	winSub := ClaimGroup{
		Worktree:   `C:\src\snapper\frontend`,
		WorktreeID: "dev:win-fe",
		CommonDir:  `C:\src\snapper\.git\modules\frontend`,
		RemoteURL:  frontendRemote,
		RootCommit: "frontend-root",
		Branch:     "feature",
		Prefix:     "frontend",
		Claims: []ClaimSpec{
			{Kind: "exact", Path: "frontend./src /app.ts."},
			{Kind: "prefix", Path: "frontend/lib"},
		},
	}
	// Group without prefix uses paths relative to that group's worktree directly.
	directSub := submodule()
	directSub.WorktreeID = "dev:fe-direct"
	directSub.Claims = []ClaimSpec{
		{Kind: "exact", Path: "direct/file.ts"},
	}

	out := call(t, s, "claim_batch", batchRequest(parent, "grouped", []ClaimSpec{
		{Kind: "exact", Path: "README.md"},
	}, winSub, directSub))
	claims := out["claims"].([]map[string]any)
	if len(claims) != 4 {
		t.Fatalf("got %d claims, want 4: %v", len(claims), claims)
	}
	if claims[0]["repository_id"] != parentRepo || claims[0]["path"] != "README.md" {
		t.Fatalf("claim[0]=%v", claims[0])
	}
	if claims[1]["repository_id"] != childRepo || claims[1]["path"] != "src /app.ts" {
		t.Fatalf("claim[1]=%v", claims[1])
	}
	if claims[2]["repository_id"] != childRepo || claims[2]["kind"] != "prefix" || claims[2]["path"] != "lib" {
		t.Fatalf("claim[2]=%v", claims[2])
	}
	if claims[3]["repository_id"] != childRepo || claims[3]["path"] != "direct/file.ts" {
		t.Fatalf("claim[3]=%v", claims[3])
	}

	// A retry of the granted key that adds paths to a group is refused, not replayed: paths are
	// not in the idempotency fingerprint, so a replay would drop them without a word.
	withPaths := directSub
	withPaths.Paths = []string{"direct/other.ts"}
	expectError(t, s, "claim_batch", batchRequest(parent, "grouped", []ClaimSpec{
		{Kind: "exact", Path: "README.md"},
	}, winSub, withPaths), "bad_request")

	// Path outside prefix is refused.
	badPrefix := submodule()
	badPrefix.Prefix = "frontend"
	badPrefix.Claims = []ClaimSpec{{Kind: "exact", Path: "other/x.ts"}}
	expectError(t, s, "claim_batch", batchRequest(parent, "bad-prefix", nil, badPrefix), "bad_request")

	// Ambiguous checkout fails the entire batch and claims nothing.
	ambig := ClaimGroup{Worktree: "/unknown/ambig", RemoteURL: frontendRemote, Prefix: "sub", Claims: []ClaimSpec{{Kind: "exact", Path: "sub/x.ts"}}}
	// Create a second distinct repository with the same remote so resolution is ambiguous.
	register(t, s, "other-fe", "/src/other-fe", frontendRemote, "other-root")
	expectError(t, s, "claim_batch", batchRequest(parent, "ambig", []ClaimSpec{{Kind: "exact", Path: "unclaimed.go"}}, ambig), "ambiguous")
	if n := count(t, s, "SELECT COUNT(*) FROM Claim WHERE execution_id=? AND path='unclaimed.go' AND revoked_ms IS NULL", parent.ExecutionID); n != 0 {
		t.Fatalf("ambiguous group still granted own claim")
	}
}

func TestExplicitBatchDedupUpgradeAndNeverDowngrades(t *testing.T) {
	s, clock, _ := testStore(t)
	a, ar := session(t, s, 1)
	b, _ := session(t, s, 2)
	repo := ar["repository_id"].(string)

	// Enable worktree auto_claim_scope so we also exercise revokeAutoSiblings on exact explicit upgrade.
	call(t, s, "policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})

	// a holds an auto claim on "auto.go" in w1 and another auto sibling in w2.
	call(t, s, "touch_files", filesTouch(a, "auto-w1", ClaimGroup{
		Worktree: "/repo/w1", WorktreeID: "dev:w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "main", Paths: []string{"auto.go"},
	}))
	call(t, s, "touch_files", filesTouch(a, "auto-w2", ClaimGroup{
		Worktree: "/repo/w2", WorktreeID: "dev:w2", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "other", Paths: []string{"auto.go"},
	}))
	// a also holds an explicit claim on "kept.go".
	kept := call(t, s, "claim", claimRequest(a, "kept-exp", "kept.go", "exact"))
	keptFence := number(kept["fence"])

	// Batch includes:
	// - duplicate "auto.go" across two checkouts (w1 and w2) -> deduplicated with ambiguousLocation
	// - exact + prefix on same path "kept.go" -> kept distinct by kind, exact reuses keptFence
	// - fresh "fresh.go"
	// - same path in different case "FRESH.GO" -> deduplicated under folded policy
	g1 := ClaimGroup{Worktree: "/repo/w1", WorktreeID: "dev:w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Claims: []ClaimSpec{{Kind: "exact", Path: "auto.go"}}}
	g2 := ClaimGroup{Worktree: "/repo/w2", WorktreeID: "dev:w2", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Claims: []ClaimSpec{{Kind: "exact", Path: "AUTO.GO"}}}
	clock.advance(time.Minute)
	out := call(t, s, "claim_batch", batchRequest(a, "upgrade", []ClaimSpec{
		{Kind: "exact", Path: "kept.go"},
		{Kind: "prefix", Path: "kept.go"},
		{Kind: "exact", Path: "fresh.go"},
		{Kind: "exact", Path: "./FRESH.GO"},
	}, g1, g2))

	claims := out["claims"].([]map[string]any)
	if len(claims) != 4 {
		t.Fatalf("got %d deduplicated claims, want 4: %v", len(claims), claims)
	}
	if number(claims[0]["fence"]) != keptFence {
		t.Fatalf("kept.go did not reuse its fence %d: %v", keptFence, claims[0])
	}

	// Verify auto.go became explicit, its w2 sibling was revoked, and it never downgrades back to auto on touch.
	var origin string
	if err := s.db.QueryRow("SELECT origin FROM Claim WHERE fence=?", number(claims[3]["fence"])).Scan(&origin); err != nil || origin != "explicit" {
		t.Fatalf("auto.go origin=%q err=%v", origin, err)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM Claim WHERE execution_id=? AND path_key='auto.go' AND revoked_ms IS NULL", a.ExecutionID); n != 1 {
		t.Fatalf("expected 1 live auto.go claim after sibling revocation, got %d", n)
	}
	call(t, s, "touch", touchRequest(a, "touch-after", "auto.go"))
	if err := s.db.QueryRow("SELECT origin FROM Claim WHERE fence=?", number(claims[3]["fence"])).Scan(&origin); err != nil || origin != "explicit" {
		t.Fatalf("explicit claim downgraded after touch: origin=%q err=%v", origin, err)
	}

	// Related parent/child Executions do not conflict with each other in claim_batch.
	childOut := call(t, s, "sessions", Request{
		Client: "codex", Host: "host", Cwd: "/repo/child", Worktree: "/repo/child",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
		SessionID: "child", ParentSessionID: "1", Source: "hook",
	})
	child := Request{ExecutionID: childOut["execution_id"].(string), Generation: childOut["generation"].(int64)}
	call(t, s, "claim_batch", batchRequest(child, "child-batch", []ClaimSpec{{Kind: "exact", Path: "fresh.go"}}))

	// Unrelated b conflicts on all held paths.
	_, err := s.Call(context.Background(), "claim_batch", batchRequest(b, "b-try", []ClaimSpec{{Kind: "exact", Path: "fresh.go"}}))
	var e *Error
	if !errors.As(err, &e) || e.Code != "conflict" {
		t.Fatalf("got %v, want conflict", err)
	}
}

func TestExplicitBatchLimitsAndValidation(t *testing.T) {
	s, _, _ := testStore(t)
	a, _ := session(t, s, 1)

	// 0 items and empty group -> bad_request.
	expectError(t, s, "claim_batch", batchRequest(a, "empty", nil), "bad_request")
	expectError(t, s, "claim_batch", batchRequest(a, "empty-grp", nil, ClaimGroup{Worktree: "/repo/w1"}), "bad_request")
	// A group's paths belong in claims; paths, used by the touch routes, are refused, not ignored.
	expectError(t, s, "claim_batch", batchRequest(a, "grp-paths", nil, ClaimGroup{Worktree: "/repo/w1", Paths: []string{"b.go"}, Claims: []ClaimSpec{{Kind: "exact", Path: "a.go"}}}), "bad_request")

	// Bad TTL, bad kind, control char, parent traversal, repo_wide gate.
	badTTLNeg := batchRequest(a, "ttl-neg", []ClaimSpec{{Kind: "exact", Path: "a.go"}})
	badTTLNeg.TTLS = -1
	expectError(t, s, "claim_batch", badTTLNeg, "bad_request")

	badTTLBig := batchRequest(a, "ttl-big", []ClaimSpec{{Kind: "exact", Path: "a.go"}})
	badTTLBig.TTLS = 86400*365 + 1
	expectError(t, s, "claim_batch", badTTLBig, "bad_request")

	expectError(t, s, "claim_batch", batchRequest(a, "bad-kind", []ClaimSpec{{Kind: "glob", Path: "a.go"}}), "bad_request")
	expectError(t, s, "claim_batch", batchRequest(a, "ctrl", []ClaimSpec{{Kind: "exact", Path: "a\nb"}}), "bad_request")
	expectError(t, s, "claim_batch", batchRequest(a, "trav", []ClaimSpec{{Kind: "exact", Path: "../a"}}), "bad_request")
	expectError(t, s, "claim_batch", batchRequest(a, "wide-no-flag", []ClaimSpec{{Kind: "prefix", Path: "."}}), "bad_request")

	wide := batchRequest(a, "wide-ok", []ClaimSpec{{Kind: "prefix", Path: "."}})
	wide.RepoWide = true
	call(t, s, "claim_batch", wide)
	call(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, All: true})

	// Per-call limit: 100 succeeds, 101 fails even if duplicates would bring unique count <= 100.
	hundred := make([]ClaimSpec, maxBatchClaims)
	for i := range hundred {
		hundred[i] = ClaimSpec{Kind: "exact", Path: fmt.Sprintf("b-%03d.go", i)}
	}
	tooMany := append(slices.Clone(hundred), ClaimSpec{Kind: "exact", Path: "b-000.go"})
	expectError(t, s, "claim_batch", batchRequest(a, "over-100", tooMany), "bad_request")
	call(t, s, "claim_batch", batchRequest(a, "exact-100", hundred))

	// Fill up to 498 live claims, then verify 500-claim Execution limit is atomic across the batch.
	pad := make([]string, 398)
	for i := range pad {
		pad[i] = fmt.Sprintf("pad-%03d.go", i)
	}
	call(t, s, "touch", touchRequest(a, "fill-498", pad...))
	expectTooLargeLimit(t, s, "claim_batch", batchRequest(a, "pass-500", []ClaimSpec{
		{Kind: "exact", Path: "new-1.go"},
		{Kind: "exact", Path: "new-2.go"},
		{Kind: "exact", Path: "new-3.go"},
	}), "claim_limit")
	if n := count(t, s, "SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL", a.ExecutionID); n != 498 {
		t.Fatalf("live claims=%d after too_large refusal, want 498", n)
	}

	// 498 + 2 new + 1 reused (auto -> explicit) = 500 succeeds.
	call(t, s, "claim_batch", batchRequest(a, "fit-500", []ClaimSpec{
		{Kind: "exact", Path: "pad-000.go"},
		{Kind: "exact", Path: "new-1.go"},
		{Kind: "exact", Path: "new-2.go"},
	}))
	if n := count(t, s, "SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL", a.ExecutionID); n != maxClaims {
		t.Fatalf("live claims=%d, want %d", n, maxClaims)
	}

	// At 500 live claims, reusing an existing claim still succeeds; adding 1 more fails.
	call(t, s, "claim_batch", batchRequest(a, "reuse-at-500", []ClaimSpec{{Kind: "exact", Path: "pad-001.go"}}))
	expectTooLargeLimit(t, s, "claim_batch", batchRequest(a, "over-500", []ClaimSpec{{Kind: "exact", Path: "new-4.go"}}), "claim_limit")

	// Missing generation / unknown execution.
	expectError(t, s, "claim_batch", Request{ExecutionID: a.ExecutionID, Key: "no-gen"}, "bad_request")
	expectError(t, s, "claim_batch", Request{ExecutionID: "ex_missing", Generation: 1, Key: "missing"}, "lost")
}

func TestExplicitBatchIdempotencyReplayAndKeyReuse(t *testing.T) {
	s, clock, file := testStore(t)
	a, _ := session(t, s, 1)

	expectError(t, s, "claim_batch", batchRequest(a, "", []ClaimSpec{{Kind: "exact", Path: "a.go"}}), "bad_request")

	sub := submodule()
	sub.WorktreeID = "dev:fe-replay"
	sub.Prefix = "fe"
	sub.Branch = "main"
	sub.Claims = []ClaimSpec{{Kind: "exact", Path: "fe/src/x.ts"}}

	req := batchRequest(a, "idem", []ClaimSpec{{Kind: "exact", Path: "a.go"}}, sub)
	first := call(t, s, "claim_batch", req)

	// Replaying with branch metadata or an established worktree alias returns the exact same result.
	reqAlias := req
	aliasSub := sub
	aliasSub.Worktree = "/alias/fe"
	aliasSub.CommonDir = "/alias/.git/modules/fe"
	aliasSub.Branch = "feature"
	reqAlias.Groups = []ClaimGroup{aliasSub}
	again := call(t, s, "claim_batch", reqAlias)
	if fmt.Sprint(again) != fmt.Sprint(first) {
		t.Fatalf("replay mismatch: got %v, want %v", again, first)
	}

	// Reusing the same key for a different request fails with key_reused.
	expectError(t, s, "claim_batch", batchRequest(a, "idem", []ClaimSpec{{Kind: "exact", Path: "other.go"}}), "key_reused")
	badTTL := req
	badTTL.TTLS = 60
	expectError(t, s, "claim_batch", badTTL, "key_reused")
	expectError(t, s, "claim", claimRequest(a, "idem", "a.go", "exact"), "key_reused")

	// Releasing one claim in the batch makes replay return lost.
	claims := first["claims"].([]map[string]any)
	call(t, s, "release", Request{
		ExecutionID: a.ExecutionID,
		Generation:  a.Generation,
		Fence:       number(claims[1]["fence"]),
	})
	expectError(t, s, "claim_batch", req, "lost")

	// Reattach after restart rotates fences, so a previously granted batch replay also returns lost.
	freshReq := batchRequest(a, "restart-key", []ClaimSpec{{Kind: "exact", Path: "keep.go"}})
	call(t, s, "claim_batch", freshReq)
	reopened := restart(t, s, file, clock)
	call(t, reopened, "sessions", Request{
		Client: "codex", Host: "host", Cwd: "/repo/w1", Worktree: "/repo/w1",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
		SessionID: "1", Generation: a.Generation, Source: "hook",
	})
	expectError(t, reopened, "claim_batch", freshReq, "lost")
}

func TestExplicitBatchConcurrentContention(t *testing.T) {
	s, _, _ := testStore(t)
	const n = 20
	reqs := make([]Request, n)
	for i := range n {
		r, _ := session(t, s, i)
		paths := []ClaimSpec{{Kind: "exact", Path: "shared/a.go"}, {Kind: "exact", Path: "shared/b.go"}}
		if i%2 == 1 {
			paths = []ClaimSpec{{Kind: "exact", Path: "shared/b.go"}, {Kind: "exact", Path: "shared/a.go"}}
		}
		reqs[i] = batchRequest(r, "race", paths)
	}
	var winners, conflicts, unexpected atomic.Int64
	var wg sync.WaitGroup
	start := make(chan struct{})
	for _, req := range reqs {
		wg.Add(1)
		go func(r Request) {
			defer wg.Done()
			<-start
			_, err := s.Call(context.Background(), "claim_batch", r)
			if err == nil {
				winners.Add(1)
				return
			}
			var e *Error
			if errors.As(err, &e) && e.Code == "conflict" {
				conflicts.Add(1)
				return
			}
			unexpected.Add(1)
		}(req)
	}
	close(start)
	wg.Wait()
	if unexpected.Load() != 0 || winners.Load() != 1 || conflicts.Load() != n-1 {
		t.Fatalf("winners=%d conflicts=%d unexpected=%d", winners.Load(), conflicts.Load(), unexpected.Load())
	}
	if live := count(t, s, "SELECT COUNT(*) FROM Claim WHERE revoked_ms IS NULL"); live != 2 {
		t.Fatalf("expected 2 live claims from single winner, got %d", live)
	}
}

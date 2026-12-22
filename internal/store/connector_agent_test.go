package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestConnectorAgentLookupStatesTimestampsAndClaims(t *testing.T) {
	f := newConnectorFixture(t)
	agentID := func(out map[string]any) string { return out["agent"].(map[string]any)["id"].(string) }
	agentName := func(out map[string]any) string { return out["agent"].(map[string]any)["name"].(string) }

	// Second readable repository (worktree auto-claim scope) + one unreadable repository.
	_, secondOut := thirdReadRepository(t, f.s, "second-readable")
	secondRepo := secondOut["repository_id"].(string)
	grantNamed(t, f.s, f.account, secondRepo, "ro")
	if _, err := f.s.db.Exec("UPDATE Repository SET auto_claim_scope='worktree' WHERE id=?", secondRepo); err != nil {
		t.Fatal(err)
	}
	_, hiddenOut := thirdReadRepository(t, f.s, "hidden-repo")
	hiddenRepo := hiddenOut["repository_id"].(string)

	// Target live agent in f.repo with label, tone, hook_seen, watch_seen, mail and claims.
	mainReq, mainOut := session(t, f.s, 2)
	mainID, mainName := agentID(mainOut), agentName(mainOut)
	if _, err := f.s.db.Exec("UPDATE Agent SET label='Lead Agent',tone='chime' WHERE id=?", mainID); err != nil {
		t.Fatal(err)
	}
	peerReq, peerOut := session(t, f.s, 3)
	peerID := agentID(peerOut)
	otherReq, otherOut := session(t, f.s, 4)
	otherID := agentID(otherOut)

	// Send 1 message from main -> peer (sets last_sent), 2 messages from peer -> main,
	// ack 1 of them (leaving unread=1), and 3 unread messages to otherID (must not affect main).
	f.clock.advance(time.Second)
	call(t, f.s, "messages", sendTo(mainReq, "m-out", "status update", peerID))
	f.clock.advance(time.Second)
	call(t, f.s, "messages", sendTo(peerReq, "m-in-1", "task 1", mainID))
	call(t, f.s, "messages", sendTo(peerReq, "m-in-2", "task 2", mainID))
	for i := range 3 {
		call(t, f.s, "messages", sendTo(otherReq, fmt.Sprintf("m-other-%d", i), "unrelated", otherID))
	}
	inboxOut := call(t, f.s, "inbox", Request{ExecutionID: mainReq.ExecutionID, Generation: mainReq.Generation, Limit: 1})
	deliveries := inboxOut["deliveries"].([]map[string]any)
	if len(deliveries) != 1 {
		t.Fatalf("expected 1 delivery from inbox(limit=1), got %v", deliveries)
	}
	call(t, f.s, "ack", Request{
		ExecutionID: mainReq.ExecutionID,
		Generation:  mainReq.Generation,
		Key:         deliveries[0]["id"].(string),
		Attempt:     number(deliveries[0]["attempt"]),
	})

	// Register additional agents covering lapsed active, lost, ended, offline (no execution) and >128-byte name.
	lapsedReq, lapsedOut := session(t, f.s, 5)
	lapsedID := agentID(lapsedOut)
	call(t, f.s, "claim", claimRequest(lapsedReq, "lapsed-claim", "src/lapsed.go", "exact"))

	lostReq, lostOut := session(t, f.s, 6)
	lostID := agentID(lostOut)

	endedReq, endedOut := session(t, f.s, 7)
	endedID := agentID(endedOut)
	call(t, f.s, "claim", claimRequest(endedReq, "ended-claim", "src/ended.go", "exact"))
	call(t, f.s, "end", endedReq)

	_, longOut := session(t, f.s, 8)
	longID := agentID(longOut)
	longName := "codex-" + strings.Repeat("h", 63) + "-" + strings.Repeat("d", 64) + "-12345678"
	if _, err := f.s.db.Exec("UPDATE Agent SET name=? WHERE id=?", longName, longID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot,label,tone) VALUES('ag_noexec','z-offline-noexec',?,'h','codex','/w/noexec',9,'','')", f.repo); err != nil {
		t.Fatal(err)
	}

	// Claims held by mainReq: 2 live in f.repo (1 untimed, 1 timed), 1 expired (un-swept), 1 revoked,
	// 2 live in secondRepo (worktree-scoped auto + ambiguousWorktree), and 1 live in hiddenRepo.
	call(t, f.s, "claim", claimRequest(mainReq, "c-main", "src/main.go", "exact"))
	timedReq := claimRequest(mainReq, "c-timed", "src/timed.go", "prefix")
	timedReq.TTLS = 30 * 60 // 30m > 16m clock advance below
	call(t, f.s, "claim", timedReq)
	expReq := claimRequest(mainReq, "c-expired", "src/expired.go", "exact")
	expReq.TTLS = 15 * 60 // still live at t+14m, un-swept expired at t+16m
	call(t, f.s, "claim", expReq)
	revOut := call(t, f.s, "claim", claimRequest(mainReq, "c-revoked", "src/revoked.go", "exact"))
	call(t, f.s, "release", Request{ExecutionID: mainReq.ExecutionID, Generation: mainReq.Generation, Fence: number(revOut["fence"])})

	if _, err := f.s.db.Exec(
		`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch,worktree_key,worktree_path,branch)
		 VALUES(?,?,'exact','cross/wt.go','cross/wt.go','auto',?,'wt_1','/repo/wt1','feat-wt'),
		       (?,?,'exact','cross/ambig.go','cross/ambig.go','auto',?,'',?,'feat-ambig'),
		       (?,?,'exact','secret/hidden.go','secret/hidden.go','explicit',?,'','','main')`,
		mainReq.ExecutionID, secondRepo, f.s.epoch,
		mainReq.ExecutionID, secondRepo, f.s.epoch, ambiguousWorktree,
		mainReq.ExecutionID, hiddenRepo, f.s.epoch,
	); err != nil {
		t.Fatal(err)
	}

	// Advance 14m, refresh mainReq (keeping it live) and set lost state, then advance 2m with NO writes
	// so lapsedReq stays stored state='active' while its deadline has passed (live=false).
	f.clock.advance(14 * time.Minute)
	call(t, f.s, "heartbeat", Request{ExecutionID: mainReq.ExecutionID, Generation: mainReq.Generation, Source: "hook"})
	nowSeen := f.clock.Now().UnixMilli()
	wantHookSeen := time.UnixMilli(nowSeen - 500).UTC().Format(time.RFC3339Nano)
	wantWatchSeen := time.UnixMilli(nowSeen - 250).UTC().Format(time.RFC3339Nano)
	if _, err := f.s.db.Exec("UPDATE Execution SET hook_seen_ms=?,watch_seen_ms=? WHERE id=?", nowSeen-500, nowSeen-250, mainReq.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("UPDATE Execution SET state='lost' WHERE id=?", lostReq.ExecutionID); err != nil {
		t.Fatal(err)
	}
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)
	f.clock.advance(2 * time.Minute)
	wantAsOf := f.clock.Now().UTC().Format(time.RFC3339Nano)

	// 1. Lookup by agent_id without repository_id returns status + all 4 readable live claims across repos.
	got, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: mainID})
	if err != nil {
		t.Fatalf("ui_agent by id: %v", err)
	}
	if got["as_of"] != wantAsOf || got["id"] != mainID || got["name"] != mainName ||
		got["repository_id"] != f.repo || got["live"] != true || got["state"] != "active" ||
		got["label"] != "Lead Agent" || got["tone"] != "chime" || got["unread"] != 1 ||
		got["last_seen"] == nil || got["hook_seen"] != wantHookSeen || got["watch_seen"] != wantWatchSeen || got["last_sent"] == nil ||
		got["truncated"] != nil {
		t.Fatalf("unexpected main agent status: %v", got)
	}
	claims := got["claims"].([]map[string]any)
	if len(claims) != 4 {
		t.Fatalf("expected 4 readable live claims, got %d: %v", len(claims), claims)
	}
	for _, c := range claims {
		if _, hasFence := c["fence"]; hasFence {
			t.Fatalf("claim leaked global fence: %v", c)
		}
		if c["repository_id"] == hiddenRepo {
			t.Fatalf("claim leaked unreadable repository: %v", c)
		}
	}
	if claims[0]["path"] != "src/main.go" || claims[0]["expires_at"] != nil || claims[0]["effective_scope"] != "repository" ||
		claims[1]["path"] != "src/timed.go" || claims[1]["kind"] != "prefix" || claims[1]["expires_at"] == nil ||
		claims[2]["repository_id"] != secondRepo || claims[2]["path"] != "cross/wt.go" || claims[2]["effective_scope"] != "worktree" || claims[2]["worktree_path"] != "/repo/wt1" ||
		claims[3]["repository_id"] != secondRepo || claims[3]["path"] != "cross/ambig.go" || claims[3]["effective_scope"] != "repository" || claims[3]["worktree_path"] != "" {
		t.Fatalf("unexpected embedded claims: %v", claims)
	}

	// 2. Lookup by exact name with explicit repository_id restricts BOTH home repo and embedded claims.
	scoped, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{Agent: mainName, RepositoryID: f.repo})
	if err != nil {
		t.Fatalf("ui_agent scoped: %v", err)
	}
	scopedClaims := scoped["claims"].([]map[string]any)
	if scoped["id"] != mainID || len(scopedClaims) != 2 ||
		scopedClaims[0]["path"] != "src/main.go" || scopedClaims[1]["path"] != "src/timed.go" {
		t.Fatalf("repository_id did not restrict embedded claims: %v", scopedClaims)
	}

	// 3. Explicit readable repository_id that is NOT the agent's home repo returns not_found.
	_, err = f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: mainID, RepositoryID: secondRepo})
	consoleError(t, err, "not_found")

	// 4. Verify lapsed stored-'active', lost, ended, no-Execution offline, and >128-byte exact name lookups.
	lapsed, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: lapsedID})
	if err != nil || lapsed["live"] != false || lapsed["state"] != "active" || len(lapsed["claims"].([]map[string]any)) != 0 {
		t.Fatalf("lapsed active agent: %v, err=%v", lapsed, err)
	}
	lost, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: lostID})
	if err != nil || lost["live"] != false || lost["state"] != "lost" {
		t.Fatalf("lost agent: %v, err=%v", lost, err)
	}
	ended, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: endedID})
	if err != nil || ended["live"] != false || ended["state"] != "ended" || len(ended["claims"].([]map[string]any)) != 0 {
		t.Fatalf("ended agent: %v, err=%v", ended, err)
	}
	offline, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{Agent: "z-offline-noexec"})
	if err != nil || offline["id"] != "ag_noexec" || offline["live"] != false || offline["state"] != "offline" ||
		offline["last_seen"] != nil || offline["hook_seen"] != nil || offline["watch_seen"] != nil ||
		offline["last_sent"] != nil || offline["unread"] != 0 || len(offline["claims"].([]map[string]any)) != 0 {
		t.Fatalf("offline no-execution agent: %v, err=%v", offline, err)
	}
	longGot, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{Agent: longName})
	if err != nil || longGot["id"] != longID || longGot["name"] != longName {
		t.Fatalf("long >128-byte agent name lookup: %v, err=%v", longGot, err)
	}

	// 5. Single clock sample: agent liveness, claim-holder liveness, claim expiry and as_of all read one wall-clock value.
	tracer := traceConnectorReads(t, f)
	f.s.clock = steppingClock{f.clock}
	tracer.reset(true)
	snap, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: mainID})
	if err != nil {
		t.Fatal(err)
	}
	var agentLiveNow, claimLiveNow, claimExpNow int64
	for _, rec := range tracer.snapshot() {
		switch {
		case strings.Contains(rec.SQL, "FROM Agent a"):
			agentLiveNow = rec.Args[0].(int64)
		case strings.Contains(rec.SQL, "FROM Claim c"):
			claimLiveNow = rec.Args[1].(int64)
			claimExpNow = rec.Args[4].(int64)
		}
	}
	snapAsOf := time.UnixMilli(agentLiveNow).UTC().Format(time.RFC3339Nano)
	if agentLiveNow == 0 || agentLiveNow != claimLiveNow || claimLiveNow != claimExpNow || snap["as_of"] != snapAsOf {
		t.Fatalf("single clock snapshot mismatch: as_of=%v agent=%d claimLive=%d claimExp=%d", snap["as_of"], agentLiveNow, claimLiveNow, claimExpNow)
	}
}

func TestConnectorAgentClaimsCapAndHiddenClaimsDoNotTruncate(t *testing.T) {
	f := newConnectorFixture(t)
	_, secondOut := thirdReadRepository(t, f.s, "cap-second")
	secondRepo := secondOut["repository_id"].(string)
	grantNamed(t, f.s, f.account, secondRepo, "ro")
	_, hiddenOut := thirdReadRepository(t, f.s, "cap-hidden")
	hiddenRepo := hiddenOut["repository_id"].(string)

	req, out := session(t, f.s, 2)
	id := out["agent"].(map[string]any)["id"].(string)
	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	// 100 live claims in f.repo + 5 live cross-repo claims in unreadable hiddenRepo.
	for i := range 100 {
		path := fmt.Sprintf("pkg/c-%03d.go", i)
		if _, err := f.s.db.Exec(
			`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch) VALUES(?,?,'exact',?,?,'explicit',?)`,
			req.ExecutionID, f.repo, path, path, f.s.epoch,
		); err != nil {
			t.Fatal(err)
		}
	}
	for i := range 5 {
		path := fmt.Sprintf("secret/h-%d.go", i)
		if _, err := f.s.db.Exec(
			`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch) VALUES(?,?,'exact',?,?,'explicit',?)`,
			req.ExecutionID, hiddenRepo, path, path, f.s.epoch,
		); err != nil {
			t.Fatal(err)
		}
	}

	// Visibility runs before LIMIT 101: 100 visible + 5 hidden MUST NOT set truncated.
	got, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: id})
	if err != nil {
		t.Fatalf("ui_agent 100 visible + 5 hidden: %v", err)
	}
	if len(got["claims"].([]map[string]any)) != 100 || got["truncated"] != nil {
		t.Fatalf("hidden claims affected truncation: len=%d truncated=%v", len(got["claims"].([]map[string]any)), got["truncated"])
	}

	// Add 101st readable live claim in secondRepo: unscoped truncates, f.repo-scoped does not.
	if _, err := f.s.db.Exec(
		`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch) VALUES(?,?,'exact','cross/extra.go','cross/extra.go','explicit',?)`,
		req.ExecutionID, secondRepo, f.s.epoch,
	); err != nil {
		t.Fatal(err)
	}
	unscoped, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: id})
	if err != nil || len(unscoped["claims"].([]map[string]any)) != 100 || unscoped["truncated"] != true {
		t.Fatalf("expected truncated=true at 101 readable claims: len=%d truncated=%v err=%v", len(unscoped["claims"].([]map[string]any)), unscoped["truncated"], err)
	}
	scoped, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: id, RepositoryID: f.repo})
	if err != nil || len(scoped["claims"].([]map[string]any)) != 100 || scoped["truncated"] != nil {
		t.Fatalf("f.repo-scoped should not truncate on secondRepo 101st claim: len=%d truncated=%v err=%v", len(scoped["claims"].([]map[string]any)), scoped["truncated"], err)
	}

	// Add 101st claim in f.repo: f.repo-scoped now truncates too.
	if _, err := f.s.db.Exec(
		`INSERT INTO Claim(execution_id,repository_id,kind,path,path_key,origin,boot_epoch) VALUES(?,?,'exact','pkg/c-100.go','pkg/c-100.go','explicit',?)`,
		req.ExecutionID, f.repo, f.s.epoch,
	); err != nil {
		t.Fatal(err)
	}
	scopedTrunc, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: id, RepositoryID: f.repo})
	if err != nil || len(scopedTrunc["claims"].([]map[string]any)) != 100 || scopedTrunc["truncated"] != true {
		t.Fatalf("expected truncated=true at 101 claims in f.repo: len=%d truncated=%v err=%v", len(scopedTrunc["claims"].([]map[string]any)), scopedTrunc["truncated"], err)
	}
}

func TestConnectorAgentValidationAuthorizationAndNoOracle(t *testing.T) {
	f := newConnectorFixture(t)
	_, hiddenOut := thirdReadRepository(t, f.s, "oracle-hidden")
	hiddenRepo := hiddenOut["repository_id"].(string)
	hiddenID := hiddenOut["agent"].(map[string]any)["id"].(string)
	hiddenName := hiddenOut["agent"].(map[string]any)["name"].(string)

	_, retiredOut := session(t, f.s, 2)
	retiredID := retiredOut["agent"].(map[string]any)["id"].(string)
	retiredName := retiredOut["agent"].(map[string]any)["name"].(string)
	if _, err := f.s.db.Exec("UPDATE Agent SET retired_ms=? WHERE id=?", f.clock.Now().UnixMilli(), retiredID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.db.Exec("INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES('human_check','human_check',?,'operator','human','',3)", f.repo); err != nil {
		t.Fatal(err)
	}

	p := ConnectorPrincipalFor(f.tokens(t, ConnectorScopeRead, 0).AccessToken, connectorTestResource)

	// Neither or both selectors -> bad_request.
	for _, req := range []Request{
		{},
		{ConnectorAgentID: f.agent, Agent: "some-name"},
	} {
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", req)
		consoleError(t, err, "bad_request")
	}

	// Zero existence oracle: unknown, unreadable repo, retired and human all return identical not_found.
	var wantMessage string
	for name, req := range map[string]Request{
		"unknown id":   {ConnectorAgentID: "ag_does_not_exist"},
		"unknown name": {Agent: "no-such-agent"},
		"hidden id":    {ConnectorAgentID: hiddenID},
		"hidden name":  {Agent: hiddenName},
		"retired id":   {ConnectorAgentID: retiredID},
		"retired name": {Agent: retiredName},
		"human id":     {ConnectorAgentID: "human_check"},
		"human name":   {Agent: "human_check"},
	} {
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", req)
		consoleError(t, err, "not_found")
		var domain *Error
		if !errors.As(err, &domain) {
			t.Fatalf("%s: expected *Error, got %v", name, err)
		}
		if wantMessage == "" {
			wantMessage = domain.Message
		} else if domain.Message != wantMessage {
			t.Fatalf("%s message %q differed from oracle baseline %q", name, domain.Message, wantMessage)
		}
	}

	// Unreadable or unknown explicit repository_id -> not_found during authorization.
	for _, repo := range []string{hiddenRepo, "rp_unknown"} {
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: f.agent, RepositoryID: repo})
		consoleError(t, err, "not_found")
	}

	// Authorization boundaries.
	expectError(t, f.s, "ui_agent", Request{ConnectorAgentID: f.agent}, "forbidden")
	_, err := f.s.CallAuthorized(t.Context(), Principal{Kind: OwnerPrincipal}, "ui_agent", Request{ConnectorAgentID: f.agent})
	consoleError(t, err, "forbidden")
	other := f.anotherAssistant(t)
	noRead := ConnectorPrincipalFor(other.tokens(t, ConnectorScopeRead, 1).AccessToken, connectorTestResource)
	if _, err := f.s.db.Exec("UPDATE ConnectorGrant SET access_scopes='offline_access' WHERE client_id=?", other.client.ID); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), noRead, "ui_agent", Request{ConnectorAgentID: f.agent})
	consoleError(t, err, "insufficient_scope")

	// Context cancellation on the embedded claims query returns context.Canceled cleanly.
	tracer := traceConnectorReads(t, f)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	tracer.setQueryHook(func(q string) {
		if strings.Contains(q, "FROM Claim c") {
			cancel()
		}
	})
	if out, err := f.s.CallAuthorized(ctx, p, "ui_agent", Request{ConnectorAgentID: f.agent}); out != nil || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled ui_agent returned (%v, %v), want (nil, Canceled)", out, err)
	}
	tracer.setQueryHook(nil)

	// Revoking the repository grant takes effect immediately on the next call.
	if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", f.account.ID, f.repo); err != nil {
		t.Fatal(err)
	}
	_, err = f.s.CallAuthorized(t.Context(), p, "ui_agent", Request{ConnectorAgentID: f.agent})
	consoleError(t, err, "not_found")
}

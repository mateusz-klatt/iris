package store

import (
	"crypto/sha256"
	"encoding/json"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func mergeRequest(from, into string, dry bool) Request {
	var r Request
	b, _ := json.Marshal(map[string]any{"from_repository_id": from, "into_repository_id": into, "dry_run": dry})
	_ = json.Unmarshal(b, &r)
	return r
}

// mergeSplit creates the old hub's split: the same remote and root have durable
// mailboxes in separate repositories. SQL supplies the historical ambiguity that
// corrected registration must not create automatically.
func mergeSplit(t *testing.T, s *Store) (Request, map[string]any, Request, map[string]any) {
	t.Helper()
	a, ar := session(t, s, 1)
	r := Request{Client: "codex", Host: "laptop", SessionID: "split", Cwd: "/work/iris", Worktree: "/work/iris", RootCommit: "root", RemoteURL: "https://split.example/iris.git"}
	br := call(t, s, "sessions", r)
	b := Request{ExecutionID: br["execution_id"].(string), Generation: br["generation"].(int64)}
	if _, err := s.db.Exec("INSERT INTO RepositoryAlias VALUES(?,?)", "remote:example.com/team/project", br["repository_id"]); err != nil {
		t.Fatal(err)
	}
	return a, ar, b, br
}

func TestMergeDryRunAndLosslessRepair(t *testing.T) {
	s, _, _ := testStore(t)
	a, ar, b, br := mergeSplit(t, s)
	from, into := br["repository_id"].(string), ar["repository_id"].(string)
	name := func(reg map[string]any) string { return reg["agent"].(map[string]any)["name"].(string) }
	first := historySend(t, s, b, name(ar), "split-mail", "", "before repair", "preserve this body")
	historySend(t, s, a, name(br), "return-mail", first["message_id"].(string), "reply", "preserve the reply")
	d := call(t, s, "inbox", a)["deliveries"].([]map[string]any)[0]
	ack := a
	ack.Key, ack.Attempt, ack.Handled = d["id"].(string), d["attempt"].(int64), true
	call(t, s, "ack", ack)
	call(t, s, "claim", claimRequest(a, "dest-held", "dest.go", "exact"))
	call(t, s, "claim", claimRequest(b, "source-held", "source.go", "exact"))
	snapshot := b
	snapshot.Kind, snapshot.Status = "before", map[string]string{"source.go": " M"}
	call(t, s, "reconcile", snapshot)
	events := b
	events.ConsumerID = "saved"
	call(t, s, "events", events)
	call(t, s, "contact", Request{RepositoryID: from, Agent: name(br)})
	before := databaseState(t, s)
	plan := call(t, s, "merge", mergeRequest(from, into, true))
	if databaseState(t, s) != before {
		t.Fatal("dry run changed the split database")
	}
	counts := plan["counts"].(map[string]int)
	if plan["dry_run"] != true || counts["Agent"] != 1 || counts["Execution"] != 1 || counts["Claim"] != 1 || counts["Message"] != 1 || plan["coalesced_aliases"] != 2 {
		t.Fatal(plan)
	}
	if plan["from_repository"].(map[string]any)["id"] != from || plan["into_repository"].(map[string]any)["root_commit"] != "root" {
		t.Fatal("plan does not describe the chosen identities", plan)
	}
	if plan["from_repository"].(map[string]any)["auto_claim_scope"] != "repository" || plan["into_repository"].(map[string]any)["auto_claim_scope"] != "repository" {
		t.Fatal("merge report omitted the default claim scope", plan)
	}
	untouched := map[string]int{}
	for _, table := range []string{"Message", "Delivery", "Ack", "Operation", "ShellSnapshot", "Cursor", "Claim", "Execution", "Agent"} {
		untouched[table] = count(t, s, "SELECT COUNT(*) FROM "+table)
	}
	var priorState map[string]json.RawMessage
	_ = json.Unmarshal([]byte(before), &priorState)
	result := call(t, s, "merge", mergeRequest(from, into, false))
	result["dry_run"] = true
	if !reflect.DeepEqual(result, plan) {
		t.Fatalf("apply diverged from plan: %v versus %v", result, plan)
	}
	for table, want := range untouched {
		if got := count(t, s, "SELECT COUNT(*) FROM "+table); got != want {
			t.Fatalf("%s: %d rows, want %d", table, got, want)
		}
	}
	var afterState map[string]json.RawMessage
	_ = json.Unmarshal([]byte(databaseState(t, s)), &afterState)
	for _, table := range []string{"Delivery", "Ack", "Operation", "ShellSnapshot", "Cursor"} {
		if string(priorState[table]) != string(afterState[table]) {
			t.Fatalf("merge rewrote %s history", table)
		}
	}
	if count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=?", from) != 0 || count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND contact_agent_id=?", into, br["agent"].(map[string]any)["id"]) != 1 {
		t.Fatal("source references or contact were not moved")
	}
	if got := call(t, s, "validate", b); got["repository_id"] != into || got["execution_id"] != b.ExecutionID || got["generation"] != b.Generation {
		t.Fatal("Execution identity changed", got)
	}
	if got := call(t, s, "agents", Request{RepositoryID: into})["agents"].([]map[string]any); len(got) != 2 {
		t.Fatal("hosts do not share peers", got)
	}
	expectError(t, s, "claim", claimRequest(a, "cross-host", "source.go", "exact"), "conflict")
	for _, who := range []Request{a, b} {
		who.Key = first["message_id"].(string)
		if got := call(t, s, "read_message_body", who); got["body"] != "preserve this body" {
			t.Fatal("mail changed", got)
		}
		if got := call(t, s, "history", who)["messages"].([]map[string]any); len(got) != 2 {
			t.Fatal("history lost", got)
		}
	}
	if _, err := s.db.Exec("INSERT INTO MessageSearch(MessageSearch) VALUES('integrity-check')"); err != nil {
		t.Fatal("search history changed", err)
	}
}

func TestMergeDryRunDoesNotExpireSessions(t *testing.T) {
	s, clock, _ := testStore(t)
	_, ar, b, br := mergeSplit(t, s)
	call(t, s, "claim", claimRequest(b, "old", "expired.go", "exact"))
	clock.advance(time.Hour)
	before := databaseState(t, s)
	call(t, s, "merge", mergeRequest(br["repository_id"].(string), ar["repository_id"].(string), true))
	if databaseState(t, s) != before {
		t.Fatal("dry run expired sessions or claims")
	}
}

func TestMergeRefusesLiveClaimCollisions(t *testing.T) {
	s, _, _ := testStore(t)
	a, ar, b, br := mergeSplit(t, s)
	call(t, s, "claim", claimRequest(a, "held", "src", "prefix"))
	call(t, s, "claim", claimRequest(b, "held", "SRC/file.go", "exact"))
	before := databaseState(t, s)
	for _, dry := range []bool{true, false} {
		expectError(t, s, "merge", mergeRequest(br["repository_id"].(string), ar["repository_id"].(string), dry), "conflict")
		if databaseState(t, s) != before {
			t.Fatal("claim refusal changed records")
		}
	}
	call(t, s, "release", Request{ExecutionID: b.ExecutionID, Generation: b.Generation, All: true})
	call(t, s, "merge", mergeRequest(br["repository_id"].(string), ar["repository_id"].(string), false))
}

// A merge never moves handoffs. Those of the source have to be deleted first, and a purge on either side
// has to end.
func TestMergeWaitsForHandoffs(t *testing.T) {
	s, _, _ := testStore(t)
	_, ar, _, br := mergeSplit(t, s)
	from, into := br["repository_id"].(string), ar["repository_id"].(string)
	recordHandoffs(t, s, from, 2)
	recordHandoffs(t, s, into, 1)
	refused := func(why string, handoffs any) {
		t.Helper()
		before := databaseState(t, s)
		for _, dry := range []bool{true, false} {
			_, err := s.Call(t.Context(), "merge", mergeRequest(from, into, dry))
			var e *Error
			if !errors.As(err, &e) || e.Code != "conflict" || !strings.Contains(e.Message, why) || e.Details.(map[string]any)["handoffs"] != handoffs {
				t.Fatal("want the merge refused because of handoffs", err)
			}
		}
		if databaseState(t, s) != before {
			t.Fatal("a refused merge changed something")
		}
	}
	refused("the source repository still has handoffs (2)", 2)
	for _, repo := range []string{from, into} {
		retentionWrite(t, s, "UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id=?", repo)
		refused("are being deleted", nil)
		retentionWrite(t, s, "UPDATE RepositoryNoteScope SET pending=''")
	}
	retentionWrite(t, s, "DELETE FROM ScopedNote WHERE repository_id=?", from)
	call(t, s, "merge", mergeRequest(from, into, false))
	if count(t, s, "SELECT COUNT(*) FROM ScopedNote WHERE repository_id=?", into) != 1 {
		t.Fatal("the destination lost its handoff")
	}
}

// The sessions that move in must not read what the destination's sessions wrote until an operator has
// reviewed that, also if the source never had a handoff.
func TestMergeStopsTheSharingOfHandoffs(t *testing.T) {
	for name, tc := range map[string]struct {
		scope  string
		shared bool
	}{
		"shared":              {"mcp_read=1", true},
		"read only":           {"mcp_update=0", true},
		"off":                 {"mcp_read=0,mcp_update=0", false},
		"closed by a restore": {"isolated=1,mcp_read=0,mcp_update=0,sharing_review=1", false},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := testStore(t)
			a, ar, b, br := mergeSplit(t, s)
			from, into := br["repository_id"].(string), ar["repository_id"].(string)
			recordHandoffs(t, s, into, 1)
			retentionWrite(t, s, "UPDATE RepositoryNoteScope SET "+tc.scope+" WHERE repository_id=?", into)
			scope := func() (generation string, isolated, read, update, review bool) {
				if err := s.db.QueryRow("SELECT generation,isolated,mcp_read,mcp_update,sharing_review FROM RepositoryNoteScope WHERE repository_id=?", into).Scan(&generation, &isolated, &read, &update, &review); err != nil {
					t.Fatal(err)
				}
				return
			}
			before, isolated, _, _, _ := scope()
			plan := call(t, s, "merge", mergeRequest(from, into, true))
			if after, _, _, _, _ := scope(); plan["handoff_sharing_stops"] != tc.shared || after != before {
				t.Fatal("the dry run must say whether sharing stops, and change nothing", plan)
			}
			call(t, s, "merge", mergeRequest(from, into, false))
			after, closed, read, update, review := scope()
			if after == before || closed != isolated || read || update || !review {
				t.Fatal("want sharing off and under review, and nothing opened", after == before, closed, read, update, review)
			}
			host := machineTestPrincipal(t, s, "laptop", "laptop")
			if isolated {
				denyNoteAccess(t, s, host, "handoffs/read", noteActor(b), "scope_closed", "isolated")
				return
			}
			denyNoteAccess(t, s, host, "handoffs/read", noteActor(b), "forbidden", "")
			denyNoteAccess(t, s, machineTestPrincipal(t, s, "host", "host"), "handoffs/read", noteActor(a), "forbidden", "")
		})
	}
}

func TestMergeNeedsKnownDistinctRepositories(t *testing.T) {
	s, _, _ := testStore(t)
	_, ar := session(t, s, 1)
	repo := ar["repository_id"].(string)
	for _, r := range []Request{mergeRequest("", repo, true), mergeRequest(repo, "", true), mergeRequest(repo, repo, true)} {
		expectError(t, s, "merge", r, "bad_request")
	}
	for _, r := range []Request{mergeRequest("missing", repo, true), mergeRequest(repo, "missing", true)} {
		expectError(t, s, "merge", r, "not_found")
	}
}

func TestMergePreservesNamesAndAllocatesFreeSlots(t *testing.T) {
	s, _, _ := testStore(t)
	_, ar, _, br := mergeSplit(t, s)
	from, into := br["repository_id"].(string), ar["repository_id"].(string)
	second := call(t, s, "sessions", Request{Client: "codex", Host: "laptop", SessionID: "split-second", Cwd: "/work/iris", Worktree: "/work/iris", RootCommit: "root", RemoteURL: "https://split.example/iris.git"})
	// A split may contain the same mailbox tuple in both repositories. Both
	// durable mailboxes and their distinct globally unique names must survive.
	if _, err := s.db.Exec("UPDATE Agent SET host='host',worktree='/repo/w1' WHERE repository_id=?", from); err != nil {
		t.Fatal(err)
	}
	plan := call(t, s, "merge", mergeRequest(from, into, true))
	changes := plan["slot_changes"].([]map[string]any)
	if len(changes) != 1 || changes[0]["agent_id"] != br["agent"].(map[string]any)["id"] || changes[0]["from_slot"] != 1 || changes[0]["into_slot"] != 3 {
		t.Fatal("did not reserve the already-free source slot", plan)
	}
	call(t, s, "merge", mergeRequest(from, into, false))
	for _, reg := range []map[string]any{ar, br, second} {
		a := reg["agent"].(map[string]any)
		if count(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND name=? AND repository_id=?", a["id"], a["name"], into) != 1 {
			t.Fatal("mailbox was renamed or combined", a)
		}
	}
	if count(t, s, "SELECT COUNT(*) FROM Agent WHERE repository_id=? AND slot IN (1,2,3)", into) != 3 {
		t.Fatal("slot assignment lost a mailbox")
	}
}

func TestMergePreservesRetiredMailboxesWithoutReservingTheirSlots(t *testing.T) {
	s, _, _ := testStore(t)
	_, ar, _, br := mergeSplit(t, s)
	from, into := br["repository_id"].(string), ar["repository_id"].(string)
	moving := br["agent"].(map[string]any)["id"]
	if _, err := s.db.Exec("UPDATE Agent SET host='host',worktree='/repo/w1',slot=2 WHERE id=?", moving); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot,retired_ms,latest_terminal_state,latest_terminal_ms)
 VALUES('retired-from','retired-from',?,'host','codex','/repo/w1',2,100,'ended',1),
 ('retired-into','retired-into',?,'host','codex','/repo/w1',2,100,'ended',1)`, from, into); err != nil {
		t.Fatal(err)
	}
	for _, dryRun := range []bool{true, false} {
		result := call(t, s, "merge", mergeRequest(from, into, dryRun))
		if len(result["slot_changes"].([]map[string]any)) != 0 {
			t.Fatalf("retired mailboxes occupied a live slot: %+v", result)
		}
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE repository_id=? AND slot=2 AND retired_ms=100 AND id=name AND id IN ('retired-from','retired-into')", into) != 2 ||
		rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE repository_id=? AND slot=2 AND retired_ms IS NULL AND id=?", into, moving) != 1 {
		t.Fatal("the merge dropped a tombstone, changed its history, or moved a live slot unnecessarily")
	}
}

func TestMergeRefusesDifferentPoliciesAndContacts(t *testing.T) {
	s, _, _ := testStore(t)
	_, ar, _, br := mergeSplit(t, s)
	from, into := br["repository_id"].(string), ar["repository_id"].(string)
	if _, err := s.db.Exec("UPDATE Repository SET case_policy='sensitive' WHERE id=?", from); err != nil {
		t.Fatal(err)
	}
	expectError(t, s, "merge", mergeRequest(from, into, false), "conflict")
	if _, err := s.db.Exec("UPDATE Repository SET case_policy='folded',conflict_action='warn' WHERE id=?", from); err != nil {
		t.Fatal(err)
	}
	expectError(t, s, "merge", mergeRequest(from, into, false), "conflict")
	if _, err := s.db.Exec("UPDATE Repository SET conflict_action='deny' WHERE id=?", from); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec("UPDATE Repository SET auto_claim_scope='worktree' WHERE id=?", from); err != nil {
		t.Fatal(err)
	}
	beforeScope := databaseState(t, s)
	expectError(t, s, "merge", mergeRequest(from, into, true), "conflict")
	expectError(t, s, "merge", mergeRequest(from, into, false), "conflict")
	if databaseState(t, s) != beforeScope {
		t.Fatal("scope refusal changed records")
	}
	if _, err := s.db.Exec("UPDATE Repository SET auto_claim_scope='worktree' WHERE id=?", into); err != nil {
		t.Fatal(err)
	}
	call(t, s, "contact", Request{RepositoryID: into, Agent: ar["agent"].(map[string]any)["name"].(string)})
	call(t, s, "contact", Request{RepositoryID: from, Agent: br["agent"].(map[string]any)["name"].(string)})
	before := databaseState(t, s)
	expectError(t, s, "merge", mergeRequest(from, into, false), "conflict")
	if databaseState(t, s) != before {
		t.Fatal("contact refusal changed records")
	}
	call(t, s, "contact", Request{RepositoryID: from})
	plan := call(t, s, "merge", mergeRequest(from, into, false))
	if plan["contact_agent_id"] != ar["agent"].(map[string]any)["id"] {
		t.Fatal("destination contact was replaced", plan)
	}
	for _, side := range []string{"from_repository", "into_repository"} {
		if plan[side].(map[string]any)["auto_claim_scope"] != "worktree" {
			t.Fatal("merge report omitted the claim scope", plan[side])
		}
	}
}

func TestMergeKeepsPreUpgradeRetryResults(t *testing.T) {
	s, _, _ := testStore(t)
	_, ar, b, br := mergeSplit(t, s)
	request := b
	request.Key, request.To, request.Body = "legacy", []string{br["agent"].(map[string]any)["name"].(string)}, "self addressed before repair"
	sent := call(t, s, "messages", request)
	// Before this feature Request had no merge fields. Preserve the exact retry
	// hash that such a client operation left in the production database.
	raw, _ := json.Marshal(struct {
		Route   string
		Request Request
	}{"message", request})
	var old map[string]json.RawMessage
	_ = json.Unmarshal(raw, &old)
	var fields map[string]json.RawMessage
	_ = json.Unmarshal(old["Request"], &fields)
	if _, exists := fields["from_repository_id"]; exists {
		t.Fatal("empty merge fields changed legacy request hashes")
	}
	hash := sha256.Sum256(raw)
	if _, err := s.db.Exec("UPDATE Operation SET request_hash=? WHERE principal_agent_id=? AND key=?", hash[:], br["agent"].(map[string]any)["id"], request.Key); err != nil {
		t.Fatal(err)
	}
	before := count(t, s, "SELECT COUNT(*) FROM Message")
	call(t, s, "merge", mergeRequest(br["repository_id"].(string), ar["repository_id"].(string), false))
	retried := call(t, s, "messages", request)
	firstJSON, _ := json.Marshal(sent)
	retryJSON, _ := json.Marshal(retried)
	if string(firstJSON) != string(retryJSON) || count(t, s, "SELECT COUNT(*) FROM Message") != before {
		t.Fatalf("retry changed delivery result or sent twice: %s versus %s", firstJSON, retryJSON)
	}
}

func TestMergeClaimLivenessWithoutExpiryWrites(t *testing.T) {
	for _, state := range []string{"recovering", "expired-claim", "expired-lease", "expired-recovery", "old-epoch", "ended", "related"} {
		t.Run(state, func(t *testing.T) {
			s, clock, _ := testStore(t)
			a, ar, b, br := mergeSplit(t, s)
			call(t, s, "claim", claimRequest(a, "held", "file.go", "exact"))
			call(t, s, "claim", claimRequest(b, "held", "file.go", "exact"))
			var err error
			switch state {
			case "recovering":
				_, err = s.db.Exec("UPDATE Execution SET boot_epoch=0,recovery_deadline=? WHERE id=?", clock.Now().Add(time.Minute).UnixMilli(), b.ExecutionID)
			case "expired-claim":
				_, err = s.db.Exec("UPDATE Claim SET expires_ms=? WHERE execution_id=?", clock.Now().UnixMilli()-1, b.ExecutionID)
			case "expired-lease":
				_, err = s.db.Exec("UPDATE Execution SET deadline_tick_ms=? WHERE id=?", clock.Tick(), b.ExecutionID)
			case "expired-recovery":
				_, err = s.db.Exec("UPDATE Execution SET recovery_deadline=? WHERE id=?", clock.Now().UnixMilli()-1, b.ExecutionID)
			case "old-epoch":
				_, err = s.db.Exec("UPDATE Execution SET boot_epoch=0 WHERE id=?", b.ExecutionID)
			case "ended":
				_, err = s.db.Exec("UPDATE Execution SET state='ended' WHERE id=?", b.ExecutionID)
			case "related":
				_, err = s.db.Exec("UPDATE Execution SET parent_id=? WHERE id=?", a.ExecutionID, b.ExecutionID)
			}
			if err != nil {
				t.Fatal(err)
			}
			from, into := br["repository_id"].(string), ar["repository_id"].(string)
			before := databaseState(t, s)
			if state == "recovering" {
				expectError(t, s, "merge", mergeRequest(from, into, true), "conflict")
			} else {
				call(t, s, "merge", mergeRequest(from, into, true))
			}
			if databaseState(t, s) != before {
				t.Fatal("liveness checks changed records")
			}
			if state != "recovering" {
				call(t, s, "merge", mergeRequest(from, into, false))
				if count(t, s, "SELECT COUNT(*) FROM Claim WHERE repository_id=? AND revoked_ms IS NULL", into) != 2 {
					t.Fatal("merge revoked or deleted historical claims")
				}
			}
		})
	}
}

func TestMergeRespectsPendingStallCreditWithoutExpiring(t *testing.T) {
	setupSplitHeartbeatClaims := func(t *testing.T, pathA, pathB string) (*Store, *fakeClock, Request, Request, string, string) {
		t.Helper()
		s, clock, _ := testStore(t)
		a, ar, b, br := mergeSplit(t, s)
		for _, holder := range []Request{a, b} {
			hb := holder
			hb.Source = "shim"
			call(t, s, "heartbeat", hb)
		}
		call(t, s, "claim", claimRequest(a, "held-a", pathA, "exact"))
		call(t, s, "claim", claimRequest(b, "held-b", pathB, "exact"))
		return s, clock, a, b, br["repository_id"].(string), ar["repository_id"].(string)
	}

	t.Run("in_budget_refuses_overlapping_merge_without_writing_or_advancing_baseline", func(t *testing.T) {
		s, clock, a, b, from, into := setupSplitHeartbeatClaims(t, "src/file.go", "SRC/file.go")
		s.SetStreamSweep(true)
		clock.advance(70 * time.Second) // tick = 70000; deadline=60000 is in (0, 70000] and cap=120000 > 70000

		before := databaseState(t, s)
		for _, dry := range []bool{true, false} {
			expectError(t, s, "merge", mergeRequest(from, into, dry), "conflict")
			if databaseState(t, s) != before {
				t.Fatalf("merge(dry_run=%v) wrote state on stall-credit collision", dry)
			}
			if s.lastExpireTick != 0 {
				t.Fatalf("merge(dry_run=%v) moved lastExpireTick to %d", dry, s.lastExpireTick)
			}
		}

		// Subsequent expire still sees the original baseline and credits both executions to 90000.
		call(t, s, "expire", Request{})
		for _, id := range []string{a.ExecutionID, b.ExecutionID} {
			if row := readExecutionRow(t, s, id); row.state != "active" || row.deadline != 90000 {
				t.Fatalf("execution %s after post-merge expire: %+v, want active deadline 90000", id, row)
			}
		}
	})

	t.Run("non_overlapping_merge_preserves_baseline_for_next_expire", func(t *testing.T) {
		s, clock, a, b, from, into := setupSplitHeartbeatClaims(t, "left.go", "right.go")
		s.SetStreamSweep(true)
		clock.advance(70 * time.Second)

		before := databaseState(t, s)
		call(t, s, "merge", mergeRequest(from, into, true))
		if databaseState(t, s) != before || s.lastExpireTick != 0 {
			t.Fatal("dry-run merge mutated state or baseline")
		}

		call(t, s, "merge", mergeRequest(from, into, false))
		if s.lastExpireTick != 0 {
			t.Fatalf("applied merge advanced lastExpireTick to %d", s.lastExpireTick)
		}

		// Subsequent expire keeps the old baseline and credits both moved holders.
		call(t, s, "expire", Request{})
		for _, holder := range []Request{a, b} {
			if row := readExecutionRow(t, s, holder.ExecutionID); row.state != "active" || row.deadline != 90000 {
				t.Fatalf("execution %s after merge+expire: %+v, want active deadline 90000", holder.ExecutionID, row)
			}
			hb := holder
			hb.Source = "shim"
			out := call(t, s, "heartbeat", hb)
			if number(out["generation"]) != holder.Generation {
				t.Fatalf("holder %s lost generation after merge: %v", holder.ExecutionID, out)
			}
		}
	})

	t.Run("past_cap_or_disarmed_or_already_due_not_live", func(t *testing.T) {
		for _, tc := range []struct {
			name   string
			armed  bool
			before time.Duration
			jump   time.Duration
		}{
			{name: "at_cap", armed: true, jump: 120 * time.Second},
			{name: "past_cap", armed: true, jump: 121 * time.Second},
			{name: "disarmed", armed: false, jump: 70 * time.Second},
			{name: "due_before_gap", armed: true, before: 65 * time.Second, jump: 10 * time.Second},
		} {
			t.Run(tc.name, func(t *testing.T) {
				s, clock, a, b, from, into := setupSplitHeartbeatClaims(t, "file.go", "file.go")
				if tc.before > 0 {
					clock.advance(tc.before)
				}
				if tc.armed {
					s.SetStreamSweep(true)
				}
				clock.advance(tc.jump)

				before := databaseState(t, s)
				call(t, s, "merge", mergeRequest(from, into, true))
				if databaseState(t, s) != before {
					t.Fatal("dry-run merge changed records")
				}
				call(t, s, "merge", mergeRequest(from, into, false))
				call(t, s, "expire", Request{})
				for _, id := range []string{a.ExecutionID, b.ExecutionID} {
					if row := readExecutionRow(t, s, id); row.state != "lost" {
						t.Fatalf("%s: execution %s survived expire after merge: %+v", tc.name, id, row)
					}
				}
			})
		}
	})
}

// Merge moves a claim and a waiter onto the destination repository and leaves
// the worktree key, the display path and the branch on the rows.
func TestMergePreservesWorktreeKeyAndLocation(t *testing.T) {
	s, _, _ := testStore(t)
	src, so := checkoutSession(t, s, "codex", "host", "src", "/repo/src", "dev:src", "https://example.com/src.git", "src-root", "feature")
	_, do := checkoutSession(t, s, "codex", "host", "dst", "/repo/dst", "dev:dst", "https://example.com/dst.git", "dst-root", "main")
	from, into := so["repository_id"].(string), do["repository_id"].(string)
	if from == into {
		t.Fatal("the two checkouts share a repository")
	}
	setScope(t, s, from, "worktree")
	setScope(t, s, into, "worktree")
	call(t, s, "touch", touchRequest(src, "held", "kept.go"))
	other, oo := checkoutSession(t, s, "codex", "host", "src-wait", "/repo/src", "dev:src", "https://example.com/src.git", "src-root", "feature")
	if oo["repository_id"] != from {
		t.Fatal("waiter joined", oo["repository_id"])
	}
	if got := call(t, s, "touch", touchRequest(other, "wait", "kept.go")); got["action"] != "deny" || waiterCount(t, s) != 1 {
		t.Fatal(got, waiterCount(t, s))
	}
	var pathKey, wtKey, wtPath, branch, waiterKey string
	if err := s.db.QueryRow("SELECT path_key,COALESCE(worktree_key,''),COALESCE(worktree_path,''),COALESCE(branch,'') FROM Claim WHERE repository_id=? AND path='kept.go' AND revoked_ms IS NULL", from).Scan(&pathKey, &wtKey, &wtPath, &branch); err != nil {
		t.Fatal(err)
	}
	if wtKey == "" || wtPath != "/repo/src" || branch != "feature" {
		t.Fatalf("claim location %q %q %q", wtKey, wtPath, branch)
	}
	if err := s.db.QueryRow("SELECT COALESCE(worktree_key,'') FROM Waiter WHERE execution_id=?", other.ExecutionID).Scan(&waiterKey); err != nil || waiterKey != wtKey {
		t.Fatal("waiter key", waiterKey, wtKey, err)
	}
	call(t, s, "merge", mergeRequest(from, into, false))
	var gotPathKey, gotKey, gotPath, gotBranch, gotRepo string
	if err := s.db.QueryRow("SELECT path_key,COALESCE(worktree_key,''),COALESCE(worktree_path,''),COALESCE(branch,''),repository_id FROM Claim WHERE path='kept.go' AND revoked_ms IS NULL").Scan(&gotPathKey, &gotKey, &gotPath, &gotBranch, &gotRepo); err != nil {
		t.Fatal(err)
	}
	if gotRepo != into || gotPathKey != pathKey || gotKey != wtKey || gotPath != wtPath || gotBranch != branch {
		t.Fatalf("merged claim: repo %s path_key %s key %s path %s branch %s", gotRepo, gotPathKey, gotKey, gotPath, gotBranch)
	}
	var waitRepo, waitKey, waitPath string
	if err := s.db.QueryRow("SELECT repository_id,COALESCE(worktree_key,''),path_key FROM Waiter WHERE execution_id=?", other.ExecutionID).Scan(&waitRepo, &waitKey, &waitPath); err != nil {
		t.Fatal(err)
	}
	if waitRepo != into || waitKey != waiterKey || waitPath != "kept.go" {
		t.Fatalf("merged waiter: repo %s key %s path %s", waitRepo, waitKey, waitPath)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM Claim WHERE repository_id=?", from); n != 0 {
		t.Fatal("claim left on the source", n)
	}
}

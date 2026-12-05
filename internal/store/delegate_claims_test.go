package store

import (
	"context"
	"errors"
	"maps"
	"slices"
	"testing"
	"time"
)

func setDelegateClaimScope(t *testing.T, s *Store, repo, scope string) {
	t.Helper()
	call(t, s, "policy", Request{RepositoryID: repo, ClaimAutoScope: scope})
}

func delegateClaimInvitation(t *testing.T, s *Store, parent, delegate Request) (Request, Request) {
	t.Helper()
	parent.DelegateExecutionID = delegate.ExecutionID
	result := call(t, s, "delegate_invite", parent)
	parent.Token = result["release_credential"].(string)
	delegate.Token = result["invitation"].(string)
	if result["expires_at"] == nil || parent.Token == delegate.Token {
		t.Fatalf("expected distinct invitation and release credentials")
	}
	return parent, delegate
}

func TestDelegateReleaseRequiresAnAcceptedExactParentAndCredential(t *testing.T) {
	s, clock, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	other, _ := session(t, s, 3)
	repo := info["repository_id"].(string)
	request := parent
	request.DelegateExecutionID = delegate.ExecutionID
	expectError(t, s, "delegate_invite", request, "forbidden")
	setDelegateClaimScope(t, s, repo, "worktree")
	expectError(t, s, "delegate_invite", parent, "bad_request")
	wrongGen := request
	wrongGen.Generation++
	expectError(t, s, "delegate_invite", wrongGen, "lost")
	request.DelegateExecutionID = parent.ExecutionID
	expectError(t, s, "delegate_invite", request, "bad_request")
	release, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "touch", touchRequest(delegate, "edit", "owned"))
	expectError(t, s, "delegate_release", release, "forbidden")
	forged := accept
	forged.Token = parent.ExecutionID
	expectError(t, s, "delegate_accept", forged, "forbidden")
	forged = other
	forged.Token = accept.Token
	expectError(t, s, "delegate_accept", forged, "forbidden")
	forged = accept
	forged.Token = release.Token
	expectError(t, s, "delegate_accept", forged, "forbidden")
	// A changed seal is refused even though the invitation's content is intact.
	forged = accept
	forged.Token = accept.Token[:len(accept.Token)-1] + map[bool]string{true: "A", false: "B"}[accept.Token[len(accept.Token)-1] != 'A']
	expectError(t, s, "delegate_accept", forged, "forbidden")
	clock.advance(claimInvitationLifetime)
	expectError(t, s, "delegate_accept", accept, "forbidden")
	release, accept = delegateClaimInvitation(t, s, parent, delegate)
	setDelegateClaimScope(t, s, repo, "repository")
	expectError(t, s, "delegate_accept", accept, "forbidden")
	setDelegateClaimScope(t, s, repo, "worktree")
	if got := call(t, s, "delegate_accept", accept); got["parent_execution_id"] != parent.ExecutionID {
		t.Fatalf("accepted link = %v", got)
	}
	call(t, s, "delegate_accept", accept)
	// Another invitation to the same pair is issued like any other, and acceptance refuses it.
	_, again := delegateClaimInvitation(t, s, parent, delegate)
	expectError(t, s, "delegate_accept", again, "conflict")
	_, rivalAccept := delegateClaimInvitation(t, s, other, delegate)
	expectError(t, s, "delegate_accept", rivalAccept, "conflict")

	forged = release
	forged.ExecutionID, forged.Generation = other.ExecutionID, other.Generation
	expectError(t, s, "delegate_release", forged, "forbidden")
	forged = release
	forged.Token = accept.Token
	expectError(t, s, "delegate_release", forged, "forbidden")
	setDelegateClaimScope(t, s, repo, "repository")
	expectError(t, s, "delegate_release", release, "forbidden")
	setDelegateClaimScope(t, s, repo, "worktree")

	if got := call(t, s, "claims", Request{RepositoryID: repo})["claims"].([]map[string]any); len(got) != 1 || got[0]["path"] != "owned" {
		t.Fatalf("failed releases changed delegate claims: %v", got)
	}
	call(t, s, "end", parent)
	expectError(t, s, "delegate_release", release, "lost")
	expectError(t, s, "delegate_accept", accept, "lost")
	replacement, _ := session(t, s, 1)
	if replacement.ExecutionID == parent.ExecutionID || replacement.Generation <= parent.Generation {
		t.Fatal("the replacement should have a new Execution and generation")
	}
	replacement.DelegateExecutionID, replacement.Token = delegate.ExecutionID, release.Token
	expectError(t, s, "delegate_release", replacement, "forbidden")
	if got := call(t, s, "claims", Request{RepositoryID: repo})["claims"].([]map[string]any); len(got) != 1 {
		t.Fatalf("ending the parent released delegate claims: %v", got)
	}
}

func TestParentReleaseSurvivesRestartAndPreservesOtherClaims(t *testing.T) {
	s, clock, file := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	waiter, _ := session(t, s, 3)
	_, subRepo := register(t, s, "sub", "/src/frontend", frontendRemote, "frontend-root")
	repo := info["repository_id"].(string)
	setDelegateClaimScope(t, s, repo, "worktree")
	release, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	call(t, s, "touch", touchRequest(delegate, "edit", "released"))
	call(t, s, "touch", touchRequest(parent, "edit-other", "other-owner"))
	call(t, s, "claim", claimRequest(delegate, "explicit", "explicit", "exact"))
	call(t, s, "touch_files", filesTouch(delegate, "file-owning-default", submodule("default-repo")))
	_, pending := delegateClaimInvitation(t, s, parent, waiter)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	expectError(t, s, "delegate_release", release, "lost")
	parent.Source, delegate.Source, waiter.Source = "shim", "shim", "shim"
	call(t, s, "heartbeat", parent)
	call(t, s, "heartbeat", waiter)
	// The sealing key ended with the process, so a pending invitation must be issued again.
	pending.Source = "shim"
	expectError(t, s, "delegate_accept", pending, "forbidden")
	if got := call(t, s, "touch", touchRequest(waiter, "blocked", "released")); got["action"] != "deny" {
		t.Fatalf("recovering delegate did not block before release: %v", got)
	}
	call(t, s, "delegate_release", release)
	call(t, s, "delegate_release", release)
	requireFreedDelegateClaim(t, s, waiter)
	if got := call(t, s, "touch", touchRequest(waiter, "retry", "released")); got["action"] != "allow" {
		t.Fatalf("claim still blocks after release: %v", got)
	}
	for id, want := range map[string][]string{repo: {"explicit", "other-owner", "released"}, subRepo: {"default-repo"}} {
		claims := call(t, s, "claims", Request{RepositoryID: id})["claims"].([]map[string]any)
		got := []string{}
		for _, claim := range claims {
			got = append(got, claim["path"].(string))
		}
		slices.Sort(got)
		if !slices.Equal(got, want) {
			t.Fatalf("remaining claims in %s = %v, want %v", id, got, want)
		}
	}
	call(t, s, "heartbeat", delegate)
	// An accepted link is stored, so retrying its acceptance still finds the same parent.
	accept.Source = "shim"
	if got := call(t, s, "delegate_accept", accept); got["parent_execution_id"] != parent.ExecutionID {
		t.Fatalf("retried acceptance after restart = %v", got)
	}
	call(t, s, "end", delegate)
	expectError(t, s, "delegate_release", release, "forbidden")
}

func TestParentReleaseExpiresWithDelegateLease(t *testing.T) {
	s, clock, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
	release, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	delegate.Source = "shim"
	lease := time.Duration(call(t, s, "heartbeat", delegate)["lease_ms"].(int64)) * time.Millisecond
	clock.advance(lease - time.Millisecond)
	call(t, s, "delegate_release", release)
	clock.advance(time.Millisecond)

	// No SessionEnd or background sweep has run. Release must apply lease expiry itself.
	expectError(t, s, "delegate_release", release, "forbidden")
	call(t, s, "validate", parent)
	if got := countDelegateLinks(t, s, delegate.ExecutionID); got != 1 {
		t.Fatalf("lease expiry test needs the old credential to remain persisted, got %d links", got)
	}
}

func TestParentReleaseDoesNotTransferToSuccessorGeneration(t *testing.T) {
	s, clock, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	repo := info["repository_id"].(string)
	setDelegateClaimScope(t, s, repo, "worktree")
	release, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	parent.Source = "shim"
	lease := time.Duration(call(t, s, "heartbeat", parent)["lease_ms"].(int64)) * time.Millisecond
	call(t, s, "touch", touchRequest(delegate, "edit", "owned"))
	clock.advance(lease)
	successor, _ := session(t, s, 1)
	if successor.ExecutionID == parent.ExecutionID || successor.Generation != parent.Generation+1 {
		t.Fatalf("parent generation did not advance: old = %+v, new = %+v", parent, successor)
	}

	expectError(t, s, "delegate_release", release, "lost")
	successor.DelegateExecutionID, successor.Token = delegate.ExecutionID, release.Token
	expectError(t, s, "delegate_release", successor, "forbidden")
	if claims := call(t, s, "claims", Request{RepositoryID: repo})["claims"].([]map[string]any); len(claims) != 1 || claims[0]["path"] != "owned" {
		t.Fatalf("parent replacement released delegate claims: %v", claims)
	}
}

func countDelegateLinks(t *testing.T, s *Store, delegateID string) int {
	t.Helper()
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM ClaimDelegation WHERE delegate_execution_id=?", delegateID).Scan(&n); err != nil {
		t.Fatal(err)
	}
	return n
}

// storeLegacyInvitation writes the pending row a hub stored per invitation before #567, which a
// database can still hold after an upgrade.
func storeLegacyInvitation(t *testing.T, s *Store, parent, delegate Request) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO ClaimDelegation
		(parent_execution_id,delegate_execution_id,invitation_hash,release_hash,expires_ms)
		VALUES(?,?,?,?,?)`, parent.ExecutionID, delegate.ExecutionID, id("legacy_"), id("legacy_"), int64(1)<<62); err != nil {
		t.Fatal(err)
	}
}

// A pending row left by an older hub neither blocks nor survives a new invitation to that pair.
func TestDelegateAcceptanceReplacesALegacyPendingRow(t *testing.T) {
	s, _, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
	storeLegacyInvitation(t, s, parent, delegate)
	release, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	if got := countDelegateLinks(t, s, delegate.ExecutionID); got != 1 {
		t.Fatalf("links after accepting over a legacy row = %d", got)
	}
	call(t, s, "delegate_release", release)
}

func TestSessionEndRevokesOnlyTheExactDelegatesCredentials(t *testing.T) {
	s, _, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	otherParent, _ := session(t, s, 3)
	otherDelegate, _ := session(t, s, 4)
	setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
	release, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	storeLegacyInvitation(t, s, otherParent, delegate)
	otherRelease, otherAccept := delegateClaimInvitation(t, s, parent, otherDelegate)
	call(t, s, "delegate_accept", otherAccept)

	staleEnd := delegate
	staleEnd.Generation++
	expectError(t, s, "end", staleEnd, "lost")
	if got := countDelegateLinks(t, s, delegate.ExecutionID); got != 2 {
		t.Fatalf("wrong generation removed links, got %d", got)
	}
	call(t, s, "end", delegate)
	if got := countDelegateLinks(t, s, delegate.ExecutionID); got != 0 {
		t.Fatalf("SessionEnd retained %d accepted or pending links", got)
	}
	expectError(t, s, "delegate_release", release, "forbidden")
	call(t, s, "delegate_release", otherRelease)
}

func TestSessionEndRetryRevokesCredentialLeftByAnOlderHub(t *testing.T) {
	s, _, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
	release, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	// Before explicit revocation an end retained the link despite marking the delegate ended.
	if _, err := s.db.Exec("UPDATE Execution SET state='ended' WHERE id=?", delegate.ExecutionID); err != nil {
		t.Fatal(err)
	}
	expectError(t, s, "delegate_release", release, "forbidden")
	call(t, s, "end", delegate)
	if got := countDelegateLinks(t, s, delegate.ExecutionID); got != 0 {
		t.Fatalf("end retry retained %d legacy links", got)
	}
}

func requireFreedDelegateClaim(t *testing.T, s *Store, waiter Request) {
	t.Helper()
	events := call(t, s, "events", waiter)["events"].([]map[string]any)
	n := 0
	for _, event := range events {
		if event["kind"] == "claim_available" {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("expected one waiter wake, got %d in %v", n, events)
	}
}

func TestDelegateClaimTransactionRollsBackOnStorageFailure(t *testing.T) {
	for _, op := range []string{"delegate_invite", "delegate_accept", "delegate_release", "end"} {
		t.Run(op, func(t *testing.T) {
			s, _, file := testStore(t)
			parent, info := session(t, s, 1)
			delegate, _ := session(t, s, 2)
			waiter, _ := session(t, s, 3)
			setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
			request := parent
			request.DelegateExecutionID = delegate.ExecutionID
			if op != "delegate_invite" {
				release, accept := delegateClaimInvitation(t, s, parent, delegate)
				request = accept
				if op != "delegate_accept" {
					call(t, s, "delegate_accept", accept)
					call(t, s, "touch", touchRequest(delegate, "edit", "held"))
					call(t, s, "touch", touchRequest(waiter, "wait", "held"))
					request = release
					if op == "end" {
						request = delegate
					}
				}
			}
			snapshot := func() string {
				var links string
				if err := s.db.QueryRow("SELECT COALESCE(GROUP_CONCAT(invitation_hash || ':' || release_hash || ':' || accepted), '') FROM ClaimDelegation").Scan(&links); err != nil {
					t.Fatal(err)
				}
				return links + databaseState(t, s)
			}
			f := installFaultDriver(t, s, file)
			before := snapshot()
			f.trace = nil
			f.discover = true
			if _, err := s.Call(context.Background(), op, request); !errors.Is(err, errStorageFault) {
				t.Fatalf("discovery = %v", err)
			}
			trace := append([]string(nil), f.trace...)
			f.discover = false
			for i, stmt := range trace {
				f.count, f.at = 0, i+1
				_, err := s.Call(context.Background(), op, request)
				f.at = 0
				if !errors.Is(err, errStorageFault) || snapshot() != before {
					t.Fatalf("fault in %q returned %v or changed committed state", stmt, err)
				}
			}
			call(t, s, op, request)
			// An invitation stores nothing before the delegate consents (#567).
			if (snapshot() == before) != (op == "delegate_invite") {
				t.Fatal("retry never committed, or the invitation was stored")
			}
		})
	}
}

func TestDelegateInvitationCannotFollowARepositoryChange(t *testing.T) {
	s, _, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	_, different := register(t, s, "different", "/different", frontendRemote, "different")
	setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
	_, accept := delegateClaimInvitation(t, s, parent, delegate)

	// The repository can change independently of an invitation. Losing that shared
	// context must not grant release in the newly joined repository.
	if _, err := s.db.Exec("UPDATE Execution SET repository_id=? WHERE id=?", different, parent.ExecutionID); err != nil {
		t.Fatal(err)
	}
	expectError(t, s, "delegate_accept", accept, "forbidden")
}

func TestClaimDelegationRetentionRemovesEndpointCredentials(t *testing.T) {
	s, clock, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
	_, accept := delegateClaimInvitation(t, s, parent, delegate)
	call(t, s, "delegate_accept", accept)
	clock.advance(31 * 24 * time.Hour)
	call(t, s, "expire", Request{})
	if got := countDelegateLinks(t, s, delegate.ExecutionID); got != 1 {
		t.Fatalf("retention test needs a persisted link, got %d", got)
	}
	if _, err := s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	var n int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM ClaimDelegation").Scan(&n); err != nil || n != 0 {
		t.Fatalf("retained %d credentials, err = %v", n, err)
	}
}

// An invitation is sent before its target consents, so the inviter learns nothing from it about
// the target: whether it exists, is live, or works in the same repository (#567). Each answer has
// the same shape and expiry, and only a live delegate in the parent's repository can accept.
func TestDelegateInvitationAnswersAlikeForEveryTarget(t *testing.T) {
	s, _, _ := testStore(t)
	parent, info := session(t, s, 1)
	delegate, _ := session(t, s, 2)
	ended, _ := session(t, s, 3)
	call(t, s, "end", ended)
	foreign, foreignRepo := register(t, s, "foreign", "/foreign", frontendRemote, "foreign")
	setDelegateClaimScope(t, s, info["repository_id"].(string), "worktree")
	setDelegateClaimScope(t, s, foreignRepo, "worktree")

	var first map[string]any
	accepts := map[string]Request{}
	for name, target := range map[string]Request{
		"live": delegate, "missing": {ExecutionID: "ex_missing"}, "ended": ended, "foreign": foreign,
	} {
		request := parent
		request.DelegateExecutionID = target.ExecutionID
		got := call(t, s, "delegate_invite", request)
		keys := slices.Sorted(maps.Keys(got))
		if !slices.Equal(keys, []string{"expires_at", "invitation", "release_credential"}) {
			t.Fatalf("%s: answer = %v", name, got)
		}
		if first == nil {
			first = got
		} else if got["expires_at"] != first["expires_at"] {
			t.Fatalf("%s: expires_at %v differs from %v", name, got["expires_at"], first["expires_at"])
		}
		target.Token = got["invitation"].(string)
		accepts[name] = target
	}

	var stored int
	if err := s.db.QueryRow("SELECT COUNT(*) FROM ClaimDelegation").Scan(&stored); err != nil || stored != 0 {
		t.Fatalf("invitations stored %d links before consent: %v", stored, err)
	}
	// An invitation names its delegate, so no other live session can use it.
	missing := delegate
	missing.Token = accepts["missing"].Token
	expectError(t, s, "delegate_accept", missing, "forbidden")
	expectError(t, s, "delegate_accept", accepts["ended"], "lost")
	expectError(t, s, "delegate_accept", accepts["foreign"], "forbidden")
	if got := call(t, s, "delegate_accept", accepts["live"]); got["parent_execution_id"] != parent.ExecutionID {
		t.Fatalf("accepted link = %v", got)
	}
}

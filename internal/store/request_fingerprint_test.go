package store

import (
	"crypto/sha256"
	"encoding/json"
	"reflect"
	"testing"
)

// goldenV0113JSON is the operation document v0.1.13 hashed for one grouped touch.
// The digest below is sha256 of these exact bytes. It is not produced by hashing
// today's Request, which has fields that release did not.
const goldenV0113JSON = `{"Route":"touch_files","Request":{"common_dir":"","status":null,"reply_to":"","q":"","agent":"","dry_run":false,"before":"","checked_at":"","clients":null,"client":"","session_id":"","host":"","cwd":"","worktree":"","worktree_id":"","receipt":false,"receipts":null,"remote_url":"","root_commit":"","branch":"","parent_session_id":"","client_pid":0,"client_pid_start_ms":0,"single_session":false,"source":"","execution":"","exclude":"","hand_over":"","execution_id":"ex_golden","generation":1,"key":"","tool_call_id":"legacy","paths":null,"rename_from":"","rename_to":"","groups":[{"worktree":"/repo/w2","worktree_id":"dev:editor","common_dir":"/repo/w2/.git","remote_url":"https://example.com/team/project.git","root_commit":"root","paths":["src/api.go"]}],"kind":"","path":"","repo_wide":false,"ttl_s":0,"fence":0,"all":false,"token":"","to":null,"subject":"","body":"","attempt":0,"handled":false,"repository_id":"","after":0,"limit":0,"consumer_id":"","stream":"","attention":false}}`

const goldenV0113Digest = "a3d9fdf1c4834230aea94282bf367ec62e788d59f116a913781f89ed5ff82f09"

func TestLegacyFingerprintMatchesTheV0113Digest(t *testing.T) {
	sum := sha256.Sum256([]byte(goldenV0113JSON))
	if got := fmtHex(sum[:]); got != goldenV0113Digest {
		t.Fatalf("fixture digest %s", got)
	}
	modern := Request{
		ExecutionID: "ex_golden", Generation: 1, ToolCallID: "legacy",
		LastMessageID: "m1", ClaimAutoScope: "worktree",
		Groups: []ClaimGroup{{
			Worktree: "/repo/w2", WorktreeID: "dev:editor", CommonDir: "/repo/w2/.git",
			RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "release",
			Paths: []string{"src/api.go"},
		}},
	}
	if got := fmtHex(legacyOperationHash("touch_files", modern)); got != goldenV0113Digest {
		t.Fatalf("legacy hash %s", got)
	}
}

func fmtHex(b []byte) string {
	const digits = "0123456789abcdef"
	out := make([]byte, len(b)*2)
	for i, v := range b {
		out[i*2] = digits[v>>4]
		out[i*2+1] = digits[v&0x0f]
	}
	return string(out)
}

// A v0.1.13 grouped refusal hashed the checkout path and no branch. After the
// upgrade the hook sends a branch, and may spell the same checkout another way.
// Either used to be key_reused, which the hook fails open. A path with no
// worktree id still identifies the checkout, so it cannot replay another allow.
func TestAGroupedRefusalStaysCachedWhenDisplayMetadataChanges(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	editor, _ := session(t, s, 2)
	call(t, s, "touch", touchRequest(holder, "hold", "src/api.go"))

	group := func(worktree, id, common, remote, root, branch, path string) ClaimGroup {
		return ClaimGroup{
			Worktree: worktree, WorktreeID: id, CommonDir: common, RemoteURL: remote, RootCommit: root, Branch: branch, Paths: []string{path},
		}
	}
	remote := "https://example.com/team/project.git"
	first := filesTouch(editor, "edit", group("/repo/w2", "dev:editor", "/repo/w2/.git", remote, "root", "main", "src/api.go"))
	denied := call(t, s, "touch_files", first)
	if denied["action"] != "deny" || denied["message"] == "" {
		t.Fatalf("refusal: %v", denied)
	}
	same := func(got map[string]any) {
		t.Helper()
		if got["action"] != "deny" || got["message"] != denied["message"] {
			t.Fatalf("cached refusal: action %v message %v", got["action"], got["message"])
		}
	}
	aliased := filesTouch(editor, "edit", group("/home/editor/checkout", "dev:editor", "/home/editor/checkout/.git", remote, "root", "feature", "src/api.go"))
	aliased.LastMessageID = "m1"
	aliased.ClaimAutoScope = "repository"
	same(call(t, s, "touch_files", aliased))

	// A different checkout id is a different request. So is a path with no id.
	expectError(t, s, "touch_files", filesTouch(editor, "edit", group("/repo/w2", "dev:other", "/repo/w2/.git", remote, "root", "feature", "src/api.go")), "key_reused")
	expectError(t, s, "touch_files", filesTouch(editor, "edit", group("/home/editor/checkout", "", "/home/editor/checkout/.git", remote, "root", "feature", "src/api.go")), "key_reused")
	// The id now names another history. The path stays in the hash.
	expectError(t, s, "touch_files", filesTouch(editor, "edit", group("/repo/w2", "dev:editor", "/repo/w2/.git", "https://example.com/other.git", "root", "feature", "src/api.go")), "key_reused")

	legacy := filesTouch(editor, "legacy", group("/repo/w2", "dev:editor", "/repo/w2/.git", remote, "root", "main", "src/api.go"))
	legacyDenied := call(t, s, "touch_files", legacy)
	if legacyDenied["action"] != "deny" || legacyDenied["message"] == "" {
		t.Fatalf("legacy refusal: %v", legacyDenied)
	}
	stored := legacy
	stored.Groups[0].Branch = ""
	hash := legacyOperationHash("touch_files", stored)
	res, err := s.db.Exec(`UPDATE Operation SET request_hash=? WHERE key=?`, hash, "touch_files:legacy")
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("stored v0.1.13 hash: %d %v", n, err)
	}
	again := filesTouch(editor, "legacy", group("/repo/w2", "dev:editor", "/repo/w2/.git", remote, "root", "release", "src/api.go"))
	again.LastMessageID = "later"
	again.ClaimAutoScope = "worktree"
	got := call(t, s, "touch_files", again)
	if got["action"] != "deny" || got["message"] != legacyDenied["message"] {
		t.Fatalf("v0.1.13 retry: action %v message %v", got["action"], got["message"])
	}
	expectError(t, s, "touch_files", filesTouch(editor, "legacy", group("/repo/w2", "dev:editor", "/repo/w2/.git", remote, "root", "release", "src/other.go")), "key_reused")
}

// Two checkouts with no worktree id are different requests even when the tool
// call id is reused. Replaying the first allow would grant the second checkout.
func TestAnUnidentifiedCheckoutDoesNotReplayAnotherAllow(t *testing.T) {
	s, _, _ := testStore(t)
	editor, _ := session(t, s, 2)
	remote := "https://example.com/team/project.git"
	first := filesTouch(editor, "once", ClaimGroup{Worktree: "/repo/w2", CommonDir: "/repo/w2/.git", RemoteURL: remote, RootCommit: "root", Paths: []string{"a.go"}})
	allowed := call(t, s, "touch_files", first)
	if allowed["action"] != "allow" || len(allowed["granted"].([]map[string]any)) != 1 {
		t.Fatal(allowed)
	}
	other := filesTouch(editor, "once", ClaimGroup{Worktree: "/repo/other", CommonDir: "/repo/other/.git", RemoteURL: remote, RootCommit: "root", Paths: []string{"a.go"}})
	expectError(t, s, "touch_files", other, "key_reused")
}

// A submodule checkout already known to the hub keeps one hash when the hook
// spells its path and common dir another way. An id that names no repository
// does not.
func TestAnEstablishedCheckoutAliasKeepsTheCachedDecision(t *testing.T) {
	s, _, _ := testStore(t)
	parent, _ := register(t, s, "parent", "/src/snapper", superRemote, "snapper-root")
	holder, _ := register(t, s, "fe", "/src/snapper/frontend", frontendRemote, "frontend-root")
	call(t, s, "touch", touchRequest(holder, "hold", "src/a.ts"))
	group := submodule("src/a.ts")
	group.WorktreeID = "dev:fe"
	group.Branch = "main"
	denied := call(t, s, "touch_files", filesTouch(parent, "edit", group))
	if denied["action"] != "deny" {
		t.Fatal(denied)
	}
	alias := group
	alias.Worktree = "/alias/frontend"
	alias.CommonDir = "/alias/.git/modules/frontend"
	alias.Branch = "feature"
	got := call(t, s, "touch_files", filesTouch(parent, "edit", alias))
	if got["action"] != "deny" || got["message"] != denied["message"] {
		t.Fatalf("alias retry: %v", got)
	}
	if _, err := s.db.Exec(`INSERT INTO WorktreeAlias(host_id,worktree_id,worktree,remote_url,root_commit) VALUES('host','dev:orphan','/orphan',?,?)`, frontendRemote, "frontend-root"); err != nil {
		t.Fatal(err)
	}
	orphan := group
	orphan.Worktree = "/orphan"
	orphan.WorktreeID = "dev:orphan"
	orphan.CommonDir = "/orphan/.git"
	expectError(t, s, "touch_files", filesTouch(parent, "edit", orphan), "key_reused")
}

func TestGroupedExplicitClaimReplayIgnoresBranchMetadata(t *testing.T) {
	s, _, _ := testStore(t)
	e, _ := session(t, s, 1)
	checkout := submodule()
	checkout.WorktreeID = "dev:fe"
	checkout.Prefix = "fe"
	checkout.Branch = "main"
	request := claimRequest(e, "explicit-branch", "fe/src/api.ts", "exact")
	request.Checkout = &checkout
	granted := call(t, s, "claim_files", request)
	checkout.Branch = "renamed"
	replay := call(t, s, "claim_files", request)
	if replay["token"] != granted["token"] || replay["fence"] == nil {
		t.Fatal("branch change did not replay the grouped explicit claim", granted, replay)
	}
}

// storeAsV0113 runs a grouped touch and rewrites its operation as v0.1.13 left it: that release's
// hash, and conflicts without the claim's own expiry.
func storeAsV0113(t *testing.T, s *Store, r Request) map[string]any {
	t.Helper()
	answer := call(t, s, "touch_files", r)
	for _, c := range answer["conflicts"].([]map[string]any) {
		if _, ok := c["claim_expires_at"]; !ok {
			t.Fatal("a current conflict lost the key that dates older refusals", c)
		}
		delete(c, "claim_expires_at")
	}
	body, err := json.Marshal(answer)
	if err != nil {
		t.Fatal(err)
	}
	res, err := s.db.Exec(`UPDATE Operation SET request_hash=?,result_json=? WHERE key=?`, legacyOperationHash("touch_files", r), string(body), "touch_files:"+r.ToolCallID)
	if err != nil {
		t.Fatal(err)
	}
	if n, err := res.RowsAffected(); err != nil || n != 1 {
		t.Fatalf("stored v0.1.13 row: %d %v", n, err)
	}
	return answer
}

// Releases before v0.1.18 hashed the checkout path as sent, so a retry that spells
// the same checkout another way matches neither digest (#638). key_reused would let
// the hook allow the edit despite the live claim. The stored refusal is returned.
func TestALegacyRefusalRetriedUnderAnotherSpellingStillRefuses(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	editor, _ := session(t, s, 2)
	call(t, s, "touch", touchRequest(holder, "hold", "src/api.go"))
	group := func(worktree, branch, path string) ClaimGroup {
		return ClaimGroup{
			Worktree: worktree, WorktreeID: "dev:editor", CommonDir: worktree + "/.git", Branch: branch,
			RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{path},
		}
	}
	denied := storeAsV0113(t, s, filesTouch(editor, "refused", group("/repo/w2", "", "src/api.go")))
	if denied["action"] != "deny" {
		t.Fatalf("refusal: %v", denied)
	}
	before := claimRetryRows(t, s)
	got := call(t, s, "touch_files", filesTouch(editor, "refused", group("/home/editor/checkout", "main", "src/api.go")))
	if got["action"] != "deny" || got["message"] != denied["message"] || len(got["granted"].([]any)) != 0 {
		t.Fatalf("respelled v0.1.13 retry: %v", got)
	}
	if after := claimRetryRows(t, s); !reflect.DeepEqual(after, before) {
		t.Fatal("refusing a respelled retry changed the claims, waits or retry record")
	}

	// An allow is never replayed for a request that does not match it.
	allowed := storeAsV0113(t, s, filesTouch(editor, "allowed", group("/repo/w2", "", "src/free.go")))
	if allowed["action"] != "allow" {
		t.Fatalf("grant: %v", allowed)
	}
	expectError(t, s, "touch_files", filesTouch(editor, "allowed", group("/home/editor/checkout", "main", "src/free.go")), "key_reused")
}

// A retry of an old refusal may meet a current conflict that is weaker than the refusal, because a
// repository changed its claim scope since. The answer is never weaker than what was stored, and a
// current conflict that is stricter wins.
func TestARespelledRetryIsNeverWeakerThanTheOldRefusal(t *testing.T) {
	for _, tc := range []struct{ name, super, sub, later, want string }{
		{"a current warning does not replace a denial", "deny", "warn", "warn", "deny"},
		{"a current denial replaces a warning", "warn", "warn", "deny", "deny"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, _, _ := testStore(t)
			editor, super := register(t, s, "editor", "/src/snapper", superRemote, "snapper-root")
			holder, _ := register(t, s, "holder", "/src/snapper2", superRemote, "snapper-root")
			subHolder, sub := register(t, s, "fe", "/src/snapper/frontend", frontendRemote, "frontend-root")
			policy := func(repo, action string) {
				t.Helper()
				if err := s.SetRepositoryPolicy(t.Context(), repo, "folded", action); err != nil {
					t.Fatal(err)
				}
			}
			policy(super, tc.super)
			policy(sub, tc.sub)
			call(t, s, "claim", claimRequest(holder, "super", "main.go", "exact"))
			call(t, s, "claim", claimRequest(subHolder, "sub", "src/a.ts", "exact"))
			groups := func(root string) []ClaimGroup {
				return []ClaimGroup{
					{Worktree: root, WorktreeID: "dev:super", CommonDir: root + "/.git", RemoteURL: superRemote, RootCommit: "snapper-root", Paths: []string{"main.go"}},
					{Worktree: root + "/frontend", WorktreeID: "dev:fe", CommonDir: root + "/.git/modules/frontend", RemoteURL: frontendRemote, RootCommit: "frontend-root", Paths: []string{"src/a.ts"}},
				}
			}
			old := storeAsV0113(t, s, filesTouch(editor, "edit", groups("/src/snapper")...))
			if old["action"] != tc.super || len(old["conflicts"].([]map[string]any)) != 2 {
				t.Fatalf("stored refusal: %v", old)
			}
			setScope(t, s, sub, "worktree")
			policy(sub, tc.later)
			got := call(t, s, "touch_files", filesTouch(editor, "edit", groups("/alias/snapper")...))
			if got["action"] != tc.want {
				t.Fatalf("the old hub said %v and the retry got %v", old["action"], got)
			}
		})
	}
}

// An old refusal answers a request with another hash only while the claim that refused it is held
// and still conflicts with a path that both name. Anything else that reuses a positional key stays
// a collision.
func TestAnOldRefusalStandsOnlyWhileItsClaimConflicts(t *testing.T) {
	s, _, _ := testStore(t)
	holder, repo := register(t, s, "holder", "/src/snapper2", superRemote, "snapper-root")
	editor, _ := register(t, s, "editor", "/src/snapper", superRemote, "snapper-root")
	_, other := register(t, s, "fe", "/src/snapper/frontend", frontendRemote, "frontend-root")
	group := func(root string, paths ...string) ClaimGroup {
		return ClaimGroup{Worktree: root, RemoteURL: superRemote, RootCommit: "snapper-root", Paths: paths}
	}
	refuse := func(key string) {
		t.Helper()
		call(t, s, "claim", claimRequest(holder, "hold-"+key, "src", "prefix"))
		if old := storeAsV0113(t, s, filesTouch(editor, key, group("/src/snapper", "src/a.ts"))); old["action"] != "deny" {
			t.Fatalf("stored refusal: %v", old)
		}
	}
	refuse("edit")
	for name, g := range map[string]ClaimGroup{
		"another path":               group("/alias/snapper", "src/c.ts"),
		"a path outside":             group("/alias/snapper", "../src/a.ts"),
		"the same path of a sibling": submodule("src/a.ts"),
	} {
		t.Run(name, func(t *testing.T) {
			expectError(t, s, "touch_files", filesTouch(editor, "edit", g), "key_reused")
		})
	}
	stands := func() {
		t.Helper()
		if got := call(t, s, "touch_files", filesTouch(editor, "edit", group("/alias/snapper", "src/b.ts", "SRC/a.ts"))); got["action"] != "deny" {
			t.Fatalf("the refusing claim is still held: %v", got)
		}
	}
	if err := s.SetRepositoryPolicy(t.Context(), repo, "folded", "deny"); err != nil {
		t.Fatal(err)
	}
	stands()
	// The refusal still names the repository that a merge has since removed.
	call(t, s, "merge", mergeRequest(repo, other, false))
	stands()

	call(t, s, "release", releaseAll(holder))
	expectError(t, s, "touch_files", filesTouch(editor, "edit", group("/alias/snapper", "src/a.ts", "src/b.ts")), "key_reused")
}

// A held claim that no longer conflicts does not keep an old refusal standing: under worktree scope
// automatic claims of different checkouts are exempt from each other.
func TestAnOldRefusalEndsWhenClaimScopeExemptsItsClaim(t *testing.T) {
	s, _, _ := testStore(t)
	holder, initial := scopeSession(t, s, "", "holder", "/repo/wt1", "dev:1", "main")
	editor, _ := scopeSession(t, s, "", "editor", "/repo/wt2", "dev:2", "side")
	call(t, s, "touch", touchRequest(holder, "hold", "a.go"))
	group := wtGroup("/repo/wt2", "dev:2", "side", "a.go")
	group.CommonDir = "/repo/.git"
	if old := storeAsV0113(t, s, filesTouch(editor, "edit", group)); old["action"] != "deny" {
		t.Fatalf("stored refusal: %v", old)
	}
	group.Worktree, group.CommonDir = "/alias/wt2", "/alias/.git"
	if got := call(t, s, "touch_files", filesTouch(editor, "edit", group)); got["action"] != "deny" {
		t.Fatalf("the claim still conflicts under repository scope: %v", got)
	}
	setScope(t, s, initial["repository_id"].(string), "worktree")
	expectError(t, s, "touch_files", filesTouch(editor, "edit", group), "key_reused")
}

// A refusal for grants that overlap inside one request names no held claim. It is a current answer,
// not an old one, so the single-checkout edit it advises, under a reused key, is not refused by it.
func TestAPlannedOverlapIsNotAnOldRefusal(t *testing.T) {
	s, _, _ := testStore(t)
	editor, initial := scopeSession(t, s, "", "a", "/repo/wt1", "dev:1", "main")
	setScope(t, s, initial["repository_id"].(string), "worktree")
	keyed, unkeyed := wtGroup("/repo/wt1", "dev:1", "main", "a.go"), wtGroup("/repo/wt2", "", "side", "a.go")
	planned := call(t, s, "touch_files", filesTouch(editor, "positional", keyed, unkeyed))
	conflicts := planned["conflicts"].([]map[string]any)
	if planned["action"] != "deny" || len(conflicts) != 1 || conflicts[0]["fence"] != nil {
		t.Fatalf("planned overlap: %v", planned)
	}
	expectError(t, s, "touch_files", filesTouch(editor, "positional", keyed), "key_reused")
}

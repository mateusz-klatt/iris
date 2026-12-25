package store

import (
	"encoding/base64"
	"errors"
	"fmt"
	"slices"
	"strings"
	"testing"
)

// memberHost is the ID that the hub gave the member's computer.
const memberHost = "h_0123456789abcdef"

// memberHub is a hub on which a member may write to alpha and read beta, and may not know of gamma.
// Nobody has opened delta. The owner's computer, office, works on the first three (ADR 051).
type memberHub struct {
	s      *Store
	clock  *fakeClock
	file   string
	member ConsoleAccount
	home   Principal
	repos  map[string]string
	office map[string]Request
}

func newMemberHub(t *testing.T) *memberHub {
	t.Helper()
	s, clock, file := testStore(t)
	h := &memberHub{s: s, clock: clock, file: file, repos: map[string]string{}, office: map[string]Request{}}
	for _, project := range []string{"alpha", "beta", "gamma"} {
		out := call(t, s, "sessions", projectCheckout("office", project))
		h.repos[project], h.office[project] = out["repository_id"].(string), sessionIn(out)
	}
	h.member = newSessionAccount(t, s, "member", "member")
	grantNamed(t, s, h.member, h.repos["alpha"], "rw")
	grantNamed(t, s, h.member, h.repos["beta"], "ro")
	h.home = personalToken(t, s, h.member, "ht_home", memberHost)
	return h
}

// personalToken is a computer's token that belongs to account.
func personalToken(t *testing.T, s *Store, account ConsoleAccount, name, host string) Principal {
	t.Helper()
	p := machineTestPrincipal(t, s, name, host)
	execAll(t, s, "UPDATE HostToken SET owner_account_id='"+account.ID+"',label='Laptop' WHERE name='"+name+"'")
	return p
}

func execAll(t *testing.T, s *Store, statements ...string) {
	t.Helper()
	for _, q := range statements {
		if _, err := s.db.Exec(q); err != nil {
			t.Fatal(q, err)
		}
	}
}

func sessionIn(registered map[string]any) Request {
	return Request{ExecutionID: registered["execution_id"].(string), Generation: registered["generation"].(int64)}
}

// projectCheckout is what a hook says of project's checkout on host.
func projectCheckout(host, project string) Request {
	root := "/src/" + project
	return Request{Client: "claude", Host: host, SessionID: project, Source: "hook", Cwd: root, Worktree: root, WorktreeID: "1:" + project,
		CommonDir: root + "/.git", RemoteURL: "https://example.com/team/" + project + ".git", RootCommit: "root-" + project, Branch: "main",
		ClientPID: 500, ClientPIDStartMS: placeStart}
}

// projectGroup is the same checkout as a call from another one names it. Alpha's is a linked worktree,
// because the member's session stands in the main one.
func projectGroup(project string) ClaimGroup {
	r := projectCheckout("", project)
	if project == "alpha" {
		r.Worktree, r.WorktreeID = "/src/alpha-linked", "1:linked"
	}
	return ClaimGroup{Worktree: r.Worktree, WorktreeID: r.WorktreeID, CommonDir: r.CommonDir, RemoteURL: r.RemoteURL, RootCommit: r.RootCommit, Branch: r.Branch}
}

// open starts the member's session in project.
func (h *memberHub) open(t *testing.T, project string) Request {
	t.Helper()
	return sessionIn(machineTestCall(t, h.s, h.home, "sessions", projectCheckout(memberHost, project)))
}

func (h *memberHub) grant(t *testing.T, project, mode string) {
	t.Helper()
	grantNamed(t, h.s, h.member, h.repos[project], mode)
}

// forgetRoot makes project a repository that only members' computers have opened. Their tokens never
// teach the hub a root commit.
func (h *memberHub) forgetRoot(t *testing.T, project string) {
	t.Helper()
	execAll(t, h.s, "UPDATE Repository SET root_commit='' WHERE id='"+h.repos[project]+"'")
}

// refuses checks that the member's computer gets the one refusal for a repository it can't write to,
// and that the hub stored nothing.
func (h *memberHub) refuses(t *testing.T, operation string, r Request) {
	t.Helper()
	before := databaseState(t, h.s)
	_, err := h.s.CallAuthorized(t.Context(), h.home, operation, r)
	machineTestError(t, err, "forbidden", "")
	if err.Error() != "this host token cannot access this repository" || len(err.(*Error).Details.(map[string]any)) != 0 {
		t.Fatalf("%s: %v", operation, err)
	}
	if databaseState(t, h.s) != before {
		t.Fatalf("a refused %s changed the database", operation)
	}
}

// A repository that is read-only, unknown to the member or unknown to the hub gets one answer, so
// nobody can find out with a member's token whether the hub has it.
func TestAMembersComputerWorksOnlyWhereTheMemberMayWrite(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	keyed := func(project string) Request {
		r := own
		r.Key = "key " + project
		return r
	}
	for operation, request := range map[string]func(project string) Request{
		"sessions": func(project string) Request {
			r := projectCheckout(memberHost, project)
			r.SessionID = "another"
			return r
		},
		"reconcile": func(project string) Request {
			r := projectCheckout(memberHost, project)
			r.SessionID, r.Kind, r.Status = "shell", "before", map[string]string{}
			return r
		},
		"check": func(project string) Request {
			r := projectCheckout(memberHost, project)
			r.Paths = []string{"a.go"}
			return r
		},
		// Each call also names a checkout that is allowed. It gets nothing either.
		"touch_files": func(project string) Request {
			allowed, g := projectGroup("alpha"), projectGroup(project)
			allowed.Paths, g.Paths = []string{"a.go"}, []string{"b.go"}
			return filesTouch(own, "touch "+project, allowed, g)
		},
		"claim_batch": func(project string) Request {
			allowed, g := projectGroup("alpha"), projectGroup(project)
			allowed.Claims, g.Claims = []ClaimSpec{{Path: "c.go", Kind: "exact"}}, []ClaimSpec{{Path: "d.go", Kind: "exact"}}
			return batchRequest(own, "batch "+project, nil, allowed, g)
		},
		"claim_files": func(project string) Request {
			g := projectGroup(project)
			g.Prefix = "sub"
			r := claimRequest(keyed(project), "claim "+project, "sub/e.go", "exact")
			r.Checkout = &g
			return r
		},
	} {
		t.Run(operation, func(t *testing.T) {
			for _, project := range []string{"beta", "gamma", "delta"} {
				h.refuses(t, operation, request(project))
			}
			machineTestCall(t, h.s, h.home, operation, request("alpha"))
		})
	}
	outside := machineTestCall(t, h.s, h.home, "sessions_outside", Request{Client: "claude", Host: memberHost, SessionID: "notes", Source: "hook", Cwd: "/home/u"})
	if outside["outside_git"] != true {
		t.Fatalf("no session outside git: %v", outside)
	}
	// A malformed group gets the answer that it gets from any token.
	_, err := h.s.CallAuthorized(t.Context(), h.home, "touch_files", filesTouch(own, "malformed", ClaimGroup{Paths: []string{"a.go"}}))
	machineTestError(t, err, "bad_request", "")
}

// The hub knows a checkout by its worktree ID and acts on the path that it stored for it. A call that
// names the session's own path with the ID of a checkout where access has ended is still about that
// checkout. It gets no claim there, and doesn't learn who else holds the file.
func TestAMembersComputerCannotReachALostCheckoutUnderItsOwnPath(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	own := h.open(t, "alpha")
	h.open(t, "beta")
	call(t, h.s, "touch", touchRequest(h.office["beta"], "held", "held.go"))
	disguised := projectGroup("beta")
	disguised.Worktree = projectCheckout(memberHost, "alpha").Worktree
	touch, batch, claim := disguised, disguised, disguised
	touch.Paths = []string{"held.go", "free.go"}
	batch.Claims = []ClaimSpec{{Path: "held.go", Kind: "exact"}, {Path: "free.go", Kind: "exact"}}
	claim.Prefix = "sub"
	file := claimRequest(own, "claim", "sub/free.go", "exact")
	file.Checkout = &claim
	for _, mode := range []string{"ro", ""} {
		if mode == "" {
			h.access(t, "member", false, map[string]string{"alpha": "rw"})
		} else {
			h.grant(t, "beta", mode)
		}
		h.refuses(t, "touch_files", filesTouch(own, "touch", touch))
		h.refuses(t, "claim_batch", batchRequest(own, "batch", nil, batch))
		h.refuses(t, "claim_files", file)
	}
	// With access again, the same call works in beta. So the refusals were about the access.
	h.access(t, "member", false, map[string]string{"alpha": "rw", "beta": "rw"})
	machineTestCall(t, h.s, h.home, "claim_files", file)
	if n := rowCount(t, h.s, "SELECT COUNT(*) FROM Claim WHERE repository_id=? AND path='free.go' AND revoked_ms IS NULL", h.repos["beta"]); n != 1 {
		t.Errorf("%d claims in beta, want 1", n)
	}
}

// The groups of a call are placed one after another, and the first can store the path that the hub then
// takes for the second one's worktree ID. So what counts is the repository that each group ends up in.
func TestAMembersGroupsCannotLeadEachOtherToALostRepository(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	own := h.open(t, "alpha")
	h.open(t, "beta")
	call(t, h.s, "touch", touchRequest(h.office["beta"], "held", "held.go"))
	h.access(t, "member", false, map[string]string{"alpha": "rw"})
	h.forgetRoot(t, "alpha")
	first := ClaimGroup{Worktree: "/src/elsewhere", WorktreeID: "1:new", CommonDir: "/src/alpha/.git", RootCommit: "root-beta"}
	second := ClaimGroup{Worktree: "/src/alpha", WorktreeID: "1:new", CommonDir: "/src/beta/.git", RootCommit: "root-beta"}
	touches, batches := []ClaimGroup{first, second}, []ClaimGroup{first, second}
	touches[0].Paths, touches[1].Paths = []string{"a.go"}, []string{"held.go", "free.go"}
	batches[0].Claims, batches[1].Claims = []ClaimSpec{{Path: "b.go", Kind: "exact"}}, []ClaimSpec{{Path: "held.go", Kind: "exact"}, {Path: "free.go", Kind: "exact"}}
	h.refuses(t, "touch_files", filesTouch(own, "touch", touches...))
	h.refuses(t, "claim_batch", batchRequest(own, "batch", nil, batches...))
	// With access again, the second group does lead to beta.
	h.access(t, "member", false, map[string]string{"alpha": "rw", "beta": "rw"})
	touches[1].Paths = []string{"free.go"}
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(own, "touch", touches...))
	if n := rowCount(t, h.s, "SELECT COUNT(*) FROM Claim WHERE repository_id=? AND path='free.go' AND revoked_ms IS NULL", h.repos["beta"]); n != 1 {
		t.Errorf("%d claims in beta, want 1", n)
	}
}

// A repeated call is answered from its saved answer, which names repositories. The checkout in the call
// can lead to the session's own path by then, so the check of that checkout says nothing about them.
func TestAMembersRepeatedCallShowsNothingOfALostRepository(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	own := h.open(t, "alpha")
	h.open(t, "beta")
	execAll(t, h.s, "UPDATE Repository SET auto_claim_scope='worktree' WHERE id='"+h.repos["beta"]+"'")
	for _, project := range []string{"alpha", "beta"} {
		call(t, h.s, "claim", claimRequest(h.office[project], "theirs", "theirs.go", "exact"))
	}
	group := func(project, path string) ClaimGroup {
		g := projectGroup(project)
		// The hub leaves the common_dir of a checkout that it knows out of what it compares. A repeated
		// call that names one counts as another request once its worktree ID leads elsewhere.
		g.CommonDir, g.Paths = "", []string{path}
		return g
	}
	saved := []Request{
		filesTouch(own, "granted", group("beta", "held.go")),
		filesTouch(own, "denied", group("beta", "theirs.go")),
		// This one's conflict is in alpha. Beta has a path that takes no claim.
		filesTouch(own, "ignored", group("alpha", "theirs.go"), group("beta", "node_modules/a.js")),
	}
	for i, want := range []string{"allow", "deny", "deny"} {
		if out := machineTestCall(t, h.s, h.home, "touch_files", saved[i]); out["action"] != want {
			t.Fatalf("got %v, want %s", out, want)
		}
	}
	h.access(t, "member", false, map[string]string{"alpha": "rw"})
	call(t, h.s, "touch", touchRequest(h.office["beta"], "held", "held.go"))
	refused := func() {
		t.Helper()
		for _, r := range saved {
			h.refuses(t, "touch_files", r)
		}
	}
	refused()
	// The key of an earlier call doesn't tell which repositories the hub has.
	for _, project := range []string{"beta", "gamma", "delta"} {
		h.refuses(t, "touch_files", filesTouch(own, "granted", group(project, "other.go")))
	}
	// Two calls about the session's own path give it the worktree ID of the lost checkout.
	h.forgetRoot(t, "alpha")
	beta := group("beta", "")
	renamed := ClaimGroup{Worktree: "/src/alpha", WorktreeID: beta.WorktreeID, Paths: []string{"a.go"}}
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(own, "first", renamed))
	renamed.RemoteURL, renamed.RootCommit = beta.RemoteURL, beta.RootCommit
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(own, "second", renamed))
	refused()
	// A saved conflict that doesn't say where it is could be anywhere. Other tokens still get it.
	execAll(t, h.s, "UPDATE Operation SET result_json=json_remove(result_json,'$.conflicts[0].repository_id') WHERE key='touch_files:denied'")
	refused()
	if out := call(t, h.s, "touch_files", saved[1]); out["action"] != "deny" {
		t.Fatalf("the saved refusal is gone: %v", out)
	}
}

// A repeated explicit claim or batch claim with a checkout returns forbidden rather than lost once
// the member loses write access to the claimed repository, even when the checkout's worktree ID
// later leads to the member's own repository (#864, point 25).
func TestAMembersRepeatedExplicitClaimRefusesALostRepository(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	own := h.open(t, "alpha")
	h.open(t, "beta")

	betaCheckout := projectGroup("beta")
	betaCheckout.CommonDir = ""
	betaCheckout.Prefix = "beta"

	single := claimRequest(own, "explicit-beta", "beta/one.go", "exact")
	single.Checkout = &betaCheckout
	singleOut := machineTestCall(t, h.s, h.home, "claim_files", single)

	batchGroup := betaCheckout
	batchGroup.Claims = []ClaimSpec{{Kind: "exact", Path: "beta/two.go"}}
	batch := batchRequest(own, "batch-alpha-beta", []ClaimSpec{{Kind: "exact", Path: "own.go"}}, batchGroup)
	batchOut := machineTestCall(t, h.s, h.home, "claim_batch", batch)
	ownFence := number(batchOut["claims"].([]map[string]any)[0]["fence"])

	// Release alpha's own claim in the batch first, then revoke beta access, then move beta's
	// worktree ID to alpha's path so requireGroups passes on replay.
	machineTestCall(t, h.s, h.home, "release", Request{ExecutionID: own.ExecutionID, Generation: own.Generation, Fence: ownFence})
	h.access(t, "member", false, map[string]string{"alpha": "rw"})
	h.forgetRoot(t, "alpha")
	renamed := ClaimGroup{Worktree: "/src/alpha", WorktreeID: betaCheckout.WorktreeID, Paths: []string{"a.go"}}
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(own, "move-1", renamed))
	renamed.RemoteURL, renamed.RootCommit = betaCheckout.RemoteURL, betaCheckout.RootCommit
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(own, "move-2", renamed))

	// Both single claim_files and mixed alpha+beta claim_batch answer forbidden, not lost.
	h.refuses(t, "claim_files", single)
	h.refuses(t, "claim_batch", batch)

	// Even if beta's Claim row is removed (e.g. after forget), claim_batch checks its saved
	// repository_id and still refuses the member with forbidden, while an unscoped caller gets lost.
	betaBatchFence := number(batchOut["claims"].([]map[string]any)[1]["fence"])
	execAll(t, h.s, "DELETE FROM Claim WHERE fence IN ("+fmt.Sprint(number(singleOut["fence"]))+","+fmt.Sprint(betaBatchFence)+")")
	h.refuses(t, "claim_batch", batch)
	expectError(t, h.s, "claim_batch", batch, "lost")
	expectError(t, h.s, "claim_files", single, "lost")
}

// Whatever names a session is refused once the member may not write to its repository.
func TestAMembersSessionNeedsWriteAccessForEveryCall(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	h.grant(t, "alpha", "ro")
	named := own
	named.Execution, named.Host, named.Client, named.RepositoryID = own.ExecutionID, memberHost, "claude", h.repos["alpha"]
	for _, operation := range strings.Fields("bind heartbeat end touch touch_files claim claim_files claim_batch release delegate_invite delegate_accept delegate_release messages inbox inbox_receipt ack receipts read_body read_message_body history thread events validate monitor_cursor agents claims agent_presence reconcile reconcile_scoped") {
		h.refuses(t, operation, named)
	}
	// These find the session by its ID.
	h.refuses(t, "sessions", projectCheckout(memberHost, "alpha"))
	h.refuses(t, "bind", Request{Client: "claude", Host: memberHost, SessionID: "alpha"})

	h.grant(t, "alpha", "rw")
	for operation, r := range map[string]Request{
		"validate": own, "sessions": projectCheckout(memberHost, "alpha"), "bind": {Client: "claude", Host: memberHost, SessionID: "alpha"},
	} {
		if out := machineTestCall(t, h.s, h.home, operation, r); out["execution_id"] != own.ExecutionID {
			t.Fatalf("%s: %v", operation, out)
		}
	}
	// Another computer's session stays out of reach, in the same repository too (ADR 040).
	_, err := h.s.CallAuthorized(t.Context(), h.home, "validate", h.office["alpha"])
	machineTestError(t, err, "unauthorized", "execution_unavailable")
	// A session that has ended is lost, so that its client registers again and gets the right answer.
	call(t, h.s, "end", own)
	h.grant(t, "alpha", "ro")
	_, err = h.s.CallAuthorized(t.Context(), h.home, "validate", own)
	machineTestError(t, err, "lost", "")
}

func TestAMembersSuccessionNeedsWriteAccess(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	lose(h.clock)
	call(t, h.s, "expire", Request{})
	successor := projectCheckout(memberHost, "alpha")
	successor = Request{Client: "claude", Host: memberHost, SessionID: "alpha", Source: "shim", PriorGeneration: own.Generation, PriorExecutionID: own.ExecutionID,
		ClientPID: successor.ClientPID, ClientPIDStartMS: successor.ClientPIDStartMS}
	h.grant(t, "alpha", "ro")
	h.refuses(t, "succeed", successor)
	h.grant(t, "alpha", "rw")
	first := machineTestCall(t, h.s, h.home, "succeed", successor)
	if again := machineTestCall(t, h.s, h.home, "succeed", successor); again["execution_id"] != first["execution_id"] {
		t.Fatalf("a repeated succession made another session: %v, then %v", first, again)
	}
	h.grant(t, "alpha", "ro")
	h.refuses(t, "succeed", successor)
}

// An agent's shell can stand in a checkout that the member may not write to, such as a submodule. The
// session keeps its own place, and the hub learns nothing about the checkout.
func TestAHookInARefusedCheckoutKeepsTheSessionInItsPlace(t *testing.T) {
	const identity = "Repository RepositoryAlias WorktreeAlias WorktreeIdentity"
	for _, project := range []string{"beta", "gamma", "delta"} {
		t.Run(project, func(t *testing.T) {
			h := newMemberHub(t)
			own := h.open(t, "alpha")
			known := tableState(t, h.s, identity)
			elsewhere := projectCheckout(memberHost, project)
			elsewhere.SessionID, elsewhere.Branch = "alpha", "topic"
			if out := machineTestCall(t, h.s, h.home, "sessions", elsewhere); out["execution_id"] != own.ExecutionID {
				t.Fatalf("the session moved: %v", out)
			}
			placed := storedExecution(t, h.s, own.ExecutionID)
			if placed.Repo != h.repos["alpha"] || placed.Worktree != "/src/alpha" || placed.Branch != "main" {
				t.Fatalf("the session lost its place: %+v", placed)
			}
			lose(h.clock)
			returned := machineTestCall(t, h.s, h.home, "sessions", elsewhere)
			assertReturned(t, storedExecution(t, h.s, own.ExecutionID), storedExecution(t, h.s, returned["execution_id"].(string)))
			if tableState(t, h.s, identity) != known {
				t.Fatal("the hub learned from a checkout that the member may not write to")
			}
			// Without write access to its place the session has none to return to.
			lose(h.clock)
			call(t, h.s, "expire", Request{})
			h.grant(t, "alpha", "ro")
			h.refuses(t, "sessions", elsewhere)
		})
	}
}

// A claim from before the grant was lowered keeps the branch that was seen then.
func TestAHookShowsNoBranchOfARefusedCheckout(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	h.grant(t, "beta", "rw")
	linked, beta := projectGroup("alpha"), projectGroup("beta")
	linked.Paths, beta.Paths = []string{"a.go"}, []string{"b.go"}
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(own, "both", linked, beta))
	h.grant(t, "beta", "ro")
	for _, g := range []ClaimGroup{linked, beta} {
		r := g.checkout(memberHost)
		r.Client, r.SessionID, r.Source, r.Branch = "claude", "alpha", "hook", "topic"
		r.ClientPID, r.ClientPIDStartMS = 500, placeStart
		machineTestCall(t, h.s, h.home, "sessions", r)
	}
	for project, branch := range map[string]string{"alpha": "topic", "beta": "main"} {
		if n := count(t, h.s, "SELECT COUNT(*) FROM Claim WHERE repository_id=? AND branch=?", h.repos[project], branch); n != 1 {
			t.Errorf("the claim in %s is not on %s", project, branch)
		}
	}
}

// A member could otherwise name the remote or the root of a project that nobody has opened yet, and
// its first session on another computer would join the member's repository.
func TestAMembersCheckoutPlacesNoOtherComputers(t *testing.T) {
	h := newMemberHub(t)
	unborn := projectCheckout("office", "unborn")
	unborn.RootCommit = ""
	h.repos["unborn"] = call(t, h.s, "sessions", unborn)["repository_id"].(string)
	h.grant(t, "unborn", "rw")
	known := map[string][]string{"alpha": aliasesOf(t, h.s, h.repos["alpha"]), "unborn": aliasesOf(t, h.s, h.repos["unborn"])}

	h.open(t, "alpha")
	h.open(t, "unborn") // it now names a root
	// The same checkout, known by its place on this computer, now has another project's remote.
	renamed := projectCheckout(memberHost, "alpha")
	renamed.SessionID, renamed.RemoteURL = "renamed", projectCheckout("", "delta").RemoteURL
	if out := machineTestCall(t, h.s, h.home, "sessions", renamed); out["repository_id"] != h.repos["alpha"] {
		t.Fatalf("the member's checkout moved: %v", out)
	}
	// The same directory by another path, such as a link, is the same place.
	renamed.SessionID, renamed.Cwd, renamed.Worktree, renamed.CommonDir = "linked", "/link/alpha", "/link/alpha", "/link/alpha/.git"
	if out := machineTestCall(t, h.s, h.home, "sessions", renamed); out["repository_id"] != h.repos["alpha"] {
		t.Fatalf("the member's checkout has another repository by another path: %v", out)
	}
	for project, before := range known {
		for _, alias := range aliasesOf(t, h.s, h.repos[project]) {
			if !slices.Contains(before, alias) && !strings.Contains(alias, memberHost) {
				t.Errorf("%s learned %q", project, alias)
			}
		}
	}
	if n := count(t, h.s, "SELECT COUNT(*) FROM Repository WHERE id=? AND root_commit=''", h.repos["unborn"]); n != 1 {
		t.Error("a member set the root of a repository")
	}
	for _, project := range []string{"delta", "unborn"} {
		first := projectCheckout("laptop", project)
		if project == "unborn" {
			first.RemoteURL = "https://example.com/someone/else.git"
		}
		out := call(t, h.s, "sessions", first)
		if repo := out["repository_id"]; repo == h.repos["alpha"] || repo == h.repos["unborn"] {
			t.Errorf("the first session in %s joined a member's repository", project)
		}
	}
}

// The owner can remove the names by which the hub knows a checkout. A session that stands there keeps
// its repository and works on, and the hub learns from it again where the checkout lies, as from any
// other session. Without one, a checkout that has no name is refused.
func TestAMembersSessionOutlivesTheNamesOfItsCheckout(t *testing.T) {
	own := projectCheckout(memberHost, "alpha")
	g := ClaimGroup{Worktree: own.Worktree, WorktreeID: own.WorktreeID, CommonDir: own.CommonDir, RemoteURL: own.RemoteURL, RootCommit: own.RootCommit, Branch: own.Branch, Paths: []string{"a.go"}}
	for operation, request := range map[string]func(Request) Request{
		"sessions":    func(Request) Request { return own },
		"touch_files": func(session Request) Request { return filesTouch(session, "own", g) },
	} {
		t.Run(operation, func(t *testing.T) {
			h := newMemberHub(t)
			session := h.open(t, "alpha")
			execAll(t, h.s, "DELETE FROM RepositoryAlias WHERE repository_id='"+h.repos["alpha"]+"'")
			another := own
			another.SessionID = "another"
			h.refuses(t, "sessions", another)
			machineTestCall(t, h.s, h.home, operation, request(session))
			if out := machineTestCall(t, h.s, h.home, "sessions", another); out["repository_id"] != h.repos["alpha"] {
				t.Fatalf("the checkout has another repository now: %v", out)
			}
			for _, alias := range aliasesOf(t, h.s, h.repos["alpha"]) {
				if !strings.Contains(alias, memberHost) {
					t.Errorf("the hub learned %q", alias)
				}
			}
		})
	}
}

// An operation without a rule for a member's token is closed to it, and open to the owner's.
func TestAMembersTokenGetsNoOperationWithoutARule(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	machineTestCall(t, h.s, h.home, "history", own)
	delete(memberOperations, "history")
	defer func() { memberOperations["history"] = true }()
	_, err := h.s.CallAuthorized(t.Context(), h.home, "history", own)
	machineTestError(t, err, "forbidden", "")
	call(t, h.s, "history", own)
	machineTestCall(t, h.s, machineTestPrincipal(t, h.s, "office", "office"), "history", h.office["alpha"])
}

func TestAMembersMailGoesOnlyWhereTheMemberMayWrite(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	agents := map[string]string{"delta": "claude-office-delta"}
	ids := map[string]string{"delta": "ag_delta"}
	for project, r := range h.office {
		e := storedExecution(t, h.s, r.ExecutionID)
		agents[project], ids[project] = e.Name, e.AgentID
	}
	repo := func(project string) string {
		if project == "delta" {
			return "rp_delta"
		}
		return h.repos[project]
	}
	for _, project := range []string{"alpha", "beta", "gamma", "delta"} {
		for _, address := range []string{agents[project], ids[project], "human:" + project, "human:" + repo(project), "repo:" + project, "repo:" + repo(project)} {
			messages := count(t, h.s, "SELECT COUNT(*) FROM Message")
			// The first recipient is allowed. Nothing goes to them either.
			out, err := h.s.CallAuthorized(t.Context(), h.home, "messages", sendTo(own, "to "+address, "text", "human", address))
			if project == "alpha" {
				if err != nil || count(t, h.s, "SELECT COUNT(*) FROM Message") != messages+1 {
					t.Errorf("%s: %v %v", address, out, err)
				}
				continue
			}
			machineTestError(t, err, "not_found", "")
			unknown := "no agent on this hub is called " + address
			if _, name, ok := strings.Cut(address, ":"); ok {
				unknown = "no repository is called " + name
			}
			if err.Error() != unknown || count(t, h.s, "SELECT COUNT(*) FROM Message") != messages {
				t.Errorf("%s: %v", address, err)
			}
		}
	}
	// A repository that the member doesn't know of can't make a name ambiguous.
	execAll(t, h.s, "UPDATE Repository SET name='alpha' WHERE name='gamma'")
	machineTestCall(t, h.s, h.home, "messages", sendTo(own, "one alpha", "text", "human:alpha"))
	expectError(t, h.s, "messages", sendTo(h.office["alpha"], "two alphas", "text", "human:alpha"), "ambiguous")
}

// memberMail has the owner's session of each project write to the member's agent. It returns the
// messages and their deliveries by project.
func (h *memberHub) memberMail(t *testing.T, own Request) (messages, deliveries map[string]string) {
	t.Helper()
	messages, deliveries = map[string]string{}, map[string]string{}
	name := storedExecution(t, h.s, own.ExecutionID).Name
	for _, project := range []string{"alpha", "beta", "gamma"} {
		out := call(t, h.s, "messages", sendTo(h.office[project], "from "+project, "news of "+project, name))
		messages[project], deliveries[project] = out["message_id"].(string), firstDelivery(out)["id"].(string)
	}
	return messages, deliveries
}

// Mail from a repository that the member may no longer see is as unknown as mail that never was, on
// every route, and nothing counts it.
func TestAMembersComputerReadsOnlyWhatTheMemberMayRead(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	messages, deliveries := h.memberMail(t, own)
	read := func(operation string, change func(*Request)) map[string]any {
		t.Helper()
		r := own
		change(&r)
		return machineTestCall(t, h.s, h.home, operation, r)
	}
	unknown := func(operation, known, never string) {
		t.Helper()
		var texts []string
		for _, key := range []string{known, never} {
			r := own
			r.Key, r.Attempt = key, 1
			_, err := h.s.CallAuthorized(t.Context(), h.home, operation, r)
			machineTestError(t, err, "not_found", "")
			texts = append(texts, err.Error())
		}
		if texts[0] != texts[1] {
			t.Errorf("%s tells hidden mail from none: %q", operation, texts)
		}
	}
	listed := func(rows any) []string {
		var found []string
		for _, row := range rows.([]map[string]any) {
			found = append(found, row["message_id"].(string))
		}
		slices.Sort(found)
		return found
	}
	visible := []string{messages["alpha"], messages["beta"]}
	slices.Sort(visible)

	// What says that mail is waiting. Each count is the inbox's.
	if n := machineTestCall(t, h.s, h.home, "sessions", projectCheckout(memberHost, "alpha"))["unread"]; n != 2 {
		t.Errorf("a registration counts %v unread", n)
	}
	if out := read("monitor_cursor", func(*Request) {}); out["pending"] != 2 {
		t.Errorf("a monitor counts %v pending", out["pending"])
	}
	asked := read("events", func(r *Request) { r.Attention = true })
	if asked["pending"] != 2 || asked["attention"].(map[string]any)["unread"] != 2 {
		t.Errorf("events count %v pending, attention %v", asked["pending"], asked["attention"])
	}
	settled := 0
	for _, e := range asked["events"].([]map[string]any) {
		if e["kind"] == "inbox_changed" && e["settled"] == true {
			settled++
		}
	}
	if settled != 1 {
		t.Errorf("%d events need no attention, want the hidden one: %v", settled, asked["events"])
	}
	if out := read("events", func(r *Request) { r.Stream = "another" }); out["snapshot"].(map[string]any)["unread"] != 2 {
		t.Errorf("a snapshot counts %v", out["snapshot"])
	}

	inbox := read("inbox", func(r *Request) { r.Limit = 2; r.Receipt = true })
	if got := listed(inbox["deliveries"]); !slices.Equal(got, visible) || inbox["more"] != false {
		t.Errorf("inbox: %v, more %v", got, inbox["more"])
	}
	if got := listed(read("history", func(*Request) {})["messages"]); !slices.Equal(got, visible) {
		t.Errorf("history: %v", got)
	}
	for _, project := range []string{"alpha", "beta"} {
		for operation, key := range map[string]string{"thread": messages[project], "read_message_body": messages[project], "read_body": deliveries[project]} {
			read(operation, func(r *Request) { r.Key = key })
		}
		read("ack", func(r *Request) { r.Key, r.Attempt = deliveries[project], 1 })
	}
	unknown("thread", messages["gamma"], "ms_none")
	unknown("read_message_body", messages["gamma"], "ms_none")
	unknown("read_body", deliveries["gamma"], "dl_none")
	unknown("receipts", messages["gamma"], "ms_none")
	// The hidden mail was fetched before the member lost the grant, and its receipt is due.
	execAll(t, h.s, "UPDATE Delivery SET execution_id='"+own.ExecutionID+"',attempt=1,receipt_due_ms=9000000000000 WHERE id='"+deliveries["gamma"]+"'")
	unknown("ack", deliveries["gamma"], "dl_none")
	read("inbox_receipt", func(r *Request) { r.Receipts = []Receipt{{ID: deliveries["gamma"], Attempt: 1}} })
	if n := count(t, h.s, "SELECT COUNT(*) FROM Delivery WHERE id=? AND attention=1 AND receipt_due_ms IS NOT NULL", deliveries["gamma"]); n != 1 {
		t.Error("a receipt settled mail that the member may not see")
	}

	// A reply follows a thread that the member may read, and finds no other.
	reply := func(project string) (map[string]any, error) {
		r := sendTo(own, "reply to "+project, "text", "human")
		r.ReplyTo = messages[project]
		return h.s.CallAuthorized(t.Context(), h.home, "messages", r)
	}
	if out, err := reply("beta"); err != nil || out["thread_id"] != messages["beta"] {
		t.Errorf("a reply to readable mail: %v %v", out, err)
	}
	_, err := reply("gamma")
	machineTestError(t, err, "not_found", "")

	// With the grant the same mail is there, as it always was for the owner's token.
	h.grant(t, "gamma", "ro")
	read("thread", func(r *Request) { r.Key = messages["gamma"] })
	read("ack", func(r *Request) { r.Key, r.Attempt = deliveries["gamma"], 1 })
}

func TestAMembersComputerListsOnlyWhatTheMemberMayRead(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	sent := machineTestCall(t, h.s, h.home, "messages", sendTo(own, "mine", "text", "human"))
	mine := own
	mine.Key = sent["message_id"].(string)
	if out := machineTestCall(t, h.s, h.home, "receipts", mine); len(out["recipients"].([]map[string]any)) != 1 {
		t.Errorf("receipts of my own message: %v", out)
	}
	_, outside := outsideSession(t, h.s, "office", "notes", "/home/owner")
	machineTestCall(t, h.s, h.home, "sessions_outside", Request{Client: "claude", Host: memberHost, SessionID: "notes", Source: "hook", Cwd: "/home/u"})
	// No grant opens another computer's sessions outside git.
	grantNamed(t, h.s, h.member, outside["repository_id"].(string), "rw")
	for repo, readable := range map[string]bool{
		h.repos["alpha"]: true, h.repos["beta"]: true, h.repos["gamma"]: false, "rp_unknown": false, outside["repository_id"].(string): false,
	} {
		for _, operation := range []string{"agents", "agents_page", "claims"} {
			_, err := h.s.CallAuthorized(t.Context(), h.home, operation, Request{RepositoryID: repo})
			if readable && err != nil {
				t.Errorf("%s: %v", operation, err)
			}
			if !readable {
				machineTestError(t, err, "not_found", "")
			}
		}
	}
	for _, operation := range []string{"agents", "agents_page"} {
		for _, r := range []Request{{All: true}, {All: true, ExecutionID: own.ExecutionID, Generation: own.Generation}} {
			var listed []string
			for _, a := range machineTestCall(t, h.s, h.home, operation, r)["agents"].([]map[string]any) {
				listed = append(listed, a["name"].(string))
			}
			slices.Sort(listed)
			if want := []string{"claude-" + memberHost + "-alpha", "claude-" + memberHost + "-u", "claude-office-alpha", "claude-office-beta"}; !slices.Equal(listed, want) {
				t.Errorf("%s of the whole hub: %v, want %v", operation, listed, want)
			}
		}
	}
}

// A delegate can hold claims in a repository that the parent's member lost.
func TestAMembersDelegateReleaseStaysWithinTheGrants(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	for _, project := range []string{"alpha", "beta"} {
		setDelegateClaimScope(t, h.s, h.repos[project], "worktree")
	}
	parent := h.open(t, "alpha")
	child := projectCheckout(memberHost, "alpha")
	child.SessionID = "child"
	delegate := sessionIn(machineTestCall(t, h.s, h.home, "sessions", child))
	invite := parent
	invite.DelegateExecutionID = delegate.ExecutionID
	invitation := machineTestCall(t, h.s, h.home, "delegate_invite", invite)
	accept := delegate
	accept.Token = invitation["invitation"].(string)
	machineTestCall(t, h.s, h.home, "delegate_accept", accept)
	linked, beta := projectGroup("alpha"), projectGroup("beta")
	linked.Paths, beta.Paths = []string{"a.go"}, []string{"b.go"}
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(delegate, "both", linked, beta))
	h.grant(t, "beta", "ro")
	release := invite
	release.Token = invitation["release_credential"].(string)
	machineTestCall(t, h.s, h.home, "delegate_release", release)
	for project, held := range map[string]int{"alpha": 0, "beta": 1} {
		if n := count(t, h.s, "SELECT COUNT(*) FROM Claim WHERE repository_id=? AND revoked_ms IS NULL", h.repos[project]); n != held {
			t.Errorf("%d claims left in %s, want %d", n, project, held)
		}
	}
}

// An operator's own computer reaches every repository and opens new ones, but stays one computer
// (ADR 051).
func TestAnOperatorsComputerReachesEveryRepository(t *testing.T) {
	h := newMemberHub(t)
	operator := personalToken(t, h.s, newSessionAccount(t, h.s, "operator", "operator"), "ht_operator", "h_fedcba9876543210")
	for _, project := range []string{"gamma", "delta"} {
		machineTestCall(t, h.s, operator, "sessions", projectCheckout("h_fedcba9876543210", project))
	}
	for _, r := range []Request{projectCheckout("office", "gamma"), projectCheckout(memberHost, "alpha")} {
		_, err := h.s.CallAuthorized(t.Context(), operator, "sessions", r)
		machineTestError(t, err, "unauthorized", "host_mismatch")
	}
	for _, operation := range strings.Fields("forget merge merge_outside contact unalias policy") {
		_, err := h.s.CallAuthorized(t.Context(), operator, operation, Request{RepositoryID: h.repos["gamma"]})
		machineTestError(t, err, "forbidden", "")
	}
}

func TestAPersonalTokenWorksOnlyWithItsAccountAndHost(t *testing.T) {
	h := newMemberHub(t)
	active := func() bool {
		return h.s.TokenActive(t.Context(), base64.RawURLEncoding.EncodeToString(h.home.CredentialDigest))
	}
	account := "UPDATE ConsoleAccount SET disabled=0,role='member' WHERE id='" + h.member.ID + "'"
	host := "UPDATE HostToken SET host_id='" + memberHost + "' WHERE name='ht_home'"
	for _, broken := range []string{
		strings.Replace(account, "disabled=0", "disabled=1", 1),
		"UPDATE HostToken SET host_id=NULL WHERE name='ht_home'",
	} {
		execAll(t, h.s, broken)
		_, err := h.s.CallAuthorized(t.Context(), h.home, "hooks_seen", Request{Host: memberHost})
		machineTestError(t, err, "unauthorized", "")
		if err.Error() != invalidMachineToken || active() {
			t.Errorf("after %s: %v, active %v", broken, err, active())
		}
		execAll(t, h.s, account, host)
		if !active() {
			t.Fatal("the restored token does not work")
		}
	}
}

// Each statement and each row that a member's call reads can fail. The failure is reported, and the
// call leaves nothing behind.
func TestAMembersCallsReportStorageFailures(t *testing.T) {
	type step struct {
		operation string
		request   func(h *memberHub, own Request) Request
	}
	named := func(change func(*Request)) func(*memberHub, Request) Request {
		return func(_ *memberHub, own Request) Request {
			change(&own)
			return own
		}
	}
	for _, c := range []step{
		{"sessions", func(*memberHub, Request) Request {
			r := projectCheckout(memberHost, "alpha")
			r.SessionID, r.Worktree, r.WorktreeID = "new", "/src/alpha-linked", "1:linked"
			return r
		}},
		{"sessions", func(*memberHub, Request) Request { return projectCheckout(memberHost, "alpha") }},
		{"check", func(*memberHub, Request) Request { return projectCheckout(memberHost, "alpha") }},
		{"bind", func(*memberHub, Request) Request {
			return Request{Client: "claude", Host: memberHost, SessionID: "alpha"}
		}},
		{"touch_files", func(_ *memberHub, own Request) Request {
			g := projectGroup("alpha")
			g.Paths = []string{"a.go"}
			return filesTouch(own, "touch", g)
		}},
		{"claim_batch", func(_ *memberHub, own Request) Request {
			g := projectGroup("alpha")
			g.Claims = []ClaimSpec{{Path: "a.go", Kind: "exact"}}
			return batchRequest(own, "batch", nil, g)
		}},
		{"claim_files", func(_ *memberHub, own Request) Request {
			g := projectGroup("alpha")
			g.Prefix = "sub"
			r := claimRequest(own, "claim", "sub/a.go", "exact")
			r.Checkout = &g
			return r
		}},
		{"messages", func(h *memberHub, own Request) Request {
			r := sendTo(own, "reply", "text", "claude-office-alpha", "human:alpha")
			r.ReplyTo = h.repos["message"]
			return r
		}},
		{"inbox", named(func(*Request) {})},
		{"history", named(func(*Request) {})},
		{"thread", func(h *memberHub, own Request) Request { own.Key = h.repos["message"]; return own }},
		{"read_message_body", func(h *memberHub, own Request) Request { own.Key = h.repos["message"]; return own }},
		{"events", named(func(r *Request) { r.Attention = true })},
		{"events", named(func(r *Request) { r.Stream = "another" })},
		{"monitor_cursor", named(func(*Request) {})},
		{"agents", named(func(r *Request) { r.All = true })},
	} {
		t.Run(c.operation, func(t *testing.T) {
			h := newMemberHub(t)
			own := h.open(t, "alpha")
			messages, _ := h.memberMail(t, own)
			h.repos["message"] = messages["alpha"]
			r := c.request(h, own)
			fault := installFaultDriver(t, h.s, h.file)
			before := databaseState(t, h.s)
			for at := 1; ; at++ {
				fault.at, fault.count, fault.trace = at, 0, nil
				_, err := h.s.CallAuthorized(t.Context(), h.home, c.operation, r)
				fault.at = 0
				if err == nil {
					if at < 5 {
						t.Fatalf("only %d steps failed", at-1)
					}
					return
				}
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("step %d (%s): %v", at, fault.trace[len(fault.trace)-1], err)
				}
				if databaseState(t, h.s) != before {
					t.Fatalf("step %d (%s) left something behind", at, fault.trace[len(fault.trace)-1])
				}
			}
		})
	}
}

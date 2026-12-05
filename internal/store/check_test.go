package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

func TestConflictMessagesGiveTheClaimsOwnExpiry(t *testing.T) {
	for _, tc := range []struct {
		name     string
		ttl      int64
		lapsesIn time.Duration
	}{
		{name: "claim expires first", ttl: 10, lapsesIn: 10 * time.Second},
		{name: "lease expires first", ttl: 900, lapsesIn: time.Minute},
		{name: "no fixed expiry", lapsesIn: time.Minute},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			holder, _ := session(t, s, 1)
			peer, _ := session(t, s, 2)
			holder.Source = "shim"
			call(t, s, "heartbeat", holder)

			const path = "shared.go"
			request := claimRequest(holder, "hold", path, "exact")
			request.TTLS = tc.ttl
			call(t, s, "claim", request)

			var claimExpiry any
			wantText := "The claim has no fixed expiry and may end if the holder stops renewing."
			if tc.ttl > 0 {
				expires := clock.Now().Add(time.Duration(tc.ttl) * time.Second).UTC().Format(time.RFC3339)
				claimExpiry = expires
				wantText = "The claim expires at " + expires + " and may end sooner if the holder stops renewing."
			}
			lapse := clock.Now().Add(tc.lapsesIn).UTC().Format(time.RFC3339)
			assertConflict := func(op string, out map[string]any) {
				t.Helper()
				message := out["message"].(string)
				if !strings.Contains(message, wantText) || (claimExpiry != lapse && strings.Contains(message, lapse)) {
					t.Errorf("%s message = %q, want %q with no lease deadline presented as expiry", op, message, wantText)
				}
				conflicts := out["conflicts"].([]map[string]any)
				if len(conflicts) != 1 {
					t.Fatalf("%s conflicts = %v, want one", op, conflicts)
				}
				if actual, ok := conflicts[0]["claim_expires_at"]; !ok || actual != claimExpiry || conflicts[0]["expires_at"] != lapse {
					t.Errorf("%s conflict = %v, want claim expiry %v and effective lapse %s", op, conflicts[0], claimExpiry, lapse)
				}
			}
			group := ClaimGroup{Worktree: "/repo/w2", Paths: []string{path}}
			for _, edit := range []struct {
				op string
				r  Request
			}{
				{op: "touch", r: touchRequest(peer, "edit", path)},
				{op: "touch_files", r: filesTouch(peer, "group-edit", group)},
			} {
				out := call(t, s, edit.op, edit.r)
				if out["action"] != "deny" {
					t.Fatalf("%s allowed a conflicting edit: %v", edit.op, out)
				}
				assertConflict(edit.op, out)
			}
			check := Request{Host: "host", Worktree: group.Worktree, RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: group.Paths}
			assertConflict("check", call(t, s, "check", check))

			peer.Kind = "before"
			peer.Status = map[string]string{}
			call(t, s, "reconcile", peer)
			peer.Kind = "after"
			peer.Status = map[string]string{path: " M"}
			assertConflict("reconcile", call(t, s, "reconcile", peer))

			clock.advance(tc.lapsesIn + time.Millisecond)
			if out := call(t, s, "check", check); out["message"] != "" {
				t.Fatalf("claim still blocked after its effective lapse: %v", out)
			}
		})
	}
}

func TestCheckOtherWorktreeAndExpiry(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, info := session(t, s, 1)
	call(t, s, "claim", claimRequest(holder, "claim", "src", "prefix"))
	r := Request{Host: "host", Worktree: "/repo/w2", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"src/file\nname"}}
	if out := call(t, s, "check", r); out["message"] == "" {
		t.Fatal("missing conflict", out)
	}
	r.Worktree = "/repo/w1"
	if out := call(t, s, "check", r); out["message"] != "" {
		t.Fatal("same worktree blocked", out)
	}
	r.Host = "other-host"
	if out := call(t, s, "check", r); out["message"] == "" {
		t.Fatal("other host not checked", out)
	}
	_ = info
	clock.tick += 900001
	if out := call(t, s, "check", r); out["message"] != "" {
		t.Fatal("expired claim blocked", out)
	}
}

func TestCheckLinkedWorktreesWithoutRemote(t *testing.T) {
	s, _, _ := testStore(t)
	r := Request{Client: "codex", Host: "host", Cwd: "/repo/first", Worktree: "/repo/first", CommonDir: "/repo/first/.git", SessionID: "first"}
	first := call(t, s, "sessions", r)
	claim := Request{ExecutionID: first["execution_id"].(string), Generation: first["generation"].(int64)}
	call(t, s, "claim", claimRequest(claim, "held", "file", "exact"))
	r.Worktree = "/repo/linked"
	r.Cwd = r.Worktree
	r.SessionID = "linked"
	second := call(t, s, "sessions", r)
	if first["repository_id"] != second["repository_id"] {
		t.Fatal("linked worktree split repository identity")
	}
	r.Paths = []string{"file"}
	if out := call(t, s, "check", r); out["message"] == "" {
		t.Fatal("local linked worktree missed claim", out)
	}
	// The same path on another host is no checkout the hub knows: the guard says so and allocates
	// nothing (ADR 032), instead of answering from the first host's claims.
	r.Host = "different-host"
	repositories := count(t, s, "SELECT COUNT(*) FROM Repository")
	expectError(t, s, "check", r, "not_found")
	if count(t, s, "SELECT COUNT(*) FROM Repository") != repositories {
		t.Fatal("the guard allocated a repository")
	}
}

func TestCheckOwnSessionInAnotherWorktreeExplainsRelease(t *testing.T) {
	s, _, _ := testStore(t)
	r := Request{Client: "codex", Host: "host", Cwd: "/repo/w1", Worktree: "/repo/w1", CommonDir: "/repo/w1/.git", SessionID: "holder", Source: "hook"}
	first := call(t, s, "sessions", r)
	holder := Request{ExecutionID: first["execution_id"].(string), Generation: first["generation"].(int64)}
	held := call(t, s, "claim", claimRequest(holder, "held", "src", "prefix"))
	// A hook in a second checkout keeps this active session's Execution and mailbox,
	// but the guard has only the committing checkout's identity.
	r.Cwd, r.Worktree = "/repo/w2", "/repo/w2"
	again := call(t, s, "sessions", r)
	if first["execution_id"] != again["execution_id"] || first["agent"].(map[string]any)["id"] != again["agent"].(map[string]any)["id"] {
		t.Fatalf("same session split across worktrees: %v and %v", first, again)
	}
	r.Paths = []string{"src/file.go"}
	// Supplied session and Execution fields do not prove who made a commit.
	r.ExecutionID, r.Execution, r.Generation = holder.ExecutionID, holder.ExecutionID, holder.Generation
	out := call(t, s, "check", r)
	message := out["message"].(string)
	for _, want := range []string{
		"worktree /repo/w1 on host",
		"The guard cannot identify the committing session.",
		fmt.Sprintf("If this is your session in another worktree, call the release tool with {\"fence\":%v} from that session, then retry the commit.", held["fence"]),
		"Otherwise message the holder with the send tool",
	} {
		if !strings.Contains(message, want) {
			t.Fatalf("refusal %q missing %q", message, want)
		}
	}
	conflicts := out["conflicts"].([]map[string]any)
	if len(conflicts) != 1 || conflicts[0]["fence"] != held["fence"] || conflicts[0]["claimed_path"] != "src" {
		t.Fatalf("wrong claim to release: %v", conflicts)
	}
	// A different session cannot release the named fence, and the guard still refuses it.
	r.SessionID = "peer"
	r.ExecutionID, r.Execution, r.Generation = "", "", 0
	peerInfo := call(t, s, "sessions", r)
	peer := Request{ExecutionID: peerInfo["execution_id"].(string), Generation: peerInfo["generation"].(int64), Fence: number(held["fence"])}
	expectError(t, s, "release", peer, "conflict")
	if got := call(t, s, "check", r)["message"]; got != message {
		t.Fatalf("another session changed the refusal: %v", got)
	}
	call(t, s, "claim", claimRequest(peer, "peer-claim", "peer.go", "exact"))
	holder.Fence = number(held["fence"])
	call(t, s, "release", holder)
	if out := call(t, s, "check", r); out["message"] != "" {
		t.Fatalf("holder's release did not permit retry: %v", out)
	}
	// Releasing that one fence preserves claims held by other sessions.
	r.Worktree, r.Paths = "/repo/w3", []string{"peer.go"}
	if out := call(t, s, "check", r); len(out["conflicts"].([]map[string]any)) != 1 {
		t.Fatalf("release removed another session's claim: %v", out)
	}
}

// A refusal says where the holder works: its branch, worktree and host, so the person refused
// knows which checkout to ask about. A worktree path is escaped onto one line, like the path.
func TestCheckNamesTheHoldersBranchAndWorktree(t *testing.T) {
	s, _, _ := testStore(t)
	holder := call(t, s, "sessions", Request{Client: "codex", Host: "home-wsl", Cwd: "/home/a/iris\nx", Worktree: "/home/a/iris\nx", Branch: "feat/claims", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "h", Source: "hook"})
	call(t, s, "claim", claimRequest(Request{ExecutionID: holder["execution_id"].(string), Generation: holder["generation"].(int64)}, "c", "src/app.ts", "exact"))
	out := call(t, s, "check", Request{Host: "pc", Worktree: `D:\projects\iris`, RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"src/app.ts"}})
	msg := out["message"].(string)
	if !strings.Contains(msg, `(branch feat/claims, worktree /home/a/iris\u000ax on home-wsl)`) {
		t.Fatalf("message %q", msg)
	}
	c := out["conflicts"].([]map[string]any)[0]
	if c["branch"] != "feat/claims" || c["worktree"] != "/home/a/iris\nx" || c["host"] != "home-wsl" {
		t.Fatalf("conflict %v", c)
	}
	// A detached HEAD has no branch to name.
	detached := call(t, s, "sessions", Request{Client: "codex", Host: "mac", Cwd: "/m/iris", Worktree: "/m/iris", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "d", Source: "hook"})
	call(t, s, "claim", claimRequest(Request{ExecutionID: detached["execution_id"].(string), Generation: detached["generation"].(int64)}, "d", "README", "exact"))
	out = call(t, s, "check", Request{Host: "pc", Worktree: `D:\projects\iris`, RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"README"}})
	if msg := out["message"].(string); !strings.Contains(msg, "(worktree /m/iris on mac)") {
		t.Fatalf("detached message %q", msg)
	}
}

// One session edits and commits in a checkout of another repository than the one it started
// in. Its automatic claims there record that checkout, so the guard lets the commit made where
// the claims were made and still refuses one from another worktree, naming the claims' own
// checkout and every fence to release. Its claims list shows them too (#570).
func TestTheGuardComparesTheCheckoutAClaimWasMadeIn(t *testing.T) {
	s, _, _ := testStore(t)
	const androidRemote, androidRoot = "https://github.com/example/android.git", "android-root"
	parent, parentRepo := register(t, s, "parent", "/src/snapper", superRemote, "snapper-root")
	android, androidRepo := register(t, s, "android", "/src/android", androidRemote, androidRoot)
	theirs := call(t, s, "claim", claimRequest(android, "theirs", "app/z.kt", "exact"))
	held := call(t, s, "claim", claimRequest(parent, "own", "docs", "prefix"))
	wt := ClaimGroup{Worktree: "/src/android-wt", CommonDir: "/src/android/.git/worktrees/android-wt", RemoteURL: androidRemote, RootCommit: androidRoot, Branch: "feat/app", Paths: []string{"app/a.kt", "app/b.kt"}}
	out := call(t, s, "touch_files", filesTouch(parent, "edit", wt))
	if got := grantedIn(out); out["action"] != "allow" || got["app/a.kt"] != androidRepo || got["app/b.kt"] != androidRepo {
		t.Fatalf("touch in the second checkout: %v", out)
	}
	commit := Request{Host: "host", Worktree: wt.Worktree, RemoteURL: androidRemote, RootCommit: androidRoot, Paths: wt.Paths}
	if out := call(t, s, "check", commit); out["message"] != "" || len(out["conflicts"].([]map[string]any)) != 0 {
		t.Fatalf("the commit where the claims were made was refused: %v", out)
	}
	// A path differing only in case is another checkout under repository, as the holder's
	// root was compared before: no case folding is added.
	commit.Worktree = "/src/Android-wt"
	if out := call(t, s, "check", commit); out["message"] == "" {
		t.Fatalf("a checkout differing in case passed as the claim's own: %v", out)
	}
	// From another worktree, with another session's claim staged too, the refusal names the
	// claims' own checkout and only the fences the named holder can release.
	commit.Worktree, commit.Paths = "/src/android-wt2", append(append([]string{}, wt.Paths...), "app/z.kt")
	out = call(t, s, "check", commit)
	conflicts := out["conflicts"].([]map[string]any)
	if len(conflicts) != 3 || conflicts[0]["worktree"] != wt.Worktree || conflicts[0]["branch"] != "feat/app" || conflicts[2]["fence"] != theirs["fence"] {
		t.Fatalf("another worktree's commit: %v", out)
	}
	message := out["message"].(string)
	want := fmt.Sprintf("(branch feat/app, worktree %s on host)", wt.Worktree)
	fences := fmt.Sprintf("once for each of its fences, {\"fence\":%v}, {\"fence\":%v}, then retry the commit.", conflicts[0]["fence"], conflicts[1]["fence"])
	if !strings.Contains(message, want) || !strings.Contains(message, fences) {
		t.Fatalf("refusal %q, want %q and %q", message, want, fences)
	}
	// A claim seen in several checkouts has no single one, so even the holder's root is refused.
	if _, err := s.db.Exec("UPDATE Claim SET worktree_path=? WHERE fence=?", ambiguousWorktree, conflicts[0]["fence"]); err != nil {
		t.Fatal(err)
	}
	root := Request{Host: "host", Worktree: "/src/android", RemoteURL: androidRemote, RootCommit: androidRoot, Paths: []string{"app/a.kt"}}
	if _, err := s.db.Exec("UPDATE Execution SET worktree='/src/android' WHERE id=?", parent.ExecutionID); err != nil {
		t.Fatal(err)
	}
	if out := call(t, s, "check", root); out["message"] == "" {
		t.Fatalf("an ambiguous claim let the holder's root commit: %v", out)
	}
	if _, err := s.db.Exec("UPDATE Execution SET worktree='/src/snapper' WHERE id=?", parent.ExecutionID); err != nil {
		t.Fatal(err)
	}
	listed := call(t, s, "claims", Request{ExecutionID: parent.ExecutionID, Generation: parent.Generation, RepositoryID: parentRepo})["claims"].([]map[string]any)
	if len(listed) != 3 || listed[0]["fence"] != held["fence"] || listed[0]["repository_id"] != nil {
		t.Fatalf("claims list: %v", listed)
	}
	// Only the session's own: the other session's app/z.kt in that repository is not listed. The
	// ambiguous row shows an unknown location.
	for i, c := range listed[1:] {
		if c["repository_id"] != androidRepo || c["path"] != wt.Paths[i] || c["origin"] != "auto" || c["worktree_path"] != map[int]string{0: "", 1: wt.Worktree}[i] {
			t.Fatalf("claim elsewhere: %v", c)
		}
	}
	// With filesystem identities on both sides, the keys decide: a commit with the claim's own
	// identity is the same checkout, and another identity at the same path is not.
	keyed := wt
	keyed.WorktreeID, keyed.Paths = "dev:android-wt", []string{"app/c.kt"}
	call(t, s, "touch_files", filesTouch(parent, "keyed", keyed))
	commit = Request{Host: "host", Worktree: wt.Worktree, WorktreeID: keyed.WorktreeID, RemoteURL: androidRemote, RootCommit: androidRoot, Paths: keyed.Paths}
	if out := call(t, s, "check", commit); out["message"] != "" {
		t.Fatalf("the commit with the claim's own identity was refused: %v", out)
	}
	commit.WorktreeID = "dev:recreated"
	if out := call(t, s, "check", commit); out["message"] == "" {
		t.Fatalf("another identity at the claim's path was let through: %v", out)
	}
	// Without the session, a repository's list is only that repository's claims.
	if bare := call(t, s, "claims", Request{RepositoryID: parentRepo})["claims"].([]map[string]any); len(bare) != 1 {
		t.Fatalf("unscoped list: %v", bare)
	}
}

// A refusal names at most maxNamedFences of the holder's fences and counts the rest; the
// conflicts still carry every one.
func TestTheGuardBoundsTheFencesItNames(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	paths := []string{}
	for i := range maxNamedFences + 2 {
		path := fmt.Sprintf("f%02d.go", i)
		call(t, s, "touch", touchRequest(holder, path, path))
		paths = append(paths, path)
	}
	out := call(t, s, "check", Request{Host: "host", Worktree: "/repo/w2", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: paths})
	message := out["message"].(string)
	if len(out["conflicts"].([]map[string]any)) != maxNamedFences+2 || !strings.Contains(message, ", and 2 more listed in the conflicts, then retry the commit.") || strings.Count(message, "{\"fence\":") != maxNamedFences {
		t.Fatalf("bounded refusal: %v", out)
	}
}

// A Windows claim stores its checkout as C:/... while the guard sends the native spelling. Both
// are compared in one spelling, so the claim's own checkout passes, but case is not folded: a
// path differing only in case is another checkout under repository (#570).
func TestTheGuardComparesAWindowsCheckoutInOneSpellingWithoutFoldingCase(t *testing.T) {
	s, _, _ := testStore(t)
	const remote, root = "https://github.com/example/win.git", "win-root"
	parent, _ := register(t, s, "parent", `D:\projects\snapper`, superRemote, "snapper-root")
	register(t, s, "win", `D:\projects\win`, remote, root)
	wt := ClaimGroup{Worktree: `d:\projects\win-wt\`, CommonDir: `D:\projects\win\.git\worktrees\win-wt`, RemoteURL: remote, RootCommit: root, Paths: []string{"app.go"}}
	if out := call(t, s, "touch_files", filesTouch(parent, "edit", wt)); out["action"] != "allow" {
		t.Fatalf("touch: %v", out)
	}
	commit := Request{Host: "host", Worktree: `D:\projects\win-wt`, RemoteURL: remote, RootCommit: root, Paths: []string{"app.go"}}
	if out := call(t, s, "check", commit); out["message"] != "" {
		t.Fatalf("the claim's own checkout in its native spelling was refused: %v", out)
	}
	commit.Worktree = `D:\projects\Win-wt`
	if out := call(t, s, "check", commit); out["message"] == "" {
		t.Fatalf("a checkout differing only in case passed: %v", out)
	}
}

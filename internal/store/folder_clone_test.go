package store

import (
	"slices"
	"strings"
	"testing"
)

// folderClone is what a hook says of a clone in folder whose origin is the folder source. It sends the
// address too, as it does for any remote.
func folderClone(host, session, folder, source, root string) Request {
	return Request{Client: "claude", Host: host, SessionID: session, Source: "hook", Cwd: folder, Worktree: folder, CommonDir: folder + "/.git",
		RemoteURL: source, OriginFolder: source, RootCommit: root}
}

// fromOlderClient is r from a client that doesn't know origin_folder.
func fromOlderClient(r Request, session string) Request {
	r.SessionID, r.OriginFolder = session, ""
	return r
}

// groupOf is r's checkout as a call from any session names it.
func groupOf(r Request, paths ...string) ClaimGroup {
	return ClaimGroup{Worktree: r.Worktree, WorktreeID: r.WorktreeID, CommonDir: r.CommonDir, RemoteURL: r.RemoteURL,
		OriginFolder: r.OriginFolder, RootCommit: r.RootCommit, Paths: paths}
}

// git clone /src/shop names that folder as origin. The clone is the same project, so its agents
// have to meet the others' claims (#986).
func TestACloneOfAFolderBelongsToItsRepository(t *testing.T) {
	for name, tc := range map[string]struct{ worktree, common, clone, source string }{
		"a checkout":                       {"/src/shop", "/src/shop/.git", "/tmp/clone", "/src/shop"},
		"a git directory":                  {"/src/shop", "/src/shop/.git", "/tmp/clone", "/src/shop/.git"},
		"a bare repository":                {"/src/shop-main", "/srv/shop.git", "/tmp/clone", "/srv/shop.git"},
		"a checkout known by its worktree": {"/src/shop-fix", "/src/shop/.git", "/tmp/clone", "/src/shop"},
		"the root of a disk":               {"/shop-fix", "/.git", "/tmp/clone", "/"},
		"a folder on Windows":              {`D:\src\shop`, `D:\src\shop\.git`, `C:\clone`, "D:/src/shop"},
		"the root of a drive":              {`D:\`, `C:\git\shop.git`, `C:\clone`, "D:/"},
		"a network share":                  {`C:\shop-fix`, `\\server\share\shop\.git`, `C:\clone`, "//server/share/shop"},
	} {
		for _, root := range []string{"", "root"} {
			t.Run(name+", root "+root, func(t *testing.T) {
				s, _, _ := testStore(t)
				original := call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: "original", Cwd: tc.worktree, Worktree: tc.worktree,
					CommonDir: tc.common, RemoteURL: rewriteRemote, RootCommit: "root"})
				call(t, s, "claim", claimRequest(sessionIn(original), "held", "held.go", "exact"))
				clone := folderClone("home", "clone", tc.clone, tc.source, root)
				linked := clone
				linked.SessionID, linked.Cwd, linked.Worktree = "linked", tc.clone+"-fix", tc.clone+"-fix"
				// The hub remembers the clone. So an older client finds it there, too, which doesn't name the folder.
				older := fromOlderClient(clone, "older")
				older.Worktree, older.CommonDir = strings.ReplaceAll(clone.Worktree, `\`, "/"), ""
				for _, r := range []Request{clone, older, linked, fromOlderClient(linked, "older, linked")} {
					got := call(t, s, "sessions", r)
					if got["repository_id"] != original["repository_id"] {
						t.Fatalf("%s: the clone got repository %v, want %v", r.SessionID, got["repository_id"], original["repository_id"])
					}
					expectError(t, s, "claim", claimRequest(sessionIn(got), "overlap", "held.go", "exact"), "conflict")
					r.Paths = []string{"held.go"}
					if conflicts := call(t, s, "check", r)["conflicts"].([]map[string]any); len(conflicts) != 1 {
						t.Errorf("%s: the guard in the clone found %v, want one conflict", r.SessionID, conflicts)
					}
				}
			})
		}
	}
}

// twoProjects registers the checkouts /src/shop and /src/other, whose root commits the hub doesn't know.
func twoProjects(t *testing.T, s *Store) (shop, other map[string]any) {
	t.Helper()
	open := func(name string) map[string]any {
		return call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: name, Cwd: "/src/" + name, Worktree: "/src/" + name,
			CommonDir: "/src/" + name + "/.git", RemoteURL: "https://example.com/team/" + name + ".git"})
	}
	return open("shop"), open("other")
}

// A clone is often made in a scratch folder, where another project's checkout can be next, and a new history
// can begin in it. So all that the folder's repository learns is this clone together with its origin.
func TestARepositoryRemembersACloneOnlyWithItsOrigin(t *testing.T) {
	for name, root := range map[string]string{"an unknown root": "", "a history of its own": "new"} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := testStore(t)
			own, another := twoProjects(t, s)
			shop, other := own["repository_id"].(string), another["repository_id"].(string)
			want := append(aliasesOf(t, s, shop), `clone:"home":"/tmp/scratch":"/src/shop"`)
			if root == "" {
				want = append(want, `checkout:"home":"/tmp/scratch":"/tmp/scratch/.git":"literal:/src/shop"`)
			}
			slices.Sort(want)
			unchanged := aliasesOf(t, s, other)

			clone := folderClone("home", "clone", "/tmp/scratch", "/src/shop", root)
			inside := call(t, s, "sessions", clone)
			for _, r := range []Request{clone, fromOlderClient(clone, "clone")} {
				call(t, s, "sessions", r)
				for by, session := range map[string]map[string]any{"by its session": inside, "from another project": another} {
					path := by + r.OriginFolder
					if granted := grantedIn(call(t, s, "touch_files", filesTouch(sessionIn(session), path, groupOf(r, path)))); granted[path] != shop {
						t.Errorf("an edit %s: %v, want it in %v", by, granted, shop)
					}
				}
				r.Paths = []string{"a.go"}
				call(t, s, "check", r)
			}
			if got := aliasesOf(t, s, shop); inside["repository_id"] != shop || !slices.Equal(got, want) {
				t.Fatalf("the clone is in %v, and %v has the aliases\n%q, want\n%q", inside["repository_id"], shop, got, want)
			}
			if got := aliasesOf(t, s, other); !slices.Equal(got, unchanged) || count(t, s, "SELECT COUNT(*) FROM Repository WHERE root_commit<>''") != 0 {
				t.Errorf("the other project has the aliases %q, want %q, or a root commit was learned", got, unchanged)
			}

			if next := call(t, s, "sessions", folderClone("home", "next", clone.Worktree, "/src/other", root)); next["repository_id"] != other {
				t.Errorf("a clone of the other project in the same place got repository %v, want %v", next["repository_id"], other)
			}
			if last := call(t, s, "sessions", folderClone("home", "plain", clone.Worktree, "", root))["repository_id"]; last == shop || last == other {
				t.Errorf("a new repository in the same place joined %v", last)
			}
			if back := call(t, s, "sessions", fromOlderClient(clone, "back"))["repository_id"]; back != shop {
				t.Errorf("the same clone, made again, got repository %v, want %v", back, shop)
			}
		})
	}
}

// A session can outlive the clone in which it started. Whatever is at that path by then teaches the
// session's repository nothing. Otherwise the next session and the next commit there would join it.
func TestASessionLearnsNothingFromWhatReplacedItsClone(t *testing.T) {
	at := func(address, folder string) Request {
		r := folderClone("home", "clone", "/tmp/scratch", address, "next")
		r.OriginFolder = folder
		return r
	}
	for name, next := range map[string]Request{
		"a clone of another folder":                     at("/src/unknown", "/src/unknown"),
		"a clone of another folder, by an older client": at("/src/unknown", ""),
		"a new repository":                              at("", ""),
		"a checkout with an address":                    at("https://example.com/team/next.git", ""),
	} {
		for operation, request := range map[string]func(session Request) Request{
			"sessions":    func(Request) Request { return next },
			"touch_files": func(session Request) Request { return filesTouch(session, "own", groupOf(next, "a.go")) },
		} {
			t.Run(name+", "+operation, func(t *testing.T) {
				s, _, _ := testStore(t)
				own, _ := twoProjects(t, s)
				shop := own["repository_id"].(string)
				inside := call(t, s, "sessions", folderClone("home", "clone", "/tmp/scratch", "/src/shop", ""))
				before := aliasesOf(t, s, shop)
				call(t, s, operation, request(sessionIn(inside)))
				if after := aliasesOf(t, s, shop); inside["repository_id"] != shop || !slices.Equal(after, before) {
					t.Errorf("%v learned\n%q, had\n%q", shop, after, before)
				}
				if n := count(t, s, "SELECT COUNT(*) FROM Repository WHERE root_commit<>''"); n != 0 {
					t.Error("the root commit was learned")
				}
				// The next session there is in another repository, which learns from it, as shop does from its own.
				home := Request{Client: "claude", Host: "home", SessionID: "shop", Source: "hook", Cwd: "/src/shop", Worktree: "/src/shop"}
				for root, live := range map[string]Request{"next": next, "shop": home} {
					live.SessionID, live.RootCommit = root, ""
					call(t, s, "sessions", live)
					live.RootCommit = root
					got := call(t, s, "sessions", live)["repository_id"]
					if (got == shop) != (root == "shop") || count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND root_commit=?", got, root) != 1 {
						t.Errorf("the live session %s is in %v beside %v, or didn't teach it its root commit", root, got, shop)
					}
				}
			})
		}
	}
}

// A clone can begin a history of its own, and come back. A client can't always read the root commit, so
// without one the checkout stays where the hub saw it last. A session that has been open since before says
// nothing about the next one.
func TestACloneIsWhereItsLastKnownHistoryIs(t *testing.T) {
	s, _, _ := testStore(t)
	shop := call(t, s, "sessions", rewriteRegistration("home", "original", "root"))["repository_id"]
	live := folderClone("home", "live", "/tmp/clone", "/src/iris", "")
	var left any
	for i, step := range []struct {
		root   string
		inShop bool
	}{{"root", true}, {"", true}, {"fresh", false}, {"", false}, {"root", true}, {"", true}} {
		for _, session := range []string{"newer", "older"} {
			if repo := call(t, s, "sessions", live)["repository_id"]; repo != shop {
				t.Fatalf("step %d: the live session is in %v, want %v", i, repo, shop)
			}
			r := folderClone("home", session, "/tmp/clone", "/src/iris", step.root)
			r.SessionID += string(rune('a' + i))
			if session == "older" {
				r.OriginFolder = ""
			}
			repo := call(t, s, "sessions", r)["repository_id"]
			if (repo == shop) != step.inShop {
				t.Fatalf("step %d, %s: repository %v, the folder's is %v", i, session, repo, shop)
			}
			if !step.inShop {
				if left != nil && repo != left {
					t.Fatalf("step %d, %s: one more repository for the clone, %v beside %v", i, session, repo, left)
				}
				left = repo
			}
		}
	}
}

// Another worktree of a clone can have another history. Each of the two stays where the hub saw it last.
func TestTheWorktreesOfACloneDontMoveEachOther(t *testing.T) {
	s, _, _ := testStore(t)
	shop := call(t, s, "sessions", rewriteRegistration("home", "original", "root"))["repository_id"]
	open := func(session, worktree, root string) any {
		r := folderClone("home", session, "/tmp/clone", "/src/iris", root)
		r.Cwd, r.Worktree = worktree, worktree
		return call(t, s, "sessions", r)["repository_id"]
	}
	if open("first", "/tmp/clone", "root") != shop {
		t.Fatal("the clone isn't in the folder's repository")
	}
	own := open("fresh", "/tmp/clone", "fresh")
	if own == shop || open("linked", "/tmp/clone-fix", "root") != shop {
		t.Fatal("two histories are in one repository, or one is in two")
	}
	if clone, linked := open("next", "/tmp/clone", ""), open("next linked", "/tmp/clone-fix", ""); clone != own || linked != shop {
		t.Errorf("the clone is in %v, want %v, and its worktree in %v, want %v", clone, own, linked, shop)
	}
}

// A clone that an older client opened first has a repository of its own, and the sessions after it stay
// there. So two sessions in one checkout always meet, once both are there (D11). A merge joins the two.
func TestACloneKeepsTheRepositoryFromAnOlderClient(t *testing.T) {
	s, _, _ := testStore(t)
	folder := call(t, s, "sessions", rewriteRegistration("home", "original", ""))["repository_id"].(string)
	clone := folderClone("home", "newer", "/tmp/clone", "/src/iris", "")
	own := call(t, s, "sessions", fromOlderClient(clone, "older"))["repository_id"].(string)
	clone.RootCommit = "root"
	if got := call(t, s, "sessions", clone)["repository_id"]; got != own || got == folder {
		t.Fatalf("the next session got repository %v, want %v beside %v", got, own, folder)
	}
	if count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND root_commit='root'", own) != 1 {
		t.Error("the clone's own repository didn't learn its root commit")
	}
	call(t, s, "merge", Request{FromRepository: own, IntoRepository: folder})
	for _, r := range []Request{clone, fromOlderClient(clone, "last")} {
		if got := call(t, s, "sessions", r)["repository_id"]; got != folder {
			t.Errorf("after the merge, %s got repository %v, want %v", r.SessionID, got, folder)
		}
	}
}

// A retry gets the first answer, also if it names the clone by another path. A clone of another project at
// the same path is another request.
func TestARetryKnowsACloneByItsOrigin(t *testing.T) {
	for operation, request := range map[string]func(session Request, clone ClaimGroup) Request{
		"touch_files": func(session Request, clone ClaimGroup) Request {
			clone.Paths = []string{"a.go"}
			return filesTouch(session, "once", clone)
		},
		"claim_files": func(session Request, clone ClaimGroup) Request {
			clone.Prefix = "scratch"
			r := claimRequest(session, "once", "scratch/a.go", "exact")
			r.Checkout = &clone
			return r
		},
		"claim_batch": func(session Request, clone ClaimGroup) Request {
			clone.Prefix, clone.Claims = "scratch", []ClaimSpec{{Kind: "exact", Path: "scratch/a.go"}}
			return batchRequest(session, "once", nil, clone)
		},
	} {
		t.Run(operation, func(t *testing.T) {
			s, _, _ := testStore(t)
			own, another := twoProjects(t, s)
			clone := folderClone("home", "", "/tmp/scratch", "/src/shop", "root")
			clone.WorktreeID = "1:scratch"
			call(t, s, operation, request(sessionIn(another), groupOf(clone)))
			held := count(t, s, "SELECT COUNT(*) FROM Claim WHERE repository_id=? AND execution_id=?", own["repository_id"], another["execution_id"])
			if held != 1 {
				t.Fatalf("%d claims in the folder's repository, want 1", held)
			}
			linked := clone
			linked.Worktree, linked.CommonDir = "/link/scratch", "/link/scratch/.git"
			call(t, s, operation, request(sessionIn(another), groupOf(linked)))
			call(t, s, operation, request(sessionIn(another), groupOf(fromOlderClient(linked, ""))))
			// The owner can remove what the hub remembers. The folder still says that it's the same clone.
			call(t, s, "unalias", Request{RepositoryID: own["repository_id"].(string), Aliases: []string{`clone:"home":"/tmp/scratch":"/src/shop"`}})
			call(t, s, operation, request(sessionIn(another), groupOf(linked)))
			if n := count(t, s, "SELECT COUNT(*) FROM Claim"); n != held {
				t.Errorf("%d claims after the retries, want %d", n, held)
			}
			replaced := folderClone("home", "", "/tmp/scratch", "/src/other", "root")
			replaced.WorktreeID = clone.WorktreeID
			expectError(t, s, operation, request(sessionIn(another), groupOf(replaced)), "key_reused")
		})
	}
}

// Only a folder that this host has registered, with a history that doesn't contradict, says which
// project a clone is.
func TestACloneOfAFolderNeverGuessesARepository(t *testing.T) {
	for name, tc := range map[string]struct {
		host, source, root string
		histories          []string
	}{
		"a folder of another host":     {"laptop", "/src/iris", "", []string{"root"}},
		"a folder that nobody opened":  {"home", "/src/other", "", []string{"root"}},
		"another history":              {"home", "/src/iris", "other", []string{"root"}},
		"a folder with two histories":  {"home", "/src/iris", "", []string{"one", "two"}},
		"neither of the two histories": {"home", "/src/iris", "three", []string{"one", "two"}},
		"a name with a backslash":      {"home", `/src\iris`, "", []string{"root"}},
	} {
		t.Run(name, func(t *testing.T) {
			staysOnItsOwn(t, tc.histories, folderClone(tc.host, "first", "/tmp/clone", tc.source, tc.root))
		})
	}
}

// The hub remembers a clone by its path on this host and the address of its origin. So a folder counts only
// together with such an address, and the clone only at this place.
func TestAFolderCountsOnlyWithTheAddressOfAnOrigin(t *testing.T) {
	clone := folderClone("home", "clone", "/tmp/clone", "/src/iris", "")
	clone.CommonDir = ""
	s, _, _ := testStore(t)
	folder := call(t, s, "sessions", rewriteRegistration("home", "original", "root"))["repository_id"].(string)
	if got := call(t, s, "sessions", clone)["repository_id"]; got != folder {
		t.Fatalf("the clone got repository %v, want %v", got, folder)
	}
	noAddress, realAddress := clone, clone
	noAddress.RemoteURL, noAddress.Worktree = "", "/tmp/none"
	realAddress.RemoteURL, realAddress.Worktree = "https://example.com/team/other.git", "/tmp/real"
	anotherHost, anotherPath := fromOlderClient(clone, ""), fromOlderClient(clone, "")
	anotherHost.Host, anotherPath.Worktree = "laptop", "/tmp/second"
	for name, r := range map[string]Request{"no address": noAddress, "a real address": realAddress, "another host": anotherHost, "another path": anotherPath} {
		r.SessionID = name
		if got := call(t, s, "sessions", r)["repository_id"]; got == folder {
			t.Errorf("%s: the checkout joined the folder's repository", name)
		}
	}
	// A real address says by itself where a checkout belongs, and the repository learns from it.
	realAddress.SessionID, realAddress.Worktree, realAddress.RemoteURL = "same", "/tmp/same", rewriteRemote
	if got := call(t, s, "sessions", realAddress)["repository_id"]; got != folder || !slices.Contains(aliasesOf(t, s, folder), "local:home:/tmp/same") {
		t.Errorf("a checkout with the folder's own address is in %v, want %v, which has the aliases %q", got, folder, aliasesOf(t, s, folder))
	}
}

// An older client sends the address alone. It can be a second remote's, and the hub can't tell on which
// system it is a folder.
func TestTheAddressOfAFolderAloneSaysNothing(t *testing.T) {
	for _, address := range []string{"/src/iris", "../../src/iris", "folder::/src/iris"} {
		t.Run(address, func(t *testing.T) {
			staysOnItsOwn(t, []string{"root"}, fromOlderClient(folderClone("home", "", "/tmp/clone", address, ""), "first"))
		})
	}
}

// staysOnItsOwn registers clone beside a checkout in /src/iris that had these histories.
func staysOnItsOwn(t *testing.T, histories []string, clone Request) {
	t.Helper()
	s, _, _ := testStore(t)
	known := map[any]bool{}
	for _, root := range histories {
		known[call(t, s, "sessions", rewriteRegistration("home", root, root))["repository_id"]] = true
	}
	first := call(t, s, "sessions", clone)
	if known[first["repository_id"]] {
		t.Fatalf("the clone joined %v", first["repository_id"])
	}
	// It keeps the repository that it got, so the next session doesn't make one more.
	clone.SessionID = "again"
	if again := call(t, s, "sessions", clone); again["repository_id"] != first["repository_id"] {
		t.Errorf("the next session got repository %v, want %v", again["repository_id"], first["repository_id"])
	}
}

// A member's computer can name any folder as its origin. It joins only a repository that the member may
// write to, and learns nothing about any other (ADR 051).
func TestAMembersCloneOfAFolderNeedsWriteAccess(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	h.open(t, "beta")
	clone := folderClone(memberHost, "clone", "/tmp/clone", "/src/beta", "")
	if got := machineTestCall(t, h.s, h.home, "sessions", clone); got["repository_id"] != h.repos["beta"] {
		t.Fatalf("the clone got repository %v, want %v", got["repository_id"], h.repos["beta"])
	}
	h.grant(t, "beta", "ro")
	h.refuses(t, "sessions", fromOlderClient(clone, "older"))
	elsewhere := folderClone(memberHost, "elsewhere", "/tmp/elsewhere", "/src/beta", "")
	h.refuses(t, "sessions", elsewhere)
	elsewhere.RemoteURL, elsewhere.OriginFolder = "/src/unknown", "/src/unknown"
	h.refuses(t, "sessions", elsewhere)
}

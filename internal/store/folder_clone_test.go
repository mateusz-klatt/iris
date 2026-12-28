package store

import "testing"

// folderClone is what a hook says of a clone in folder whose origin is the folder source. It sends the
// address too, as it does for any remote.
func folderClone(host, session, folder, source, root string) Request {
	return Request{Client: "claude", Host: host, SessionID: session, Cwd: folder, Worktree: folder, CommonDir: folder + "/.git",
		RemoteURL: source, OriginFolder: source, RootCommit: root}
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
				clone := call(t, s, "sessions", folderClone("home", "clone", tc.clone, tc.source, root))
				if clone["repository_id"] != original["repository_id"] {
					t.Fatalf("the clone got repository %v, want %v", clone["repository_id"], original["repository_id"])
				}
				expectError(t, s, "claim", claimRequest(sessionIn(clone), "overlap", "held.go", "exact"), "conflict")
				guard := folderClone("home", "", tc.clone, tc.source, root)
				guard.Paths = []string{"held.go"}
				if conflicts := call(t, s, "check", guard)["conflicts"].([]map[string]any); len(conflicts) != 1 {
					t.Errorf("the guard in the clone found %v, want one conflict", conflicts)
				}
			})
		}
	}
}

// A clone is often made in a scratch folder, where another project's checkout can be next, and a new history
// can begin in it. So the folder's repository learns nothing from it, whatever names the clone.
func TestACloneTeachesTheRepositoryOfItsFolderNothing(t *testing.T) {
	for name, root := range map[string]string{"an unknown root": "", "a history of its own": "new"} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := testStore(t)
			sessions := map[string]map[string]any{}
			for _, name := range []string{"shop", "other"} {
				sessions[name] = call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: name, Cwd: "/src/" + name, Worktree: "/src/" + name,
					CommonDir: "/src/" + name + "/.git", RemoteURL: "https://example.com/team/" + name + ".git"})
			}
			shop, other := sessions["shop"]["repository_id"], sessions["other"]["repository_id"]
			known := func() (out string) {
				t.Helper()
				if err := s.db.QueryRow(`SELECT (SELECT group_concat(alias||' '||repository_id,x'0a') FROM (SELECT * FROM RepositoryAlias ORDER BY 1,2))
					||(SELECT group_concat(id||' '||root_commit,x'0a') FROM (SELECT * FROM Repository ORDER BY id))`).Scan(&out); err != nil {
					t.Fatal(err)
				}
				return out
			}
			before := known()

			clone := folderClone("home", "clone", "/tmp/scratch", "/src/shop", root)
			inside := call(t, s, "sessions", clone)
			call(t, s, "sessions", clone)
			group := ClaimGroup{Worktree: clone.Worktree, CommonDir: clone.CommonDir, RemoteURL: clone.RemoteURL, OriginFolder: clone.OriginFolder, RootCommit: root}
			for path, by := range map[string]map[string]any{"by-its-session": inside, "from-another-project": sessions["other"]} {
				group.Paths = []string{path}
				if granted := grantedIn(call(t, s, "touch_files", filesTouch(sessionIn(by), path, group))); granted[path] != shop {
					t.Errorf("an edit %s: %v, want it in %v", path, granted, shop)
				}
			}
			guard := clone
			guard.Paths = []string{"a.go"}
			call(t, s, "check", guard)
			if after := known(); inside["repository_id"] != shop || after != before {
				t.Fatalf("the clone is in %v, want %v. The hub knew\n%s\nand knows\n%s", inside["repository_id"], shop, before, after)
			}

			if next := call(t, s, "sessions", folderClone("home", "next", clone.Worktree, "/src/other", root)); next["repository_id"] != other {
				t.Errorf("a clone of the other project in the same place got repository %v, want %v", next["repository_id"], other)
			}
			if last := call(t, s, "sessions", folderClone("home", "plain", clone.Worktree, "", root))["repository_id"]; last == shop || last == other {
				t.Errorf("a new repository in the same place joined %v", last)
			}
		})
	}
}

// A clone that an older client opened has a repository of its own, and the sessions after it stay there. So
// two sessions in one checkout always meet, once both are there (D11).
func TestACloneKeepsTheRepositoryFromAnOlderClient(t *testing.T) {
	s, _, _ := testStore(t)
	call(t, s, "sessions", rewriteRegistration("home", "original", ""))
	older := folderClone("home", "older", "/tmp/clone", "/src/iris", "")
	older.OriginFolder = ""
	before := call(t, s, "sessions", older)
	if after := call(t, s, "sessions", folderClone("home", "newer", "/tmp/clone", "/src/iris", "")); after["repository_id"] != before["repository_id"] {
		t.Fatalf("the next session got repository %v, want %v", after["repository_id"], before["repository_id"])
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

// An older client sends the address alone. It can be a second remote's, and the hub can't tell on which
// system it is a folder.
func TestTheAddressOfAFolderAloneSaysNothing(t *testing.T) {
	for _, address := range []string{"/src/iris", "../../src/iris", "folder::/src/iris"} {
		t.Run(address, func(t *testing.T) {
			clone := folderClone("home", "first", "/tmp/clone", address, "")
			clone.OriginFolder = ""
			staysOnItsOwn(t, []string{"root"}, clone)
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
	elsewhere := folderClone(memberHost, "elsewhere", "/tmp/elsewhere", "/src/beta", "")
	h.refuses(t, "sessions", elsewhere)
	elsewhere.RemoteURL, elsewhere.OriginFolder = "/src/unknown", "/src/unknown"
	h.refuses(t, "sessions", elsewhere)
}

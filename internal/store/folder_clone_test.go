package store

import "testing"

// folderClone is what a hook says of a clone in /tmp/clone whose remote is another folder.
func folderClone(host, session, remote, root string) Request {
	return Request{Client: "claude", Host: host, SessionID: session, Cwd: "/tmp/clone", Worktree: "/tmp/clone", CommonDir: "/tmp/clone/.git",
		RemoteURL: remote, RootCommit: root}
}

// git clone /src/shop names that folder as the remote. The clone is the same project, so its agents
// have to meet the others' claims (#986).
func TestACloneOfAFolderBelongsToItsRepository(t *testing.T) {
	for name, tc := range map[string]struct{ worktree, common, remote string }{
		"a checkout":                       {"/src/shop", "/src/shop/.git", "/src/shop"},
		"a slash at the end":               {"/src/shop", "/src/shop/.git", "/src/shop/"},
		"a git directory":                  {"/src/shop", "/src/shop/.git", "/src/shop/.git"},
		"a bare repository":                {"/src/shop-main", "/srv/shop.git", "/srv/shop.git"},
		"a checkout known by its worktree": {"/src/shop-fix", "/src/shop/.git", "/src/shop"},
		"a folder on Windows":              {"D:/src/shop", "D:/src/shop/.git", `D:\src\shop`},
		"a folder as git's config has it":  {"D:/src/shop", "D:/src/shop/.git", `D:\\src\\shop`},
		"the root of a drive":              {"D:/", "D:/.git", `D:\`},
		"a drive with .git as a file":      {"D:/", "C:/git/shop.git", `D:\`},
		"the root of a disk":               {"/", "/.git", "/"},
	} {
		for _, root := range []string{"", "root"} {
			t.Run(name+", root "+root, func(t *testing.T) {
				s, _, _ := testStore(t)
				original := call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: "original", Cwd: tc.worktree, Worktree: tc.worktree,
					CommonDir: tc.common, RemoteURL: rewriteRemote, RootCommit: "root"})
				call(t, s, "claim", claimRequest(sessionIn(original), "held", "held.go", "exact"))
				clone := call(t, s, "sessions", folderClone("home", "clone", tc.remote, root))
				if clone["repository_id"] != original["repository_id"] {
					t.Fatalf("the clone got repository %v, want %v", clone["repository_id"], original["repository_id"])
				}
				expectError(t, s, "claim", claimRequest(sessionIn(clone), "overlap", "held.go", "exact"), "conflict")
				guard := folderClone("home", "", tc.remote, root)
				guard.Paths = []string{"held.go"}
				if conflicts := call(t, s, "check", guard)["conflicts"].([]map[string]any); len(conflicts) != 1 {
					t.Errorf("the guard in the clone found %v, want one conflict", conflicts)
				}
			})
		}
	}
}

// The folder of a clone can be the remote of the next one.
func TestACloneOfACloneBelongsToTheSameRepository(t *testing.T) {
	s, _, _ := testStore(t)
	original := call(t, s, "sessions", rewriteRegistration("home", "original", "root"))
	call(t, s, "sessions", folderClone("home", "first", "/src/iris", ""))
	second := folderClone("home", "second", "/tmp/clone", "")
	second.Cwd, second.Worktree, second.CommonDir = "/tmp/second", "/tmp/second", "/tmp/second/.git"
	if got := call(t, s, "sessions", second); got["repository_id"] != original["repository_id"] {
		t.Fatalf("the second clone got repository %v, want %v", got["repository_id"], original["repository_id"])
	}
}

// On Windows /src/iris is a folder of the current drive. WSL on that computer can have the same host
// name and a checkout in its own /src/iris.
func TestAWindowsCloneDoesNotJoinAFolderOfWSL(t *testing.T) {
	s, _, _ := testStore(t)
	original := call(t, s, "sessions", rewriteRegistration("home", "original", "root"))
	clone := folderClone("home", "clone", "/src/iris", "")
	clone.Cwd, clone.Worktree, clone.CommonDir = "D:/clone", "D:/clone", "D:/clone/.git"
	if got := call(t, s, "sessions", clone); got["repository_id"] == original["repository_id"] {
		t.Fatal("a clone on Windows joined the repository in WSL")
	}
}

// Only a folder that this host has registered, with a history that doesn't contradict, says which
// project a clone is.
func TestAFolderRemoteNeverGuessesARepository(t *testing.T) {
	for name, tc := range map[string]struct {
		host, remote, root string
		histories          []string
	}{
		"a folder of another host":       {"laptop", "/src/iris", "", []string{"root"}},
		"a folder that nobody opened":    {"home", "/src/other", "", []string{"root"}},
		"a relative path":                {"home", "../../src/iris", "", []string{"root"}},
		"another history":                {"home", "/src/iris", "other", []string{"root"}},
		"a folder with two histories":    {"home", "/src/iris", "", []string{"one", "two"}},
		"neither of the two histories":   {"home", "/src/iris", "three", []string{"one", "two"}},
		"a path relative to a drive":     {"home", `D:src\iris`, "", []string{"root"}},
		"a share with the same names":    {"home", `\\src\iris`, "", []string{"root"}},
		"a path with a way back":         {"home", "/src/other/../iris", "", []string{"root"}},
		"a path that ends with one":      {"home", "/src/iris/sub/..", "", []string{"root"}},
		"a name with a backslash":        {"home", `/src\iris`, "", []string{"root"}},
		"a path from the current drive":  {"home", `\src\iris`, "", []string{"root"}},
		"a remote that isn't a location": {"home", "origin", "", []string{"root"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := testStore(t)
			known := map[any]bool{}
			for _, root := range tc.histories {
				known[call(t, s, "sessions", rewriteRegistration("home", root, root))["repository_id"]] = true
			}
			first := call(t, s, "sessions", folderClone(tc.host, "first", tc.remote, tc.root))
			if known[first["repository_id"]] {
				t.Fatalf("the clone joined %v", first["repository_id"])
			}
			// It keeps the repository that it got, so the next session doesn't make one more.
			if again := call(t, s, "sessions", folderClone(tc.host, "again", tc.remote, tc.root)); again["repository_id"] != first["repository_id"] {
				t.Errorf("the next session got repository %v, want %v", again["repository_id"], first["repository_id"])
			}
		})
	}
}

// A member's computer can name any path as a remote. It joins only a repository that the member may
// write to, and learns nothing about any other (ADR 051).
func TestAMembersCloneOfAFolderNeedsWriteAccess(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	h.open(t, "beta")
	clone := folderClone(memberHost, "clone", "/src/beta", "")
	if got := machineTestCall(t, h.s, h.home, "sessions", clone); got["repository_id"] != h.repos["beta"] {
		t.Fatalf("the clone got repository %v, want %v", got["repository_id"], h.repos["beta"])
	}
	h.grant(t, "beta", "ro")
	elsewhere := folderClone(memberHost, "elsewhere", "/src/beta", "")
	elsewhere.Cwd, elsewhere.Worktree, elsewhere.CommonDir = "/tmp/elsewhere", "/tmp/elsewhere", "/tmp/elsewhere/.git"
	h.refuses(t, "sessions", elsewhere)
	elsewhere.RemoteURL = "/src/unknown"
	h.refuses(t, "sessions", elsewhere)
}

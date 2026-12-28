package store

import "testing"

// folderClone is what a hook says of a clone in folder whose remote is another folder.
func folderClone(host, session, folder, remote, root string) Request {
	return Request{Client: "claude", Host: host, SessionID: session, Cwd: folder, Worktree: folder, CommonDir: folder + "/.git",
		RemoteURL: remote, RootCommit: root}
}

// git clone /src/shop names that folder as the remote. The clone is the same project, so its agents
// have to meet the others' claims (#986).
func TestACloneOfAFolderBelongsToItsRepository(t *testing.T) {
	for name, tc := range map[string]struct{ worktree, common, clone, remote string }{
		"a checkout":                       {"/src/shop", "/src/shop/.git", "/tmp/clone", "/src/shop"},
		"a slash at the end":               {"/src/shop", "/src/shop/.git", "/tmp/clone", "/src/shop/"},
		"a git directory":                  {"/src/shop", "/src/shop/.git", "/tmp/clone", "/src/shop/.git"},
		"a bare repository":                {"/src/shop-main", "/srv/shop.git", "/tmp/clone", "/srv/shop.git"},
		"a checkout known by its worktree": {"/src/shop-fix", "/src/shop/.git", "/tmp/clone", "/src/shop"},
		"the root of a disk":               {"/", "/.git", "/tmp/clone", "/"},
		"a folder on Windows":              {"D:/src/shop", "D:/src/shop/.git", "C:/clone", `D:\src\shop`},
		"a folder as git's config has it":  {"D:/src/shop", "D:/src/shop/.git", "C:/clone", `D:\\src\\shop`},
		"the root of a drive":              {"D:/", "D:/.git", "C:/clone", `D:\`},
		"a drive with .git as a file":      {"D:/", "C:/git/shop.git", "C:/clone", `D:\`},
	} {
		for _, root := range []string{"", "root"} {
			t.Run(name+", root "+root, func(t *testing.T) {
				s, _, _ := testStore(t)
				original := call(t, s, "sessions", Request{Client: "claude", Host: "home", SessionID: "original", Cwd: tc.worktree, Worktree: tc.worktree,
					CommonDir: tc.common, RemoteURL: rewriteRemote, RootCommit: "root"})
				call(t, s, "claim", claimRequest(sessionIn(original), "held", "held.go", "exact"))
				clone := call(t, s, "sessions", folderClone("home", "clone", tc.clone, tc.remote, root))
				if clone["repository_id"] != original["repository_id"] {
					t.Fatalf("the clone got repository %v, want %v", clone["repository_id"], original["repository_id"])
				}
				expectError(t, s, "claim", claimRequest(sessionIn(clone), "overlap", "held.go", "exact"), "conflict")
				guard := folderClone("home", "", tc.clone, tc.remote, root)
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
	call(t, s, "sessions", folderClone("home", "first", "/tmp/first", "/src/iris", ""))
	if got := call(t, s, "sessions", folderClone("home", "second", "/tmp/second", "/tmp/first", "")); got["repository_id"] != original["repository_id"] {
		t.Fatalf("the second clone got repository %v, want %v", got["repository_id"], original["repository_id"])
	}
}

// Windows and WSL on one computer can have the same host name, but a path isn't the same in both: on
// Windows /src/shop is on the current drive, and in WSL D:/src/shop is on the SSH host D.
func TestACloneJoinsNoFolderOfTheOtherSystem(t *testing.T) {
	for checkout, clone := range map[string]string{"/src/shop": "D:/clone", "D:/src/shop": "/tmp/clone"} {
		s, _, _ := testStore(t)
		original := call(t, s, "sessions", folderClone("home", "original", checkout, rewriteRemote, "root"))
		if got := call(t, s, "sessions", folderClone("home", "clone", clone, checkout, "")); got["repository_id"] == original["repository_id"] {
			t.Errorf("the clone in %s joined the repository of %s", clone, checkout)
		}
	}
}

// Only a folder that this host has registered, with a history that doesn't contradict, says which
// project a clone is.
func TestAFolderRemoteNeverGuessesARepository(t *testing.T) {
	for name, tc := range map[string]struct {
		host, folder, remote, root string
		histories                  []string
	}{
		"a folder of another host":       {"laptop", "/tmp/clone", "/src/iris", "", []string{"root"}},
		"a folder that nobody opened":    {"home", "/tmp/clone", "/src/other", "", []string{"root"}},
		"a relative path":                {"home", "/tmp/clone", "../../src/iris", "", []string{"root"}},
		"another history":                {"home", "/tmp/clone", "/src/iris", "other", []string{"root"}},
		"a folder with two histories":    {"home", "/tmp/clone", "/src/iris", "", []string{"one", "two"}},
		"neither of the two histories":   {"home", "/tmp/clone", "/src/iris", "three", []string{"one", "two"}},
		"a path with a way back":         {"home", "/tmp/clone", "/src/other/../iris", "", []string{"root"}},
		"a path that ends with one":      {"home", "/tmp/clone", "/src/iris/sub/..", "", []string{"root"}},
		"a name with a backslash":        {"home", "/tmp/clone", `/src\iris`, "", []string{"root"}},
		"a remote that isn't a location": {"home", "/tmp/clone", "origin", "", []string{"root"}},
		"a path relative to a drive":     {"home", "D:/clone", `D:src\iris`, "", []string{"root"}},
		"a path from the current drive":  {"home", "D:/clone", `\src\iris`, "", []string{"root"}},
		"a share with the same names":    {"home", "D:/clone", `\\src\iris`, "", []string{"root"}},
	} {
		t.Run(name, func(t *testing.T) {
			s, _, _ := testStore(t)
			known := map[any]bool{}
			for _, root := range tc.histories {
				known[call(t, s, "sessions", rewriteRegistration("home", root, root))["repository_id"]] = true
			}
			first := call(t, s, "sessions", folderClone(tc.host, "first", tc.folder, tc.remote, tc.root))
			if known[first["repository_id"]] {
				t.Fatalf("the clone joined %v", first["repository_id"])
			}
			// It keeps the repository that it got, so the next session doesn't make one more.
			if again := call(t, s, "sessions", folderClone(tc.host, "again", tc.folder, tc.remote, tc.root)); again["repository_id"] != first["repository_id"] {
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
	clone := folderClone(memberHost, "clone", "/tmp/clone", "/src/beta", "")
	if got := machineTestCall(t, h.s, h.home, "sessions", clone); got["repository_id"] != h.repos["beta"] {
		t.Fatalf("the clone got repository %v, want %v", got["repository_id"], h.repos["beta"])
	}
	h.grant(t, "beta", "ro")
	elsewhere := folderClone(memberHost, "elsewhere", "/tmp/elsewhere", "/src/beta", "")
	h.refuses(t, "sessions", elsewhere)
	elsewhere.RemoteURL = "/src/unknown"
	h.refuses(t, "sessions", elsewhere)
}

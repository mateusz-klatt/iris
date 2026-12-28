package store

import (
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

// folderClone is what a hook says of a clone in folder whose origin is another folder.
func folderClone(host, session, folder, remote, root string) Request {
	return Request{Client: "claude", Host: host, SessionID: session, Cwd: folder, Worktree: folder, CommonDir: folder + "/.git",
		RemoteURL: remote, RootCommit: root}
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
				clone := call(t, s, "sessions", folderClone("home", "clone", tc.clone, gitinfo.FolderRemote+tc.source, root))
				if clone["repository_id"] != original["repository_id"] {
					t.Fatalf("the clone got repository %v, want %v", clone["repository_id"], original["repository_id"])
				}
				expectError(t, s, "claim", claimRequest(sessionIn(clone), "overlap", "held.go", "exact"), "conflict")
				guard := folderClone("home", "", tc.clone, gitinfo.FolderRemote+tc.source, root)
				guard.Paths = []string{"held.go"}
				if conflicts := call(t, s, "check", guard)["conflicts"].([]map[string]any); len(conflicts) != 1 {
					t.Errorf("the guard in the clone found %v, want one conflict", conflicts)
				}
			})
		}
	}
}

// The folder of a clone can be the origin of the next one.
func TestACloneOfACloneBelongsToTheSameRepository(t *testing.T) {
	s, _, _ := testStore(t)
	original := call(t, s, "sessions", rewriteRegistration("home", "original", "root"))
	call(t, s, "sessions", folderClone("home", "first", "/tmp/first", gitinfo.FolderRemote+"/src/iris", ""))
	if got := call(t, s, "sessions", folderClone("home", "second", "/tmp/second", gitinfo.FolderRemote+"/tmp/first", "")); got["repository_id"] != original["repository_id"] {
		t.Fatalf("the second clone got repository %v, want %v", got["repository_id"], original["repository_id"])
	}
}

// A checkout with two histories in its past and none that it can tell keeps the repository that an older
// client's session got there. That client sent the folder without saying what it is.
func TestACloneKeepsTheRepositoryFromAnOlderClient(t *testing.T) {
	s, _, _ := testStore(t)
	for _, root := range []string{"one", "two"} {
		call(t, s, "sessions", rewriteRegistration("home", root, root))
	}
	before := call(t, s, "sessions", folderClone("home", "before", "/src/iris", "/src/shop", ""))
	if after := call(t, s, "sessions", folderClone("home", "after", "/src/iris", gitinfo.FolderRemote+"/src/shop", "")); after["repository_id"] != before["repository_id"] {
		t.Fatalf("the next session got repository %v, want %v", after["repository_id"], before["repository_id"])
	}
}

// Only a folder that this host has registered, with a history that doesn't contradict, says which
// project a clone is.
func TestAFolderRemoteNeverGuessesARepository(t *testing.T) {
	for name, tc := range map[string]struct {
		host, folder, remote, root string
		histories                  []string
	}{
		"a folder of another host":       {"laptop", "/tmp/clone", gitinfo.FolderRemote + "/src/iris", "", []string{"root"}},
		"a folder that nobody opened":    {"home", "/tmp/clone", gitinfo.FolderRemote + "/src/other", "", []string{"root"}},
		"another history":                {"home", "/tmp/clone", gitinfo.FolderRemote + "/src/iris", "other", []string{"root"}},
		"a folder with two histories":    {"home", "/tmp/clone", gitinfo.FolderRemote + "/src/iris", "", []string{"one", "two"}},
		"neither of the two histories":   {"home", "/tmp/clone", gitinfo.FolderRemote + "/src/iris", "three", []string{"one", "two"}},
		"a name with a backslash":        {"home", "/tmp/clone", gitinfo.FolderRemote + `/src\iris`, "", []string{"root"}},
		"a path that nobody explained":   {"home", "/tmp/clone", "/src/iris", "", []string{"root"}},
		"a path relative to the clone":   {"home", "/tmp/clone", "../../src/iris", "", []string{"root"}},
		"a remote that isn't a location": {"home", "/tmp/clone", "origin", "", []string{"root"}},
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

// A member's computer can name any folder as its origin. It joins only a repository that the member may
// write to, and learns nothing about any other (ADR 051).
func TestAMembersCloneOfAFolderNeedsWriteAccess(t *testing.T) {
	h := newMemberHub(t)
	h.grant(t, "beta", "rw")
	h.open(t, "beta")
	clone := folderClone(memberHost, "clone", "/tmp/clone", gitinfo.FolderRemote+"/src/beta", "")
	if got := machineTestCall(t, h.s, h.home, "sessions", clone); got["repository_id"] != h.repos["beta"] {
		t.Fatalf("the clone got repository %v, want %v", got["repository_id"], h.repos["beta"])
	}
	h.grant(t, "beta", "ro")
	elsewhere := folderClone(memberHost, "elsewhere", "/tmp/elsewhere", gitinfo.FolderRemote+"/src/beta", "")
	h.refuses(t, "sessions", elsewhere)
	elsewhere.RemoteURL = gitinfo.FolderRemote + "/src/unknown"
	h.refuses(t, "sessions", elsewhere)
}

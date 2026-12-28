package mcpserver

import (
	"encoding/json"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/binding"
)

// superproject is a checkout with a checked-out submodule at frontend.
func superproject(t *testing.T) string {
	t.Helper()
	root := t.TempDir()
	modules := filepath.Join(root, ".git", "modules", "frontend")
	for _, dir := range []string{filepath.Join(root, ".git", "refs", "heads"), filepath.Join(modules, "refs", "heads"), filepath.Join(root, "frontend", "src")} {
		if err := os.MkdirAll(dir, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for path, body := range map[string]string{
		filepath.Join(root, ".git", "HEAD"):                  "ref: refs/heads/main\n",
		filepath.Join(root, ".git", "refs", "heads", "main"): "aaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaaa\n",
		filepath.Join(modules, "HEAD"):                       "ref: refs/heads/feature\n",
		filepath.Join(modules, "refs", "heads", "feature"):   "bbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbbb\n",
		filepath.Join(modules, "config"):                     "[remote \"origin\"]\n\turl = https://example.com/frontend.git\n",
		filepath.Join(root, "frontend", ".git"):              "gitdir: ../.git/modules/frontend\n",
		filepath.Join(root, "frontend", "src", "x.ts"):       "x\n",
	} {
		if err := os.WriteFile(path, []byte(body), 0o644); err != nil {
			t.Fatal(err)
		}
	}
	return root
}

// An explicit claim's path below a checked-out submodule is placed in the submodule, which is sent
// with its place in the session's worktree. Aliases of such a path are placed alike. The
// submodule's directory itself, a path of the session's own checkout, a path that leaves the
// worktree, and any path a hub or binding cannot place stay with the session's repository.
func TestAnExplicitClaimIsPlacedInTheCheckoutThatHoldsIt(t *testing.T) {
	root := superproject(t)
	capable := binding.Bound{Worktree: root, Capabilities: binding.Capabilities("shell_scope\nfile_claims")}
	for _, path := range []string{"frontend/src/x.ts", "./frontend/src/x.ts", "frontend//src/x.ts", "frontend/src/"} {
		checkout, ok, err := fileClaim(capable, path)
		if err != nil || !ok || checkout["prefix"] != "frontend" || checkout["branch"] != "feature" || checkout["worktree"] != filepath.Join(root, "frontend") || checkout["remote_url"] != "https://example.com/frontend.git" || checkout["common_dir"] != filepath.Join(root, ".git", "modules", "frontend") {
			t.Fatalf("%q: %v %v %v", path, checkout, ok, err)
		}
	}
	for _, c := range []struct {
		b    binding.Bound
		path string
	}{
		{capable, "frontend"},
		{capable, "docs/a.md"},
		{capable, ""},
		{capable, "."},
		{capable, "frontend/.."},
		{capable, "../other/src/x.ts"},
		{capable, "/" + root + "/frontend/src/x.ts"},
		{capable, "frontend\\src\\x.ts"},
		{capable, "C:/frontend/src/x.ts"},
		{binding.Bound{Worktree: root, Capabilities: binding.Capabilities("shell_scope")}, "frontend/src/x.ts"},
		{binding.Bound{Capabilities: capable.Capabilities}, "frontend/src/x.ts"},
	} {
		if checkout, ok, err := fileClaim(c.b, c.path); ok || err != nil {
			t.Errorf("%q with %+v was placed in %v, %v", c.path, c.b, checkout, err)
		}
	}
	// A worktree that is not here is said to be so, rather than claimed in the wrong repository.
	gone := binding.Bound{Worktree: filepath.Join(root, "gone"), Capabilities: capable.Capabilities}
	if _, ok, err := fileClaim(gone, "frontend/src/x.ts"); ok || err == nil || !strings.Contains(err.Error(), "is not a directory on this host") {
		t.Fatalf("an absent worktree: %v %v", ok, err)
	}

	// If gitinfo.Relative refuses the placed checkout relative to the bound worktree
	// (for example, a relative bound worktree on disk), fileClaim must return an error
	// naming the claim path rather than silently returning an empty prefix.
	t.Chdir(filepath.Dir(root))
	relBound := binding.Bound{Worktree: filepath.Base(root), Capabilities: capable.Capabilities}
	const claimPath = "frontend/src/x.ts"
	if checkout, ok, err := fileClaim(relBound, claimPath); ok || err == nil || !strings.Contains(err.Error(), claimPath) {
		t.Fatalf("unplaceable checkout: checkout=%v ok=%v err=%v, want error naming %q", checkout, ok, err, claimPath)
	}
}

// A nested checkout that was cloned from a folder is sent with that folder, so its claims are the folder's
// project's (#986).
func TestAClaimInANestedCloneNamesItsFolder(t *testing.T) {
	root, source := superproject(t), t.TempDir()
	config := "[remote \"origin\"]\n\turl = " + strings.ReplaceAll(source, `\`, `\\`) + "\n"
	if err := os.WriteFile(filepath.Join(root, ".git", "modules", "frontend", "config"), []byte(config), 0o644); err != nil {
		t.Fatal(err)
	}
	b := binding.Bound{Worktree: root, Capabilities: binding.Capabilities("file_claims")}
	want := filepath.ToSlash(source)
	if checkout, _, err := fileClaim(b, "frontend/a.ts"); err != nil || checkout["origin_folder"] != want {
		t.Errorf("one path: %v, %v", checkout, err)
	}
	_, groups, err := fileClaimBatch(b, []ClaimItem{{Kind: "exact", Path: "frontend/a.ts"}, {Kind: "exact", Path: "frontend/b.ts"}, {Kind: "exact", Path: "a.md"}})
	if err != nil || len(groups) != 1 || groups[0]["origin_folder"] != want || len(groups[0]["claims"].([]ClaimItem)) != 2 {
		t.Errorf("several paths: %v, %v", groups, err)
	}
}

// The claim tool sends a submodule's path to the grouped route with its checkout, and the rest to
// the plain route as before.
func TestTheClaimToolSendsASubmodulePathWithItsCheckout(t *testing.T) {
	root := superproject(t)
	worktree, _ := json.Marshal(root)
	f := &fakeHub{reply: `{"fence":1,"token":"t","expires_at":null}`, bind: fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"capabilities":["shell_scope","file_claims"]}`, worktree)}
	session := connect(t, f)
	if out, failed := use(t, session, "claim", map[string]any{"kind": "prefix", "path": "frontend/src", "key": "k"}); failed {
		t.Fatal(out)
	}
	got := f.last(t)
	checkout, _ := got.body["checkout"].(map[string]any)
	if got.path != "/v1/claims/files" || got.body["path"] != "frontend/src" || checkout["prefix"] != "frontend" || checkout["branch"] != "feature" || checkout["worktree"] != filepath.Join(root, "frontend") {
		t.Fatalf("%s %v", got.path, got.body)
	}
	if out, failed := use(t, session, "claim", map[string]any{"kind": "exact", "path": "README.md", "key": "k2"}); failed {
		t.Fatal(out)
	}
	if got := f.last(t); got.path != "/v1/claims" || got.body["checkout"] != nil || got.body["path"] != "README.md" {
		t.Fatalf("%s %v", got.path, got.body)
	}
}

// An absent worktree fails the claim tool with the reason, and nothing reaches the hub.
func TestTheClaimToolRefusesToPlaceFromAnAbsentWorktree(t *testing.T) {
	gone, _ := json.Marshal(filepath.Join(t.TempDir(), "gone"))
	f := &fakeHub{reply: `{}`, bind: fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"capabilities":["file_claims"]}`, gone)}
	out, failed := use(t, connect(t, f), "claim", map[string]any{"kind": "exact", "path": "frontend/src/x.ts", "key": "k"})
	if !failed || !strings.Contains(fmt.Sprint(out), "is not a directory on this host") || len(f.calls) != 0 {
		t.Fatalf("%v %v, calls %v", out, failed, f.calls)
	}
}

// A session outside git takes no claim: the tool says so before it reads the filesystem, and
// nothing reaches the hub (ADR 034).
func TestTheClaimToolRefusesASessionOutsideGit(t *testing.T) {
	f := &fakeHub{reply: `{}`, bind: `{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":"/nowhere/at/all","capabilities":["file_claims"],"outside_git":true}`}
	out, failed := use(t, connect(t, f), "claim", map[string]any{"kind": "exact", "path": "frontend/src/x.ts", "key": "k"})
	if !failed || !strings.Contains(fmt.Sprint(out), "outside any git checkout") || strings.Contains(fmt.Sprint(out), "not a directory") || len(f.calls) != 0 {
		t.Fatalf("%v %v, calls %v", out, failed, f.calls)
	}
}

func TestTheClaimToolRefusesInvalidPathsLocallyNamingThePath(t *testing.T) {
	root := superproject(t)
	worktree, _ := json.Marshal(root)
	bind := fmt.Sprintf(`{"execution_id":"ex","generation":3,"repository_id":"rp","worktree":%s,"capabilities":["shell_scope","file_claims","batch_claims"]}`, worktree)
	for _, tc := range []struct {
		name string
		args map[string]any
		want string
	}{
		{"single backslash", map[string]any{"kind": "exact", "path": `a\b.go`, "key": "k1"}, `a\b.go`},
		{"single drive-like colon", map[string]any{"kind": "exact", "path": "c:/x.txt", "key": "k2"}, "c:/x.txt"},
		{"batch with odd sibling", map[string]any{
			"claims": []map[string]any{
				{"kind": "exact", "path": "ok.go"},
				{"kind": "exact", "path": `a\b.go`},
			},
			"key": "k3",
		}, `a\b.go`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := &fakeHub{reply: `{}`, bind: bind}
			out, failed := use(t, connect(t, f), "claim", tc.args)
			errObj, _ := out["error"].(map[string]any)
			msg, _ := errObj["message"].(string)
			if !failed || errObj["code"] != "bad_request" || !strings.Contains(msg, fmt.Sprintf("%q", tc.want)) || len(f.calls) != 0 {
				t.Fatalf("got out=%v failed=%v calls=%v; want local bad_request naming %q with 0 hub calls", out, failed, f.calls, tc.want)
			}
		})
	}
}

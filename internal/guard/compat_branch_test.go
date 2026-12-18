//go:build compat

package guard

import (
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/compattest"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestCompatBranchAwareGuardKeepsTheV100RefusalInBothDirections(t *testing.T) {
	current := compattest.BuildCurrent(t)
	v100 := compattest.BuildHistorical(t, compattest.RepoRoot(t), compattest.HistoricalRefs["v1.0.0"])
	dir := realPath(t, t.TempDir())
	t.Setenv("HOME", t.TempDir())
	t.Setenv("USERPROFILE", os.Getenv("HOME"))
	git(t, dir, "init", "-b", "topic")
	git(t, dir, "remote", "add", "origin", "https://example.com/guard-compat.git")
	git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "initial")
	const path = "held.txt"
	seed(t, filepath.Join(dir, path), "staged change\n")
	git(t, dir, "add", path)
	repo, err := gitinfo.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	for _, server := range []struct{ name, bin string }{{"v1.0.0 hub", v100}, {"current hub", current}} {
		t.Run(server.name, func(t *testing.T) {
			live := compattest.StartHubAt(t, server.bin, t.TempDir())
			client := live.Client()
			holder, err := client.RegisterSession(t.Context(), hubclient.SessionRequest{
				Client: "codex", Host: "holder-host", SessionID: "holder", Source: "hook", CWD: "/holder/checkout",
				Worktree: "/holder/checkout", WorktreeID: "holder-checkout", CommonDir: "/holder/checkout/.git",
				RemoteURL: repo.RemoteURL, RootCommit: repo.RootCommit, Branch: "main",
			})
			if err != nil {
				t.Fatal(err)
			}
			if out, err := client.TouchFiles(t.Context(), hubclient.TouchFilesRequest{
				ExecutionID: holder.ExecutionID, Generation: holder.Generation, ToolCallID: "hold",
				Groups: []hubclient.ClaimGroup{{
					Worktree: "/holder/checkout", WorktreeID: "holder-checkout", CommonDir: "/holder/checkout/.git",
					RemoteURL: repo.RemoteURL, RootCommit: repo.RootCommit, Branch: "main", Paths: []string{path},
				}},
			}); err != nil || out.Action != "allow" {
				t.Fatalf("could not take automatic claim: %+v %v", out, err)
			}
			env := append(compattest.ScrubEnv(os.Environ()), "IRIS_HUB_URL="+live.URL, "IRIS_TOKEN_FILE="+live.TokenFile)
			run := func(name string, args ...string) (string, error) {
				t.Helper()
				cmd := exec.CommandContext(t.Context(), name, args...)
				cmd.Dir, cmd.Env = dir, env
				output, err := cmd.CombinedOutput()
				return string(output), err
			}
			refuses := func(name, bin string) {
				t.Helper()
				output, err := run(bin, "guard", "check")
				var exit *exec.ExitError
				if !errors.As(err, &exit) || exit.ExitCode() != 1 ||
					!strings.Contains(output, path+" is held by "+holder.Agent.Name) || strings.Contains(output, "This commit is allowed") {
					t.Fatalf("%s did not give the v1.0.0 refusal: %v\n%s", name, err, output)
				}
			}
			refuses("v1.0.0 guard", v100)
			if server.bin == v100 {
				refuses("current guard", current)
				return
			}
			if err := Install(t.Context(), dir, recorded(current)); err != nil {
				t.Fatalf("install current guard: %v", err)
			}
			output, err := run("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "commit from topic")
			if err != nil || !strings.Contains(output, path+" is also auto-claimed by "+holder.Agent.Name) ||
				!strings.Contains(output, "on branch main. This commit is allowed. These edits can still conflict at rebase or merge.") {
				t.Fatalf("the installed current guard did not allow the commit with a warning: %v\n%s", err, output)
			}
		})
	}
}

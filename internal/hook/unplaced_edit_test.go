package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// runSingleEdit sends one Claude edit of file from cwd through the hook and returns the token path
// whose log files the hook wrote. The hook must allow the edit, and tell the model about exactly the
// paths in unclaimed.
func runSingleEdit(t *testing.T, hub Hub, find func(string) (gitinfo.Repo, error), cwd, file string, unclaimed ...string) string {
	t.Helper()
	getenv := failureEnv(t)
	body, err := json.Marshal(map[string]any{
		"session_id": "s-single", "cwd": cwd, "tool_name": "Write", "tool_use_id": "call-single",
		"tool_input": map[string]string{"file_path": file},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := Runner{
		ClientName: "claude", EventName: "PreToolUse", Stdin: bytes.NewReader(body), Getenv: getenv,
		Hub: hub, Find: find, Host: func() string { return "testhost" },
		Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		after:    never, logAfter: never, lockClock: stands,
	}.Run()
	if len(unclaimed) == 0 {
		assertAllow(t, ClientClaude, out)
	} else {
		assertAllowNaming(t, out, unclaimed...)
	}
	return getenv("IRIS_TOKEN_FILE")
}

func assertOnlyObservation(t *testing.T, token, want string, wantFailures int) {
	t.Helper()
	if obs, err := ReadRecentObservations(token, 10); err != nil || len(obs) != 1 || obs[0].Error != want {
		t.Errorf("observations = %+v, %v; want only %q", obs, err, want)
	}
	if fails, err := ReadRecentFailures(token, 10); err != nil || len(fails) != wantFailures {
		t.Errorf("failures = %+v, %v; want %d", fails, err, wantFailures)
	}
}

// The path lies in the session's checkout until its own checkout, read as another place, refuses it.
func TestAnEditThatItsOwnCheckoutRefusesIsObservedAndNotSent(t *testing.T) {
	type refusal struct {
		name, worktree, want string
		failures             int
		unclaimed            []string
	}
	cases := []refusal{{"outside it", gitRepo(t), EscapedEditPath, 0, nil}}
	if runtime.GOOS == "windows" {
		cases = append(cases, refusal{"a root Iris cannot read", `\\?\Volume{1}\sub`, UnusableEditPath, 1, []string{"sub/x.go"}})
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			root := gitRepo(t)
			sub := filepath.Join(root, "sub")
			if err := os.MkdirAll(filepath.Join(sub, ".git"), 0o755); err != nil {
				t.Fatal(err)
			}
			find := func(dir string) (gitinfo.Repo, error) {
				if strings.EqualFold(filepath.Clean(dir), sub) {
					return gitinfo.Repo{Worktree: tc.worktree, GitDir: tc.worktree}, nil
				}
				return gitinfo.Find(dir)
			}
			var files []hubclient.TouchFilesRequest
			token := runSingleEdit(t, allowFileHub{files: &files}, find, root, "sub/x.go", tc.unclaimed...)
			if len(files) != 0 {
				t.Errorf("touches = %+v; want none", files)
			}
			assertOnlyObservation(t, token, tc.want, tc.failures)
		})
	}
}

// registeringHub keeps the checkout a session registers with.
type registeringHub struct {
	allowFileHub
	registered *hubclient.SessionRequest
}

func (h registeringHub) RegisterSession(ctx context.Context, req hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	*h.registered = req
	return h.allowFileHub.RegisterSession(ctx, req)
}

func TestASessionBelowATrailingSpaceRegistersAndClaimsInThatCheckout(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("only Win32 strips a trailing space")
	}
	outer := gitRepo(t)
	plain := filepath.Join(outer, "child")
	spaced := `\\?\` + plain + " "
	t.Cleanup(func() {
		if err := os.RemoveAll(spaced); err != nil {
			t.Error(err)
		}
	})
	for dir, branch := range map[string]string{plain: "plain", spaced: "spaced"} {
		if err := os.MkdirAll(dir+`\.git`, 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(dir+`\.git\HEAD`, []byte("ref: refs/heads/"+branch+"\n"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(spaced+`\sub`, 0o755); err != nil {
		t.Fatal(err)
	}
	want, err := gitinfo.Find(spaced)
	if err != nil {
		t.Fatal(err)
	}
	var files []hubclient.TouchFilesRequest
	var registered hubclient.SessionRequest
	runSingleEdit(t, registeringHub{allowFileHub{files: &files}, &registered}, nil, plain+` \sub`, "x.go")
	if want.WorktreeID == "" || registered.WorktreeID != want.WorktreeID {
		t.Errorf("registered worktree ID = %q, want %q", registered.WorktreeID, want.WorktreeID)
	}
	if len(files) != 1 || len(files[0].Groups) != 1 {
		t.Fatalf("touches = %+v; want one group", files)
	}
	if g := files[0].Groups[0]; g.Branch != "spaced" || g.WorktreeID != want.WorktreeID || !slices.Equal(g.Paths, []string{"sub/x.go"}) {
		t.Errorf("group = %+v; want sub/x.go in worktree %q on branch spaced", g, want.WorktreeID)
	}
}

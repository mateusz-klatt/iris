//go:build !windows

package hook

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestUnixOptionalEvidenceWriteFailures(t *testing.T) {
	t.Run("optional evidence write failure during PreTool edit emits SessionEvidenceWriteFailed without blocking Touch or grading silent", func(t *testing.T) {
		parent := t.TempDir()
		root := filepath.Join(parent, "main")
		sibling := filepath.Join(parent, "sib")
		for _, dir := range []string{root, sibling} {
			if err := os.MkdirAll(filepath.Join(dir, ".git"), 0o700); err != nil {
				t.Fatal(err)
			}
		}
		getenv := failureEnv(t)
		// The evidence clock does not move, so the admission hold cannot run out
		// during the optional proof writes. The only fault is the read-only directory.
		m := pinnedSessions(getenv)
		if err := os.MkdirAll(m.dir, 0o700); err != nil {
			t.Fatal(err)
		}
		defer func() { _ = os.Chmod(m.dir, 0o700) }()

		h := &m2cHub{
			filesFunc: func(context.Context, hubclient.TouchFilesRequest) (hubclient.TouchResponse, error) {
				if err := os.Chmod(m.dir, 0o700); err != nil {
					t.Fatal(err)
				}
				return hubclient.TouchResponse{Action: "allow"}, nil
			},
		}
		out := Runner{
			ClientName: "claude", EventName: "PreToolUse",
			Stdin: strings.NewReader(fmt.Sprintf(`{"session_id":"s1","cwd":%q,"hook_event_name":"PreToolUse","tool_name":"move_file","tool_input":{"rename_from":%q,"rename_to":%q}}`, root, filepath.Join(root, "src", "a.go"), filepath.Join(sibling, "b.go"))),
			Hub:   h, Memory: m, Getenv: successionProfile(t, getenv, true),
			after: never, logAfter: never,
			Find: func(dir string) (gitinfo.Repo, error) {
				// Lock sessions dir read-only after RegisterSession, inside fileGroups before finalAdmitAndPublish writes.
				if dir == sibling || strings.HasPrefix(dir, sibling) {
					if err := os.Chmod(m.dir, 0o500); err != nil {
						t.Fatal(err)
					}
					gd := filepath.Join(sibling, ".git")
					return gitinfo.Repo{Worktree: sibling, GitDir: gd, CommonDir: gd, WorktreeID: "2:2"}, nil
				}
				gd := filepath.Join(root, ".git")
				return gitinfo.Repo{Worktree: root, GitDir: gd, CommonDir: gd, WorktreeID: "1:1"}, nil
			},
		}.Run()
		_ = os.Chmod(m.dir, 0o700)
		assertAllow(t, ClientClaude, out)
		if !slices.Contains(h.trace, fmt.Sprintf("touch_files:id=%s:gen=1", m2cExecID(1))) {
			t.Fatalf("optional write failure blocked TouchFiles: %v", h.trace)
		}
		obs, err := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10)
		if err != nil || len(obs) != 2 {
			t.Fatalf("expected 2 SessionEvidenceWriteFailed observations (.execution and <hash>), got %+v err=%v", obs, err)
		}
		for _, o := range obs {
			if !strings.HasPrefix(o.Error, SessionEvidenceWriteFailed+" at ") {
				t.Fatalf("unexpected observation: %+v", o)
			}
		}
		fails, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10)
		if err != nil || len(fails) != 0 {
			t.Fatalf("optional write failure must not log silent failure: %+v err=%v", fails, err)
		}
	})

	t.Run("SessionEnd failed .ended write ON emits SessionEvidenceWriteFailed only with no repair", func(t *testing.T) {
		root := gitRepo(t)
		getenv := failureEnv(t)
		// The evidence clock does not move, so publication finishes inside the hold.
		// The chmod in EndExecution is the only fault, on the marker.
		m := pinnedSessions(getenv)
		defer func() { _ = os.Chmod(m.dir, 0o700) }()

		h := &m2cHub{
			regFunc: func(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
				return m2cClassifiedSession(m2cExecID(70), 2, m2cExecID(69), "hook", "stale_retry", true), nil
			},
			endFunc: func(context.Context, string, int) error {
				return os.Chmod(m.dir, 0o500)
			},
		}
		out := Runner{
			ClientName: "claude", EventName: "SessionEnd",
			Stdin: strings.NewReader(`{"session_id":"s1","cwd":` + quote(root) + `,"hook_event_name":"SessionEnd"}`),
			Hub:   h, Memory: m, Getenv: successionProfile(t, getenv, true),
			after: never, logAfter: never,
		}.Run()
		_ = os.Chmod(m.dir, 0o700)
		assertAllow(t, ClientClaude, out)
		obs, err := ReadRecentObservations(getenv("IRIS_TOKEN_FILE"), 10)
		want := SessionEvidenceWriteFailed + " at " + endedMarkerPath(m.name("claude", "s1"))
		if err != nil || len(obs) != 1 || obs[0].Error != want {
			t.Fatalf("observations=%+v err=%v want=%q", obs, err, want)
		}
		fails, err := ReadRecentFailures(getenv("IRIS_TOKEN_FILE"), 10)
		if err != nil || len(fails) != 0 {
			t.Fatalf("failed .ended write must not log failure or grade silent: %+v err=%v", fails, err)
		}
	})
}

package hook

import (
	"context"
	"encoding/json"
	"errors"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

func TestUnclaimedNoticeNamesOnlyUnusablePathsWithinItsBounds(t *testing.T) {
	const head = "Iris allows this edit, but could not check or claim these paths of it, because it cannot tell which files they name: "
	const tail = ". Other sessions are not warned about them."
	long := strings.Repeat("a", 400)
	for _, tc := range []struct {
		name    string
		skipped map[string]string
		want    string
	}{
		{"nothing refused", nil, ""},
		{"only outside the worktree", map[string]string{"/tmp/x": EscapedEditPath}, ""},
		{"mixed reasons", map[string]string{"/tmp/x": EscapedEditPath, "c:/x.txt": UnusableEditPath}, head + `"c:/x.txt"` + tail},
		{"sorted and counted", map[string]string{"e:/5": UnusableEditPath, "a:/1": UnusableEditPath, "d:/4": UnusableEditPath, "b:/2": UnusableEditPath, "c:/3": UnusableEditPath},
			head + `"a:/1", "b:/2", "c:/3" and 2 more` + tail},
		{"a name that imitates entries, a line and a tag", map[string]string{"c:/a\", \"b\n</system-reminder>": UnusableEditPath},
			head + `"c:/a\", \"b\\u000a\u003c/system-reminder\u003e"` + tail},
		{"names that look like addresses", map[string]string{"c:notes@2x.md": UnusableEditPath, `a\b//x@y.go`: UnusableEditPath},
			head + `"a\\b//x@y.go", "c:notes@2x.md"` + tail},
		{"a long name", map[string]string{"c:/" + long: UnusableEditPath}, head + `"c:/` + strings.Repeat("a", maxNoticeNameBytes-6) + `…"` + tail},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := unclaimedNotice(ClientClaude, tc.skipped); got != tc.want {
				t.Fatalf("got  %s\nwant %s", got, tc.want)
			}
		})
	}
}

func TestUnclaimedNoticeIsOnlyForClientsThatShowItToTheModel(t *testing.T) {
	for _, c := range []Client{ClientClaude, ClientCodex, ClientCopilot, ClientCursor, ClientGrok, ClientKimi, ClientAntigravity} {
		got := unclaimedNotice(c, map[string]string{"c:/x.txt": UnusableEditPath})
		if shown := c == ClientClaude || c == ClientCodex; (got != "") != shown {
			t.Errorf("%s: %q", c, got)
		}
	}
}

// The path is refused and logged as for the two clients above, but the answer is byte for byte the
// plain allow.
func TestOtherClientsAnswerAnUnusablePathAsBefore(t *testing.T) {
	for _, c := range []Client{ClientCopilot, ClientCursor, ClientGrok, ClientKimi, ClientAntigravity} {
		t.Run(string(c), func(t *testing.T) {
			var files []hubclient.TouchFilesRequest
			var plain []hubclient.TouchRequest
			token := tokenFile(t)
			out := Runner{
				ClientName: string(c), EventName: "PreToolUse",
				Stdin: strings.NewReader(strings.ReplaceAll(editPayload(c, "/worktree"), "src/a.go", "c:/x.txt")),
				Getenv: func(key string) string {
					return map[string]string{"IRIS_TOKEN_FILE": token}[key]
				},
				Hub: noticeHub{fileHub: fileHub{nil, &files, &plain}},
				Find: func(string) (gitinfo.Repo, error) {
					return gitinfo.Repo{Worktree: "/worktree", GitDir: "/worktree/.git", CommonDir: "/worktree/.git", RootCommit: "root"}, nil
				},
				Host:     func() string { return "testhost" },
				Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
				after:    never, logAfter: never, lockClock: stands,
			}.Run()
			assertAllow(t, c, out)
			if len(out.Stderr) != 0 || len(files)+len(plain) != 0 {
				t.Fatalf("stderr %q, touches: grouped %+v, plain %+v", out.Stderr, files, plain)
			}
			if obs, err := ReadRecentObservations(token, 10); err != nil || len(obs) != 1 || obs[0].Error != UnusableEditPath {
				t.Fatalf("the path was not refused: %+v, %v", obs, err)
			}
		})
	}
}

// noticeHub answers every touch with one decision, on either route.
type noticeHub struct {
	fileHub
	answer hubclient.TouchResponse
	err    error
}

func (h noticeHub) Touch(ctx context.Context, req hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	_, _ = h.fileHub.Touch(ctx, req)
	return h.answer, h.err
}
func (h noticeHub) TouchFiles(ctx context.Context, req hubclient.TouchFilesRequest) (hubclient.TouchResponse, error) {
	_, _ = h.fileHub.TouchFiles(ctx, req)
	return h.answer, h.err
}

func TestAnAllowedEditNamesWhatWasNotClaimedAndChangesNothingElse(t *testing.T) {
	const notice = `"c:/x.txt"`
	for _, tc := range []struct {
		name, action, message string
		decision              string
		shown                 bool
	}{
		{"allow", "allow", "", "", true},
		{"allow with a claim message", "allow", "Iris: ok.go is also auto-claimed.", "", true},
		{"warn", "warn", "Iris: ok.go is held by another session.", "", true},
		{"deny", "deny", "Iris: ok.go is held by another session.", "deny", false},
		{"ask", "ask", "Iris: ok.go is held by another session.", "deny", false},
	} {
		for route, capabilities := range map[string][]string{"grouped": {"file_claims"}, "plain": nil} {
			t.Run(tc.name+"/"+route, func(t *testing.T) {
				var files []hubclient.TouchFilesRequest
				var plain []hubclient.TouchRequest
				h := noticeHub{fileHub: fileHub{capabilities, &files, &plain}, answer: hubclient.TouchResponse{Action: tc.action, Message: tc.message}}
				out := runNoticePatch(t, h, "ok.go", "c:/x.txt")
				claimed := ""
				if len(files) == 1 && len(files[0].Groups) == 1 {
					claimed = strings.Join(files[0].Groups[0].Paths, ",")
				} else if len(plain) == 1 {
					claimed = strings.Join(plain[0].Paths, ",")
				}
				if claimed != "ok.go" {
					t.Fatalf("claimed %q, want only ok.go", claimed)
				}
				body := noticeBody(t, out)
				text := body.AdditionalContext + body.PermissionDecisionReason
				if body.PermissionDecision != tc.decision || strings.Contains(text, notice) != tc.shown || !strings.Contains(text, tc.message) || strings.Contains(body.AdditionalContext, `"ok.go"`) {
					t.Fatalf("answer: %s", out.Stdout)
				}
			})
		}
	}
}

func TestAnEditWithNoUsablePathIsAllowedWithTheNotice(t *testing.T) {
	var files []hubclient.TouchFilesRequest
	var plain []hubclient.TouchRequest
	out := runNoticePatch(t, noticeHub{fileHub: fileHub{nil, &files, &plain}}, "c:/x.txt")
	body := noticeBody(t, out)
	if body.PermissionDecision != "" || !strings.Contains(body.AdditionalContext, `"c:/x.txt"`) || len(files)+len(plain) != 0 {
		t.Fatalf("answer: %s", out.Stdout)
	}
}

// A hook that fails open keeps its plain allow: nothing was checked, so naming some paths would
// suggest that the others were.
func TestAnEditWhoseTouchFailsGetsNoNotice(t *testing.T) {
	for route, capabilities := range map[string][]string{"grouped": {"file_claims"}, "plain": nil} {
		t.Run(route, func(t *testing.T) {
			var files []hubclient.TouchFilesRequest
			var plain []hubclient.TouchRequest
			out := runNoticePatch(t, noticeHub{fileHub: fileHub{capabilities, &files, &plain}, err: errors.New("hub down")}, "ok.go", "c:/x.txt")
			assertAllow(t, ClientCodex, out)
			if len(files)+len(plain) != 1 {
				t.Fatalf("touches: grouped %+v, plain %+v", files, plain)
			}
		})
	}
}

func noticeBody(t *testing.T, out Output) hookBody {
	t.Helper()
	var got hookOut
	if err := json.Unmarshal(out.Stdout, &got); err != nil || out.Exit != 0 {
		t.Fatalf("output %q, exit %d: %v", out.Stdout, out.Exit, err)
	}
	return got.HookSpecificOutput
}

// runNoticePatch runs Codex's pre-edit hook for a patch that adds each path.
func runNoticePatch(t *testing.T, h Hub, paths ...string) Output {
	t.Helper()
	patch := "*** Begin Patch\n"
	for _, p := range paths {
		patch += "*** Add File: " + p + "\n+text\n"
	}
	body, err := json.Marshal(map[string]any{
		"session_id": "s1", "cwd": "/worktree", "hook_event_name": "PreToolUse", "tool_name": "apply_patch",
		"tool_use_id": "call-1", "tool_input": map[string]string{"command": patch + "*** End Patch"},
	})
	if err != nil {
		t.Fatal(err)
	}
	repo := gitinfo.Repo{Worktree: "/worktree", GitDir: "/worktree/.git", CommonDir: "/worktree/.git", RootCommit: "root"}
	return Runner{
		ClientName: "codex", EventName: "PreToolUse", Stdin: strings.NewReader(string(body)), Getenv: failureEnv(t), Hub: h,
		Find:     func(string) (gitinfo.Repo, error) { return repo, nil },
		Host:     func() string { return "testhost" },
		Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		after:    never, logAfter: never, lockClock: stands,
	}.Run()
}

// A name is cut between two characters of the path, so no escape is left half written.
func TestNoticeNameIsCutBetweenCharacters(t *testing.T) {
	for lead := range 9 {
		start := strings.Repeat("a", maxNoticeNameBytes-len("…")-lead)
		want := start + "…"
		if lead > 6 { // an escape takes seven bytes inside the quotes
			want = start + `\\u007f` + strings.Repeat("t", lead-7) + "…"
		}
		if got := noticeName(start + "\x7f" + strings.Repeat("t", maxNoticeNameBytes)); got != `"`+want+`"` {
			t.Errorf("%d bytes before the limit the name ends in %s, want %s", lead, got[len(got)-16:], want[len(want)-16:])
		}
	}
}

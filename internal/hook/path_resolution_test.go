package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestHookPathResolutionNotes2And3BeforeJoin(t *testing.T) {
	// Note 2: D:outside.txt must never be joined to C:\repo as C:\repo\D:outside.txt,
	// and C:secret.go must resolve against a same-drive subdirectory cwd.
	if got, skipped := repoPaths(`C:\repo`, `C:\repo\sub`, []string{`D:outside.txt`}); len(got) != 0 || len(skipped) != 1 || skipped[0].reason != skipReasonEscape {
		t.Errorf("D:outside.txt resolved inside C:\\repo: got=%q skipped=%+v", got, skipped)
	}
	if got, skipped := repoPaths(`C:\repo`, `C:\repo\sub`, []string{`C:secret.go`}); !slices.Equal(got, []string{"sub/secret.go"}) || len(skipped) != 0 {
		t.Errorf("C:secret.go with same-drive cwd = %q skipped=%+v, want [sub/secret.go]", got, skipped)
	}
	if got, skipped := repoPaths(`C:\repo`, `D:\work`, []string{`C:secret.go`}); len(got) != 0 || len(skipped) != 1 || skipped[0].reason != skipReasonUnusable {
		t.Errorf("C:secret.go with different-drive cwd = %q skipped=%+v, want 1 unusable", got, skipped)
	}

	// Note 3 & B4: on POSIX, c:/x.txt joins to a subdirectory cwd (which the hub accepts
	// as nested/c:/x.txt), while a\b.go and root-level c:/x.txt are flagged as unusable
	// before contacting the hub rather than silently mangling backslashes into slashes.
	if got, skipped := repoPaths("/worktree", "/worktree/nested", []string{"c:/x.txt", `a\b.go`}); !slices.Equal(got, []string{"nested/c:/x.txt"}) || len(skipped) != 1 || skipped[0].raw != `a\b.go` || skipped[0].reason != skipReasonUnusable {
		t.Errorf("POSIX subdir relative paths = %q skipped=%+v, want [nested/c:/x.txt] and skipped a\\b.go", got, skipped)
	}
	if got, skipped := repoPaths("/worktree", "/worktree", []string{"c:/x.txt", `a\b.go`, `a\b.go`}); len(got) != 0 || len(skipped) != 2 || skipped[0].raw != "c:/x.txt" || skipped[1].raw != `a\b.go` {
		t.Errorf("POSIX root odd paths = %q skipped=%+v, want 0 usable and 2 unique unusable", got, skipped)
	}
}

func TestHookUnusablePathIsObservedNotSilent(t *testing.T) {
	for _, tc := range []struct {
		name string
		cwd  string
		path string
	}{
		{"bad directory ADS", `C:\repo`, `C:\repo\dir:stream\x.txt`},
		{"drive-relative on repo drive without matching cwd", `D:\work`, `C:secret.go`},
		{"drive-relative on different drive in fileGroups", `C:\repo`, `D:outside.txt`},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := failureEnv(t)
			token := getenv("IRIS_TOKEN_FILE")
			repo := gitinfo.Repo{Worktree: `C:\repo`, GitDir: `C:\repo\.git`, CommonDir: `C:\repo\.git`}
			body, err := json.Marshal(map[string]any{
				"session_id":  "s-unusable",
				"cwd":         tc.cwd,
				"tool_name":   "Write",
				"tool_use_id": "call-1",
				"tool_input":  map[string]string{"file_path": tc.path},
			})
			if err != nil {
				t.Fatal(err)
			}
			hubCalls := 0
			out := Runner{
				ClientName: "claude",
				EventName:  "PreToolUse",
				Stdin:      bytes.NewReader(body),
				Getenv:     getenv,
				Hub:        &countingHub{fn: func() { hubCalls++ }},
				Find:       func(string) (gitinfo.Repo, error) { return repo, nil },
				Host:       func() string { return "testhost" },
				Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
				after:      never,
				logAfter:   never,
			}.Run()
			assertAllow(t, ClientClaude, out)
			if hubCalls != 0 {
				t.Fatalf("unusable edit contacted hub %d times", hubCalls)
			}
			obs, err := ReadRecentObservations(token, 10)
			if err != nil || len(obs) != 1 || obs[0].Error != UnusableEditPath {
				t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, UnusableEditPath)
			}
			fails, err := ReadRecentFailures(token, 10)
			if err != nil || len(fails) != 1 || fails[0].Stage != "paths" || fails[0].Error != string(failNoPaths) {
				t.Fatalf("failures = %+v, err = %v; want paths/%s", fails, err, failNoPaths)
			}
		})
	}
}

func TestHookMixedUsableAndUnusablePathsStillProtectsAndObserves(t *testing.T) {
	root := gitRepo(t)
	badPath := filepath.Join(root, "dir:stream", "x.txt")
	if runtime.GOOS != "windows" {
		// Force Windows family for this synthetic ADS check on Unix too.
		root = `C:\repo`
		badPath = `C:\repo\dir:stream\x.txt`
	}

	makePatch := func(paths ...string) []byte {
		patch := "*** Begin Patch\n"
		for _, p := range paths {
			patch += "*** Add File: " + p + "\n+ok\n"
		}
		body, err := json.Marshal(map[string]any{
			"session_id":  "editor",
			"cwd":         root,
			"tool_name":   "apply_patch",
			"tool_use_id": "call-mixed",
			"tool_input":  map[string]string{"command": patch + "*** End Patch"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return body
	}

	for _, tc := range []struct {
		name string
		caps []string
	}{
		{"modern file_claims hub", []string{"shell_scope", "file_claims"}},
		{"older plain touch hub", []string{"shell_scope"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			getenv := failureEnv(t)
			token := getenv("IRIS_TOKEN_FILE")
			var files []hubclient.TouchFilesRequest
			var plain []hubclient.TouchRequest
			h := fileHub{capabilities: tc.caps, files: &files, plain: &plain}
			repo := gitinfo.Repo{Worktree: root, GitDir: root + string(filepath.Separator) + ".git", CommonDir: root + string(filepath.Separator) + ".git"}
			out := Runner{
				ClientName: "codex",
				EventName:  "PreToolUse",
				Stdin:      bytes.NewReader(makePatch(badPath, "held.go")),
				Getenv:     getenv,
				Hub:        h,
				Find:       func(string) (gitinfo.Repo, error) { return repo, nil },
				Host:       func() string { return "testhost" },
				Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
				after:      never,
				logAfter:   never,
			}.Run()
			if len(tc.caps) == 2 {
				if len(files) != 1 || !slices.Equal(files[0].Groups[0].Paths, []string{"held.go"}) {
					t.Fatalf("TouchFiles = %+v, want held.go", files)
				}
			} else {
				if len(plain) != 1 || !slices.Equal(plain[0].Paths, []string{"held.go"}) {
					t.Fatalf("Touch = %+v, want held.go", plain)
				}
			}
			obs, err := ReadRecentObservations(token, 10)
			if err != nil || len(obs) != 1 || obs[0].Error != UnusableEditPath {
				t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, UnusableEditPath)
			}
			_ = out
		})
	}

	// Older hub without file_claims when one path is in another checkout and another is unusable:
	// no own-repo paths can be sent, so the hook observes and logs failNoPaths instead of silent allow.
	realRoot := gitRepo(t)
	realOther := gitRepo(t)
	realRepo, err := gitinfo.Find(realRoot)
	if err != nil {
		t.Fatal(err)
	}
	getenv := failureEnv(t)
	token := getenv("IRIS_TOKEN_FILE")
	var files []hubclient.TouchFilesRequest
	var plain []hubclient.TouchRequest
	older := fileHub{capabilities: []string{"shell_scope"}, files: &files, plain: &plain}
	patch := "*** Begin Patch\n*** Add File: " + filepath.Join(realOther, "a.go") + "\n+ok\n*** Add File: rel.go\n+ok\n*** End Patch"
	olderBody, err := json.Marshal(map[string]any{
		"session_id":  "editor-older",
		"cwd":         "relative-cwd",
		"tool_name":   "apply_patch",
		"tool_use_id": "call-older",
		"tool_input":  map[string]string{"command": patch},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := Runner{
		ClientName: "codex",
		EventName:  "PreToolUse",
		Stdin:      bytes.NewReader(olderBody),
		Getenv:     getenv,
		Hub:        older,
		Find: func(dir string) (gitinfo.Repo, error) {
			if dir == "relative-cwd" {
				return realRepo, nil
			}
			return gitinfo.Find(dir)
		},
		Host:     func() string { return "testhost" },
		Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		after:    never,
		logAfter: never,
	}.Run()
	assertAllow(t, ClientCodex, out)
	if len(plain) != 0 || len(files) != 0 {
		t.Fatalf("unexpected hub touch: plain=%+v files=%+v", plain, files)
	}
	obs, err := ReadRecentObservations(token, 10)
	if err != nil || len(obs) != 2 || obs[0].Error != UnusableEditPath || obs[1].Error != EscapedEditPath {
		t.Fatalf("observations = %+v, err = %v; want [%s, %s]", obs, err, UnusableEditPath, EscapedEditPath)
	}
	fails, err := ReadRecentFailures(token, 10)
	if err != nil || len(fails) != 1 || fails[0].Stage != "paths" || fails[0].Error != string(failNoPaths) {
		t.Fatalf("failures = %+v, err = %v; want paths/%s", fails, err, failNoPaths)
	}
}

func TestHookPOSIXBackslashAndDriveLikePathsFailOpenVisiblyAgainstRealHub(t *testing.T) {
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
	server.Start()
	defer server.Close()

	for _, tc := range []struct {
		name, cwd, path string
	}{
		{"backslash in POSIX filename", "/worktree", `/worktree/a\b.go`},
		{"drive-like relative POSIX path", "/worktree", "c:/x.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			token := tokenFile(t)
			getenv := func(key string) string {
				switch key {
				case "IRIS_TOKEN_FILE":
					return token
				case "IRIS_HUB_URL":
					return server.URL
				default:
					return ""
				}
			}
			client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}
			repo := gitinfo.Repo{Worktree: "/worktree", GitDir: "/worktree/.git", CommonDir: "/worktree/.git", RemoteURL: "https://example.com/team/posix.git", RootCommit: "root"}
			body, err := json.Marshal(map[string]any{
				"session_id":  "posix-" + tc.name,
				"cwd":         tc.cwd,
				"tool_name":   "Write",
				"tool_use_id": "call-" + tc.name,
				"tool_input":  map[string]string{"file_path": tc.path},
			})
			if err != nil {
				t.Fatal(err)
			}
			out := Runner{
				ClientName: "claude",
				EventName:  "PreToolUse",
				Stdin:      bytes.NewReader(body),
				Getenv:     getenv,
				Hub:        client,
				Find:       func(string) (gitinfo.Repo, error) { return repo, nil },
				Host:       func() string { return "testhost" },
				Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
				after:      never,
				logAfter:   never,
			}.Run()
			assertAllow(t, ClientClaude, out)
			obs, err := ReadRecentObservations(token, 10)
			if err != nil || len(obs) != 1 || obs[0].Error != UnusableEditPath {
				t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, UnusableEditPath)
			}
			fails, err := ReadRecentFailures(token, 10)
			if err != nil || len(fails) != 1 || fails[0].Stage != "paths" || fails[0].Error != string(failNoPaths) {
				t.Fatalf("failures = %+v, err = %v; want paths / %s (not a hub bad_request)", fails, err, failNoPaths)
			}
		})
	}
}

func TestHookPOSIXMultiFileEditClaimsSiblingsAndObservesOddNameAgainstRealHub(t *testing.T) {
	for _, tc := range []struct {
		name, odd string
	}{
		{"backslash sibling", `a\b.go`},
		{"drive-like sibling", "c:/x.txt"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = database.Close() }()
			server := httptest.NewUnstartedServer(nil)
			server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
			server.Start()
			defer server.Close()

			token := tokenFile(t)
			getenv := func(key string) string {
				switch key {
				case "IRIS_TOKEN_FILE":
					return token
				case "IRIS_HUB_URL":
					return server.URL
				default:
					return ""
				}
			}
			client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}
			repo := gitinfo.Repo{Worktree: "/worktree", GitDir: "/worktree/.git", CommonDir: "/worktree/.git", RemoteURL: "https://example.com/team/posix-multi.git", RootCommit: "root"}
			patch := "*** Begin Patch\n*** Add File: ok.go\n+ok\n*** Add File: " + tc.odd + "\n+odd\n*** End Patch"
			runPatch := func(sessionID, callID string) Output {
				body, err := json.Marshal(map[string]any{
					"session_id":  sessionID,
					"cwd":         "/worktree",
					"tool_name":   "apply_patch",
					"tool_use_id": callID,
					"tool_input":  map[string]string{"command": patch},
				})
				if err != nil {
					t.Fatal(err)
				}
				return Runner{
					ClientName: "codex",
					EventName:  "PreToolUse",
					Stdin:      bytes.NewReader(body),
					Getenv:     getenv,
					Hub:        client,
					Find:       func(string) (gitinfo.Repo, error) { return repo, nil },
					Host:       func() string { return "testhost" },
					Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
					after:      never,
					logAfter:   never,
				}.Run()
			}

			firstOut := runPatch("posix-editor", "call-1")
			assertAllow(t, ClientCodex, firstOut)
			var bound hubclient.SessionResponse
			if err := client.Do(t.Context(), "POST", "/v1/bind", map[string]any{
				"client": "codex", "host": "testhost", "session_id": "posix-editor",
			}, &bound); err != nil {
				t.Fatal(err)
			}
			var listed struct{ Claims []hubclient.Claim }
			if err := client.Do(t.Context(), "GET", "/v1/claims?repository_id="+url.QueryEscape(bound.RepositoryID), nil, &listed); err != nil {
				t.Fatal(err)
			}
			if len(listed.Claims) != 1 || listed.Claims[0].Path != "ok.go" {
				t.Fatalf("claims = %+v, want [ok.go]", listed.Claims)
			}
			obs, err := ReadRecentObservations(token, 10)
			if err != nil || len(obs) != 1 || obs[0].Error != UnusableEditPath {
				t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, UnusableEditPath)
			}
			fails, err := ReadRecentFailures(token, 10)
			if err != nil || len(fails) != 0 {
				t.Fatalf("touch failed despite usable sibling: failures=%+v err=%v", fails, err)
			}

			// A peer editing the same multi-file patch must still be denied on ok.go.
			assertRealDeny(t, ClientCodex, runPatch("posix-peer", "call-2"), "ok.go", bound.Agent.Name)
		})
	}
}

func TestHookWindowsADSClaimsAndBlocksRealFileAgainstRealHub(t *testing.T) {
	if runtime.GOOS != "windows" {
		t.Skip("NTFS ADS real-file hook check runs on Windows")
	}
	root := t.TempDir()
	if out, err := exec.Command("git", "init", root).CombinedOutput(); err != nil {
		t.Fatalf("git init: %v: %s", err, out)
	}
	target := filepath.Join(root, "file.txt")
	if err := os.WriteFile(target, []byte("before\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	database, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = database.Close() }()
	server := httptest.NewUnstartedServer(nil)
	server.Config.Handler = hub.New(database, "secret", []string{server.Listener.Addr().String()})
	server.Start()
	defer server.Close()
	token := tokenFile(t)
	getenv := func(key string) string {
		switch key {
		case "IRIS_TOKEN_FILE":
			return token
		case "IRIS_HUB_URL":
			return server.URL
		default:
			return ""
		}
	}
	client := &hubclient.Client{Config: hubclient.EnvConfig{Getenv: getenv}}
	runEdit := func(sessionID, callID, filePath string) Output {
		body, err := json.Marshal(map[string]any{
			"session_id":  sessionID,
			"cwd":         root,
			"tool_name":   "Write",
			"tool_use_id": callID,
			"tool_input":  map[string]string{"file_path": filePath},
		})
		if err != nil {
			t.Fatal(err)
		}
		return Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      bytes.NewReader(body),
			Getenv:     getenv,
			Hub:        client,
			Host:       func() string { return "testhost" },
			Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:      never,
			logAfter:   never,
		}.Run()
	}

	adsPath := target + "::$DATA"
	assertAllow(t, ClientClaude, runEdit("ads-editor", "call-ads", adsPath))
	// Confirm writing through the ADS actually modifies file.txt on disk.
	if err := os.WriteFile(adsPath, []byte("after-ads\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if got, err := os.ReadFile(target); err != nil || string(got) != "after-ads\n" {
		t.Fatalf("file.txt after ADS write = %q, err=%v", got, err)
	}
	var bound hubclient.SessionResponse
	if err := client.Do(t.Context(), "POST", "/v1/bind", map[string]any{
		"client": "claude", "host": "testhost", "session_id": "ads-editor",
	}, &bound); err != nil {
		t.Fatal(err)
	}
	var listed struct{ Claims []hubclient.Claim }
	if err := client.Do(t.Context(), "GET", "/v1/claims?repository_id="+url.QueryEscape(bound.RepositoryID), nil, &listed); err != nil {
		t.Fatal(err)
	}
	if len(listed.Claims) != 1 || listed.Claims[0].Path != "file.txt" {
		t.Fatalf("claims = %+v, want single claim on file.txt", listed.Claims)
	}

	// Another session trying to edit via plain path, :stream, or verbatim \\?\ must be denied.
	for i, spelling := range []string{target, target + ":stream", `\\?\` + target} {
		out := runEdit("peer-editor", "call-peer-"+string(rune('0'+i)), spelling)
		assertRealDeny(t, ClientClaude, out, "file.txt", bound.Agent.Name)
	}
	if failures, err := ReadRecentFailures(token, 10); err != nil || len(failures) != 0 {
		t.Fatalf("unexpected failures: %+v %v", failures, err)
	}
}

func TestPlainAndGroupedTouchProduceSameKey(t *testing.T) {
	for _, tc := range []struct {
		root, path, want string
	}{
		{`C:\repo`, `C:\repo\file.txt.::$DATA`, "file.txt."},
		{`C:\repo`, `C:\repo\file.txt ::$DATA`, "file.txt "},
		{`C:\repo`, `\\?\C:\repo\file.txt.`, "file.txt."},
		{`C:\repo`, `\\?\C:\repo\file.txt `, "file.txt "},
		{`C:\repo`, `C:\repo\file.txt.`, "file.txt"},
		{`C:\repo`, `C:\repo\file.txt `, "file.txt"},
		{`C:\repo`, `C:\repo\d . \file.txt.`, "d . /file.txt"},
		{`C:\repo`, `C:\repo\dir::$INDEX_ALLOCATION\x.txt`, "dir/x.txt"},
		{`\\server\share\repo`, `\\?\UNC\server\share\repo\file.go.`, "file.go."},
	} {
		repo := gitinfo.Repo{Worktree: tc.root, GitDir: tc.root + `\.git`, CommonDir: tc.root + `\.git`}
		ev := Event{CWD: tc.root, Paths: []string{tc.path}}
		r := Runner{Find: func(string) (gitinfo.Repo, error) { return repo, nil }}
		plainPaths, _, _, _ := r.claimPaths(repo, ev)
		groups, _ := r.fileGroups(repo, ev)
		var groupedPaths []string
		for _, g := range groups {
			groupedPaths = append(groupedPaths, g.Paths...)
		}
		if !slices.Equal(plainPaths, []string{tc.want}) {
			t.Errorf("plain %q = %q, want [%q]", tc.path, plainPaths, tc.want)
		}
		if !slices.Equal(groupedPaths, []string{tc.want}) {
			t.Errorf("grouped %q = %q, want [%q]", tc.path, groupedPaths, tc.want)
		}
	}
}

func TestHookRefusedPathsAreObservedOnBothRoutes(t *testing.T) {
	// Plain touch route (older hub without file_claims) with D:outside.txt alongside ok.go:
	// ok.go is touched, D:outside.txt is observed without telling the model on allow.
	getenv := failureEnv(t)
	token := getenv("IRIS_TOKEN_FILE")
	repo := gitinfo.Repo{Worktree: `C:\repo`, GitDir: `C:\repo\.git`, CommonDir: `C:\repo\.git`}
	var files []hubclient.TouchFilesRequest
	var plain []hubclient.TouchRequest
	older := fileHub{capabilities: []string{"shell_scope"}, files: &files, plain: &plain}
	patch := "*** Begin Patch\n*** Add File: ok.go\n+ok\n*** Add File: D:outside.txt\n+out\n*** End Patch"
	body, err := json.Marshal(map[string]any{
		"session_id":  "s-plain-escape",
		"cwd":         `C:\repo\sub`,
		"tool_name":   "apply_patch",
		"tool_use_id": "call-esc",
		"tool_input":  map[string]string{"command": patch},
	})
	if err != nil {
		t.Fatal(err)
	}
	out := Runner{
		ClientName: "codex",
		EventName:  "PreToolUse",
		Stdin:      bytes.NewReader(body),
		Getenv:     getenv,
		Hub:        older,
		Find:       func(string) (gitinfo.Repo, error) { return repo, nil },
		Host:       func() string { return "testhost" },
		Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		after:      never,
		logAfter:   never,
	}.Run()
	if len(plain) != 1 || !slices.Equal(plain[0].Paths, []string{"sub/ok.go"}) {
		t.Fatalf("plain touch = %+v, want [sub/ok.go]", plain)
	}
	assertAllow(t, ClientCodex, out)
	obs, err := ReadRecentObservations(token, 10)
	if err != nil || len(obs) != 1 || obs[0].Error != EscapedEditPath {
		t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, EscapedEditPath)
	}

	// Grouped touch route with an escaped path alongside a usable sibling:
	// fileGroups' RelativeTo error is recorded as escape, without telling the model on allow.
	getenv2 := failureEnv(t)
	token2 := getenv2("IRIS_TOKEN_FILE")
	var files2 []hubclient.TouchFilesRequest
	allowModern := allowFileHub{files: &files2}
	patch2 := "*** Begin Patch\n*** Add File: ok.go\n+ok\n*** Add File: C:\\repo \\a.txt\n+space\n*** End Patch"
	body2, err := json.Marshal(map[string]any{
		"session_id":  "s-grouped-escape",
		"cwd":         `C:\repo`,
		"tool_name":   "apply_patch",
		"tool_use_id": "call-grouped-esc",
		"tool_input":  map[string]string{"command": patch2},
	})
	if err != nil {
		t.Fatal(err)
	}
	out2 := Runner{
		ClientName: "codex",
		EventName:  "PreToolUse",
		Stdin:      bytes.NewReader(body2),
		Getenv:     getenv2,
		Hub:        allowModern,
		Find:       func(string) (gitinfo.Repo, error) { return repo, nil },
		Host:       func() string { return "testhost" },
		Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
		after:      never,
		logAfter:   never,
	}.Run()
	if len(files2) != 1 || !slices.Equal(files2[0].Groups[0].Paths, []string{"ok.go"}) {
		t.Fatalf("grouped touch = %+v, want [ok.go]", files2)
	}
	assertAllow(t, ClientCodex, out2)
	obs2, err := ReadRecentObservations(token2, 10)
	if err != nil || len(obs2) != 1 || obs2[0].Error != EscapedEditPath {
		t.Fatalf("grouped observations = %+v, err = %v; want [%s]", obs2, err, EscapedEditPath)
	}
	if fails2, err := ReadRecentFailures(token2, 10); err != nil || len(fails2) != 0 {
		t.Fatalf("grouped escape logged failure: %+v %v", fails2, err)
	}
}

type allowFileHub struct {
	files *[]hubclient.TouchFilesRequest
}

func (allowFileHub) RegisterSession(context.Context, hubclient.SessionRequest) (hubclient.SessionResponse, error) {
	return hubclient.SessionResponse{ExecutionID: "ex_1", Generation: 1, Handle: "ex_1", Capabilities: []string{"shell_scope", "file_claims"}}, nil
}
func (allowFileHub) Touch(context.Context, hubclient.TouchRequest) (hubclient.TouchResponse, error) {
	return hubclient.TouchResponse{Action: "allow"}, nil
}
func (h allowFileHub) TouchFiles(_ context.Context, req hubclient.TouchFilesRequest) (hubclient.TouchResponse, error) {
	*h.files = append(*h.files, req)
	return hubclient.TouchResponse{Action: "allow"}, nil
}
func (allowFileHub) EndExecution(context.Context, string, int) error { return nil }

func TestHookRecordsRefusalOnBothPlainOnlyAndZeroGroupRoutes(t *testing.T) {
	// Route 1: Plain-only hub (no file_claims) with an edit only in another checkout
	// must record ownSkipped (edit path outside worktree), not empty groupSkipped.
	t.Run("plain-only hub other checkout", func(t *testing.T) {
		root := gitRepo(t)
		other := gitRepo(t)
		getenv := failureEnv(t)
		token := getenv("IRIS_TOKEN_FILE")
		var files []hubclient.TouchFilesRequest
		var plain []hubclient.TouchRequest
		older := fileHub{capabilities: []string{"shell_scope"}, files: &files, plain: &plain}
		body, err := json.Marshal(map[string]any{
			"session_id":  "s-plain-other",
			"cwd":         root,
			"tool_name":   "Write",
			"tool_use_id": "call-plain-other",
			"tool_input":  map[string]string{"file_path": filepath.Join(other, "src", "main.go")},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      bytes.NewReader(body),
			Getenv:     getenv,
			Hub:        older,
			Host:       func() string { return "testhost" },
			Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:      never,
			logAfter:   never,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if len(plain) != 0 || len(files) != 0 {
			t.Fatalf("unexpected touches: plain=%+v files=%+v", plain, files)
		}
		obs, err := ReadRecentObservations(token, 10)
		if err != nil || len(obs) != 1 || obs[0].Error != EscapedEditPath {
			t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, EscapedEditPath)
		}
		if fails, err := ReadRecentFailures(token, 10); err != nil || len(fails) != 0 {
			t.Fatalf("unexpected failures: %+v %v", fails, err)
		}
	})

	// Route 2: Grouped hub when claimPaths accepts a path relative to the superproject
	// but fileGroups rejects every path after placement, leaving zero groups:
	// must send zero TouchFiles calls and still record the observation (and failNoPaths if unusable).
	t.Run("grouped hub zero groups after placement (escape)", func(t *testing.T) {
		super := gitRepo(t)
		other := gitRepo(t)
		otherRepo, err := gitinfo.Find(other)
		if err != nil {
			t.Fatal(err)
		}
		subDir := filepath.Join(super, "sub")
		if err := os.MkdirAll(filepath.Join(subDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		getenv := failureEnv(t)
		token := getenv("IRIS_TOKEN_FILE")
		var files []hubclient.TouchFilesRequest
		modern := allowFileHub{files: &files}
		body, err := json.Marshal(map[string]any{
			"session_id":  "s-zero-groups-escape",
			"cwd":         super,
			"tool_name":   "Write",
			"tool_use_id": "call-zero-groups-escape",
			"tool_input":  map[string]string{"file_path": "sub/x.go"},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      bytes.NewReader(body),
			Getenv:     getenv,
			Hub:        modern,
			Find: func(dir string) (gitinfo.Repo, error) {
				if filepath.Clean(dir) == filepath.Clean(subDir) {
					return otherRepo, nil
				}
				return gitinfo.Find(dir)
			},
			Host:     func() string { return "testhost" },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:    never,
			logAfter: never,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if len(files) != 0 {
			t.Fatalf("unexpected TouchFiles with zero groups: %+v", files)
		}
		obs, err := ReadRecentObservations(token, 10)
		if err != nil || len(obs) != 1 || obs[0].Error != EscapedEditPath {
			t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, EscapedEditPath)
		}
		if fails, err := ReadRecentFailures(token, 10); err != nil || len(fails) != 0 {
			t.Fatalf("unexpected failures: %+v %v", fails, err)
		}
	})

	t.Run("grouped hub zero groups after placement (unusable)", func(t *testing.T) {
		super := gitRepo(t)
		subDir := filepath.Join(super, "sub")
		if err := os.MkdirAll(filepath.Join(subDir, ".git"), 0o755); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(subDir, ".git", "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		filePath := "sub/c:/x"
		var findFn func(string) (gitinfo.Repo, error)
		if runtime.GOOS == "windows" {
			// On Windows sub/c:/x is already unusable in claimPaths; trigger the same
			// post-placement zero-groups unusable exit via a volume-GUID submodule root.
			filePath = "sub/x.go"
			findFn = func(dir string) (gitinfo.Repo, error) {
				if filepath.Clean(dir) == filepath.Clean(subDir) {
					return gitinfo.Repo{Worktree: `\\?\Volume{1}\sub`, GitDir: `\\?\Volume{1}\sub\.git`, CommonDir: `\\?\Volume{1}\sub\.git`}, nil
				}
				return gitinfo.Find(dir)
			}
		}
		getenv := failureEnv(t)
		token := getenv("IRIS_TOKEN_FILE")
		var files []hubclient.TouchFilesRequest
		modern := allowFileHub{files: &files}
		body, err := json.Marshal(map[string]any{
			"session_id":  "s-zero-groups-unusable",
			"cwd":         super,
			"tool_name":   "Write",
			"tool_use_id": "call-zero-groups-unusable",
			"tool_input":  map[string]string{"file_path": filePath},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      bytes.NewReader(body),
			Getenv:     getenv,
			Hub:        modern,
			Find:       findFn,
			Host:       func() string { return "testhost" },
			Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:      never,
			logAfter:   never,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if len(files) != 0 {
			t.Fatalf("unexpected TouchFiles with zero groups: %+v", files)
		}
		obs, err := ReadRecentObservations(token, 10)
		if err != nil || len(obs) != 1 || obs[0].Error != UnusableEditPath {
			t.Fatalf("observations = %+v, err = %v; want [%s]", obs, err, UnusableEditPath)
		}
		fails, err := ReadRecentFailures(token, 10)
		if err != nil || len(fails) != 1 || fails[0].Stage != "paths" || fails[0].Error != string(failNoPaths) {
			t.Fatalf("failures = %+v, err = %v; want paths/%s", fails, err, failNoPaths)
		}
	})

	t.Run("windows nested trailing-space checkout via hook", func(t *testing.T) {
		if runtime.GOOS != "windows" {
			t.Skip("nested trailing-space checkout hook test runs on Windows")
		}
		initRepo := func(dir, remote string) {
			t.Helper()
			dotGit := filepath.Join(dir, ".git")
			if err := os.MkdirAll(dotGit, 0o755); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(filepath.Join(dotGit, "HEAD"), []byte("ref: refs/heads/main\n"), 0o600); err != nil {
				t.Fatal(err)
			}
			cfg := "[remote \"origin\"]\n\turl = " + remote + "\n"
			if err := os.WriteFile(filepath.Join(dotGit, "config"), []byte(cfg), 0o600); err != nil {
				t.Fatal(err)
			}
		}
		outer := t.TempDir()
		childPlain := filepath.Join(outer, "child")
		childSpace := `\\?\` + filepath.Join(outer, "child ")
		t.Cleanup(func() { _ = os.RemoveAll(childSpace) })
		initRepo(outer, "https://example.com/outer.git")
		initRepo(childPlain, "https://example.com/child.git")
		initRepo(childSpace, "https://example.com/child-space.git")

		getenv := failureEnv(t)
		var files []hubclient.TouchFilesRequest
		modern := allowFileHub{files: &files}
		body, err := json.Marshal(map[string]any{
			"session_id":  "s-nested-space",
			"cwd":         outer,
			"tool_name":   "Write",
			"tool_use_id": "call-nested-space",
			"tool_input":  map[string]string{"file_path": "child /x.txt"},
		})
		if err != nil {
			t.Fatal(err)
		}
		out := Runner{
			ClientName: "claude",
			EventName:  "PreToolUse",
			Stdin:      bytes.NewReader(body),
			Getenv:     getenv,
			Hub:        modern,
			Host:       func() string { return "testhost" },
			Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, nil },
			after:      never,
			logAfter:   never,
		}.Run()
		assertAllow(t, ClientClaude, out)
		if len(files) != 1 || len(files[0].Groups) != 1 {
			t.Fatalf("TouchFiles = %+v, want 1 group", files)
		}
		g := files[0].Groups[0]
		if g.Worktree != childSpace || g.RemoteURL != "https://example.com/child-space.git" || !slices.Equal(g.Paths, []string{"x.txt"}) {
			t.Fatalf("group = %+v; want Worktree=%q Remote=child-space.git Paths=[x.txt]", g, childSpace)
		}
	})
}

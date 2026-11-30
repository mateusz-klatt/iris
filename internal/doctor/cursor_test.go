package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

const testCursorServerName = "iris-doctor-0123456789abcdef01234567"
const wantCursorCLI = "{\"permissions\":{\"allow\":[\"Mcp(" + testCursorServerName + ":whoami)\"],\"deny\":[]}}\n"

func TestCursorCLIAllowWritesExactlyWhoamiInsideTheRepo(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, ".cursor", "cli.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != wantCursorCLI {
		t.Fatalf("cli.json is %q", raw)
	}
	var doc struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Permissions.Allow) != 1 || doc.Permissions.Allow[0] != "Mcp("+testCursorServerName+":whoami)" || doc.Permissions.Deny == nil || len(doc.Permissions.Deny) != 0 {
		t.Fatalf("allow %#v deny %#v", doc.Permissions.Allow, doc.Permissions.Deny)
	}
	rel, err := filepath.Rel(repo, path)
	if err != nil || rel != filepath.Join(".cursor", "cli.json") {
		t.Fatalf("path %s is outside the scratch repo", path)
	}
	var files []string
	if err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			files = append(files, p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	want := []string{path, filepath.Join(repo, ".cursor", "mcp.json")}
	if strings.Join(files, "\n") != strings.Join(want, "\n") {
		t.Fatalf("files under the temp dir: %v, want %v", files, want)
	}
}

func TestCursorCLIAllowLeavesAnExistingFileUntouched(t *testing.T) {
	const before = "{\"permissions\":{\"allow\":[\"Mcp(iris:*)\"],\"deny\":[\"Mcp(iris:whoami)\"]}}\n"
	repo := t.TempDir()
	path := filepath.Join(repo, ".cursor", "cli.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "left alone") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != before {
		t.Fatalf("existing file changed: %q %v", got, readErr)
	}

	t.Run("directory", func(t *testing.T) {
		repo := t.TempDir()
		path := filepath.Join(repo, ".cursor", "cli.json")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(path, "keep.txt")
		if err := os.WriteFile(marker, []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
		if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "left alone") {
			t.Fatal(err)
		}
		if got, readErr := os.ReadFile(marker); readErr != nil || string(got) != "keep\n" {
			t.Fatalf("directory was replaced: %q %v", got, readErr)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		outside := filepath.Join(root, "outside.json")
		const outsideBody = "outside the scratch repo\n"
		if err := os.Mkdir(repo, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outside, []byte(outsideBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(repo, ".cursor"), 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkTo(t, outside, filepath.Join(repo, ".cursor", "cli.json"))
		err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
		if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "left alone") {
			t.Fatal(err)
		}
		if got, readErr := os.ReadFile(outside); readErr != nil || string(got) != outsideBody {
			t.Fatalf("symlink target changed: %q %v", got, readErr)
		}
	})
}

func TestCursorCLIAllowDoesNotReplaceAnObstructingFile(t *testing.T) {
	repo := t.TempDir()
	blocked := filepath.Join(repo, ".cursor")
	const before = "not a directory\n"
	if err := os.WriteFile(blocked, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "could not write") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(blocked, "cli.json")) {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(blocked); readErr != nil || string(got) != before {
		t.Fatalf("obstructing file changed: %q %v", got, readErr)
	}
}

func TestCursorRunsTheNamedModelInTheScratchRepository(t *testing.T) {
	spec := liveClients[integrate.Cursor]
	args := spec.args(spec.model, "prompt")
	want := []string{"-p", "--trust", "--model", "auto", "prompt"}
	if strings.Join(args, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", args)
	}
}

func TestLiveCursorPermissionStaysInsideTheScratchRepo(t *testing.T) {
	orig := cursorEnableProject
	t.Cleanup(func() { cursorEnableProject = orig })
	var approvedServer string
	var problems []string
	cursorEnableProject = func(_ context.Context, repo, binary, dataDir, configDir, serverName, command, hubURL, tokenFile string, env []string) error {
		approvedServer = serverName
		if binary == "" || !pathInside(repo, dataDir) {
			problems = append(problems, "enable binary "+binary+" data "+dataDir+" repo "+repo)
		}
		if filepath.Base(configDir) != cursorConfigDirName || filepath.Dir(configDir) != filepath.Dir(repo) || pathInside(repo, configDir) {
			problems = append(problems, "config dir "+configDir+" repo "+repo)
		}
		raw, err := os.ReadFile(filepath.Join(repo, ".cursor", "mcp.json"))
		if err != nil {
			problems = append(problems, err.Error())
			return nil
		}
		var doc struct {
			MCPServers map[string]cursorServer `json:"mcpServers"`
		}
		if err := json.Unmarshal(raw, &doc); err != nil {
			problems = append(problems, err.Error())
			return nil
		}
		iris := doc.MCPServers[serverName]
		if len(doc.MCPServers) != 1 || iris.Command == "" || command != iris.Command || hubURL != iris.Env["IRIS_HUB_URL"] || tokenFile != iris.Env["IRIS_TOKEN_FILE"] || strings.Join(iris.Args, " ") != "mcp --client cursor" || len(iris.Env) != 2 || iris.Env["IRIS_HUB_URL"] == "" || iris.Env["IRIS_TOKEN_FILE"] == "" {
			problems = append(problems, "project server command "+iris.Command+" args "+strings.Join(iris.Args, " "))
		}
		joined := strings.Join(env, "\n")
		if !strings.Contains(joined, "CURSOR_DATA_DIR="+dataDir) || !strings.Contains(joined, "CURSOR_CONFIG_DIR="+configDir) || !strings.Contains(joined, "IRIS_HUB_URL="+iris.Env["IRIS_HUB_URL"]) || !strings.Contains(joined, "IRIS_TOKEN_FILE="+iris.Env["IRIS_TOKEN_FILE"]) {
			problems = append(problems, "client environment lost the scratch hub: "+joined)
		}
		info, err := os.Stat(dataDir)
		if err != nil || !info.IsDir() {
			problems = append(problems, "data dir missing")
		}
		return nil
	}
	for _, tc := range []struct {
		name, client string
		present      bool
	}{
		{name: "cursor", client: integrate.Cursor, present: true},
		{name: "claude", client: integrate.Claude, present: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			problems = nil
			approvedServer = ""
			work, tmp := liveScratchParent(t)
			report := filepath.Join(work, "report")
			t.Setenv("IRIS_FAKE_CURSOR_REPORT", report)
			t.Setenv("IRIS_FAKE_LIVE_NAME", tc.client)
			plan := fakePlan(t, "full")
			plan.Client = tc.client
			res := RunLive(context.Background(), LiveOptions{Timeout: time.Minute}, plan)
			if !res.OK() {
				t.Fatalf("%+v", res)
			}
			if len(problems) != 0 {
				t.Fatal(problems)
			}
			body, cwd, present := readCursorReport(t, report)
			if present != tc.present {
				t.Fatalf("present %v, report body %q cwd %s", present, body, cwd)
			}
			if !pathInside(tmp, cwd) {
				t.Fatalf("client cwd %s is outside the temp dir %s", cwd, tmp)
			}
			wantCLI := strings.Replace(wantCursorCLI, testCursorServerName, approvedServer, 1)
			if tc.present && (body != wantCLI || !pathInside(cwd, filepath.Join(cwd, ".cursor", "cli.json"))) {
				t.Fatalf("body %q cwd %s", body, cwd)
			}
			if tc.present {
				raw, err := os.ReadFile(report)
				if err != nil {
					t.Fatal(err)
				}
				text := string(raw)
				i := strings.LastIndex(text, "\nbound ")
				if i < 0 || !strings.HasPrefix(text[i+1:], "bound http://") || strings.HasPrefix(text[i+1:], "bound http://127.0.0.1:1\n") || !strings.Contains(text, "ignored http://127.0.0.1:1\n") {
					t.Fatalf("MCP call did not use the project env:\n%s", text)
				}
			}
			wantServer := ""
			if tc.present {
				wantServer = "iris-doctor-" + strings.TrimSuffix(path.Base(res.Marker), ".git")
			}
			if approvedServer != wantServer {
				t.Fatalf("approved server %q, want %q", approvedServer, wantServer)
			}
			left, err := os.ReadDir(tmp)
			if err != nil || len(left) != 0 {
				t.Fatalf("scratch temp left %v err %v", left, err)
			}
		})
	}
}

func TestLiveCursorRefusesAnExistingPermissionFile(t *testing.T) {
	work, _ := liveScratchParent(t)
	const before = "{\"keep\":true}\n"
	kept := filepath.Join(work, "kept.json")
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		prepare: func(repo string) {
			path := filepath.Join(repo, ".cursor", "cli.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(path, kept); err != nil {
				t.Fatal(err)
			}
		},
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, LivePlan{Client: integrate.Cursor, Binary: "cursor-agent", Model: "auto"})
	if ran || res.HookFired || res.ClaimReached || res.ToolsAnswered || res.FileEdited {
		t.Fatalf("cursor-agent ran: %+v", res)
	}
	if !strings.Contains(res.Detail, "already exists") || !strings.Contains(res.Detail, "left alone") || !strings.Contains(res.Detail, "cursor-agent was not run") || !strings.Contains(res.Detail, filepath.Join(".cursor", "cli.json")) {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(res.Detail, "could not write") || strings.Contains(res.Detail, "client failed") || strings.Contains(res.Detail, "client output") || strings.Contains(res.Detail, "scratch hub") {
		t.Fatalf("refusal was not the whole result: %q", res.Detail)
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != before {
		t.Fatalf("existing cli.json changed: %q %v", got, err)
	}
}

func liveScratchParent(t *testing.T) (work, tmp string) {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work = resolved
	tmp = filepath.Join(work, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, tmp)
	}
	return work, tmp
}

func readCursorReport(t *testing.T, path string) (body, cwd string, present bool) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if rest, ok := strings.CutPrefix(string(raw), "absent\n"); ok {
		return "", strings.TrimSuffix(rest, "\n"), false
	}
	body, rest, ok := strings.Cut(string(raw), "\n--\n")
	if !ok {
		t.Fatalf("report %q", raw)
	}
	cwd, _, _ = strings.Cut(rest, "\n--\n")
	return body, strings.TrimSuffix(cwd, "\n"), true
}

func pathInside(parent, child string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

func TestCursorRefusesASymlinkedCursorDirectory(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkTo(t, outside, filepath.Join(repo, ".cursor"))
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "symlink") || !strings.Contains(err.Error(), "left alone") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, ".cursor")) {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(outside, "cli.json")); !os.IsNotExist(statErr) {
		t.Fatalf("wrote through the directory symlink: %v", statErr)
	}
	if got, readErr := os.ReadFile(filepath.Join(outside, "keep.txt")); readErr != nil || string(got) != "keep\n" {
		t.Fatalf("symlink target changed: %q %v", got, readErr)
	}
}

func TestCursorLiveFilesPointTheProjectServerAtTheScratchHub(t *testing.T) {
	repo := t.TempDir()
	command := "/opt/iris bin\"quote"
	hub := "http://127.0.0.1:9/scratch"
	token := filepath.Join(repo, "hub token")
	if err := cursorLiveFiles(repo, testCursorServerName, command, hub, token, nil); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(filepath.Join(repo, ".cursor", "mcp.json"))
	if err != nil {
		t.Fatal(err)
	}
	var doc struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Args    []string          `json:"args"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.MCPServers) != 1 {
		t.Fatalf("servers %#v", doc.MCPServers)
	}
	iris := doc.MCPServers[testCursorServerName]
	if iris.Command != command || strings.Join(iris.Args, "\n") != "mcp\n--client\ncursor" || len(iris.Env) != 2 || iris.Env["IRIS_HUB_URL"] != hub || iris.Env["IRIS_TOKEN_FILE"] != token {
		t.Fatalf("%+v", iris)
	}
	cli, err := os.ReadFile(filepath.Join(repo, ".cursor", "cli.json"))
	if err != nil || string(cli) != wantCursorCLI {
		t.Fatalf("cli %q %v", cli, err)
	}
	info, err := os.Stat(filepath.Join(repo, cursorDataDir))
	if err != nil || !info.IsDir() {
		t.Fatalf("data dir %v %v", info, err)
	}
	if !pathInside(repo, filepath.Join(repo, ".cursor", "mcp.json")) || !pathInside(repo, filepath.Join(repo, cursorDataDir)) {
		t.Fatal("scratch files escaped the repo")
	}
}

func TestCursorLiveFilesLeaveAnExistingMCPConfig(t *testing.T) {
	repo := t.TempDir()
	path := filepath.Join(repo, ".cursor", "mcp.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	const before = "{\"mcpServers\":{\"iris\":{\"command\":\"other\"}}}\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "left alone") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != before {
		t.Fatalf("mcp.json changed: %q %v", got, readErr)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "cli.json")); !os.IsNotExist(statErr) {
		t.Fatalf("cli.json was written beside an existing mcp.json: %v", statErr)
	}
}

func TestCursorRefusesASymlinkedDataDirectory(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	outside := filepath.Join(root, "outside")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(outside, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(outside, "keep.txt"), []byte("keep\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	symlinkTo(t, outside, filepath.Join(repo, cursorDataDir))
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "symlink") || !strings.Contains(err.Error(), "left alone") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, cursorDataDir)) {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(outside, "mcp-approvals.json")); !os.IsNotExist(statErr) {
		t.Fatalf("wrote through the data symlink: %v", statErr)
	}
	if got, readErr := os.ReadFile(filepath.Join(outside, "keep.txt")); readErr != nil || string(got) != "keep\n" {
		t.Fatalf("symlink target changed: %q %v", got, readErr)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "cli.json")); !os.IsNotExist(statErr) {
		t.Fatalf("cli.json written after the data directory was refused: %v", statErr)
	}
}

func TestCursorRefusesAFileInPlaceOfTheDataDirectory(t *testing.T) {
	repo := t.TempDir()
	path := filepath.Join(repo, cursorDataDir)
	const before = "keep\n"
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "could not write") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), "not a directory") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != before {
		t.Fatalf("data path changed: %q %v", got, readErr)
	}
}

func TestCursorOwnerOnlyProtectsTheDirectoryBeforeTheFile(t *testing.T) {
	orig := cursorOwnerOnly
	t.Cleanup(func() { cursorOwnerOnly = orig })
	var order []string
	cursorOwnerOnly = func(path string) error {
		if _, err := os.Lstat(filepath.Join(path, "cli.json")); err == nil {
			t.Errorf("cli.json existed when protecting %s", path)
		}
		if _, err := os.Lstat(filepath.Join(path, "mcp.json")); err == nil {
			t.Errorf("mcp.json existed when protecting %s", path)
		}
		order = append(order, path)
		return orig(path)
	}
	repo := t.TempDir()
	if err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil); err != nil {
		t.Fatal(err)
	}
	if strings.Join(order, "\n") != filepath.Join(repo, ".cursor")+"\n"+filepath.Join(repo, cursorDataDir) {
		t.Fatalf("protected %q", order)
	}
}

func TestCursorOwnerOnlyFailureWritesNothing(t *testing.T) {
	orig := cursorOwnerOnly
	t.Cleanup(func() { cursorOwnerOnly = orig })
	cursorOwnerOnly = func(string) error { return errors.New("dacl") }
	repo := t.TempDir()
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "dacl") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, ".cursor")) {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "cli.json")); !os.IsNotExist(statErr) {
		t.Fatalf("cli.json written after OwnerOnly failed: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "mcp.json")); !os.IsNotExist(statErr) {
		t.Fatalf("mcp.json written after OwnerOnly failed: %v", statErr)
	}
}

func TestCursorWriteFailureLeavesNoPermissionFile(t *testing.T) {
	orig := cursorWriteBody
	t.Cleanup(func() { cursorWriteBody = orig })
	n := 0
	cursorWriteBody = func(f *os.File, body []byte) error {
		n++
		if n == 2 {
			return errors.New("short write")
		}
		_, err := f.Write(body)
		return err
	}
	repo := t.TempDir()
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "short write") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, ".cursor", "mcp.json")) {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "cli.json")); !os.IsNotExist(statErr) {
		t.Fatalf("partial cli.json left behind: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "mcp.json")); !os.IsNotExist(statErr) {
		t.Fatalf("partial mcp.json left behind: %v", statErr)
	}
}

func TestCursorAllowRefusesARepoThatIsNotADirectory(t *testing.T) {
	repo := filepath.Join(t.TempDir(), "file")
	const before = "x\n"
	if err := os.WriteFile(repo, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "could not write") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, ".cursor", "cli.json")) {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(repo); readErr != nil || string(got) != before {
		t.Fatalf("file changed: %q %v", got, readErr)
	}
}

func TestCursorEnableRecordsTheScratchDirectoryOnly(t *testing.T) {
	repo := t.TempDir()
	const command, hub, token = "/opt/iris", "http://127.0.0.1:9", "/tmp/token"
	if err := cursorLiveFiles(repo, testCursorServerName, command, hub, token, nil); err != nil {
		t.Fatal(err)
	}
	data := filepath.Join(repo, cursorDataDir)
	report := filepath.Join(repo, "report")
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	config := filepath.Join(repo, "cli-config")
	if err := os.Mkdir(config, 0o700); err != nil {
		t.Fatal(err)
	}
	env := setEnv(os.Environ(), "IRIS_FAKE_CURSOR_ENABLE", "1")
	env = setEnv(env, "IRIS_FAKE_CURSOR_ENABLE_REPORT", report)
	env = setEnv(env, "CURSOR_DATA_DIR", filepath.Join(repo, "wrong"))
	env = setEnv(env, "CURSOR_CONFIG_DIR", filepath.Join(repo, "wrong-config"))
	if err := runCursorEnable(context.Background(), repo, exe, data, config, testCursorServerName, command, hub, token, env); err != nil {
		t.Fatal(err)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	args, rest, ok := strings.Cut(string(raw), "\n--\n")
	if !ok || args != "mcp\nenable\n"+testCursorServerName {
		t.Fatalf("args %q", raw)
	}
	cwd, rest, ok := strings.Cut(rest, "\n--\n")
	dataDir, configDir, ok2 := strings.Cut(rest, "\n--\n")
	gotCwd, cwdErr := filepath.EvalSymlinks(cwd)
	wantCwd, wantErr := filepath.EvalSymlinks(repo)
	gotData, dataErr := filepath.EvalSymlinks(dataDir)
	wantData, wantDataErr := filepath.EvalSymlinks(data)
	gotConfig, configErr := filepath.EvalSymlinks(strings.TrimSuffix(configDir, "\n"))
	wantConfig, wantConfigErr := filepath.EvalSymlinks(config)
	if !ok || !ok2 || cwdErr != nil || wantErr != nil || dataErr != nil || wantDataErr != nil || configErr != nil || wantConfigErr != nil || gotCwd != wantCwd || gotData != wantData || gotConfig != wantConfig {
		t.Fatalf("cwd/data/config %q (%v %v %v %v %v %v)", raw, cwdErr, wantErr, dataErr, wantDataErr, configErr, wantConfigErr)
	}
	if strings.Contains(string(raw), "--approve-mcps") || strings.Contains(string(raw), "--force") {
		t.Fatalf("approval bypassed trust: %s", raw)
	}
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	slug := cursorProjectSlug(projectRoot)
	id := cursorApprovalID(projectRoot, testCursorServerName, command, hub, token)
	approval, err := os.ReadFile(filepath.Join(data, "projects", slug, "mcp-approvals.json"))
	if err != nil || !strings.Contains(string(approval), id) {
		t.Fatalf("approval %q %v", approval, err)
	}
	if _, statErr := os.Lstat(filepath.Join(data, "projects", "fake")); !os.IsNotExist(statErr) {
		t.Fatalf("approval written for a project that is not the scratch repository: %v", statErr)
	}
}

func TestLiveCursorDoesNotStartWhenApprovalFails(t *testing.T) {
	work, _ := liveScratchParent(t)
	report := filepath.Join(work, "enable-report")
	t.Setenv("IRIS_FAKE_CURSOR_ENABLE", "1")
	t.Setenv("IRIS_FAKE_CURSOR_ENABLE_EXIT", "4")
	t.Setenv("IRIS_FAKE_CURSOR_ENABLE_REPORT", report)
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, LivePlan{Client: integrate.Cursor, Binary: exe, Model: "auto"})
	if ran || res.HookFired || res.ClaimReached || res.ToolsAnswered || res.FileEdited {
		t.Fatalf("cursor-agent ran: %+v", res)
	}
	if !strings.Contains(res.Detail, "could not approve") || !strings.Contains(res.Detail, "cursor-agent was not run") {
		t.Fatalf("%+v", res)
	}
	raw, err := os.ReadFile(report)
	if err != nil {
		t.Fatal(err)
	}
	args, rest, ok := strings.Cut(string(raw), "\n--\n")
	wantServer := "iris-doctor-" + strings.TrimSuffix(path.Base(res.Marker), ".git")
	if !ok || args != "mcp\nenable\n"+wantServer {
		t.Fatalf("args %q", raw)
	}
	cwd, rest, ok := strings.Cut(rest, "\n--\n")
	dataDir, configDir, ok2 := strings.Cut(rest, "\n--\n")
	configDir = strings.TrimSuffix(configDir, "\n")
	if !ok || !ok2 || filepath.Join(cwd, cursorDataDir) != dataDir || !pathInside(cwd, dataDir) || filepath.Base(configDir) != cursorConfigDirName || !pathInside(filepath.Dir(cwd), configDir) || pathInside(cwd, configDir) {
		t.Fatalf("approval directory %q", raw)
	}
}

func TestLiveCursorDoesNotStartWhenIrisCannotBeFound(t *testing.T) {
	orig := cursorIrisPath
	t.Cleanup(func() { cursorIrisPath = orig })
	cursorIrisPath = func() (string, error) { return "", errors.New("no exe") }
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, LivePlan{Client: integrate.Cursor, Binary: "cursor-agent", Model: "auto"})
	if ran || res.HookFired || res.ToolsAnswered {
		t.Fatalf("cursor-agent ran: %+v", res)
	}
	if !strings.Contains(res.Detail, "could not find the iris binary") || !strings.Contains(res.Detail, "cursor-agent was not run") || !strings.Contains(res.Detail, "no exe") {
		t.Fatal(res.Detail)
	}
}

func TestCursorExclusiveCreateDoesNotTruncate(t *testing.T) {
	repo := t.TempDir()
	root, err := os.OpenRoot(repo)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = root.Close() })
	const before = "keep the existing bytes\n"
	path := filepath.Join(repo, "cli.json")
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err = writeExclusive(root, "cli.json", []byte("truncated\n"))
	if err == nil || !errors.Is(err, os.ErrExist) {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != before {
		t.Fatalf("existing file changed: %q %v", got, readErr)
	}
}

func TestCursorReportsTheDirectoryItCannotCreate(t *testing.T) {
	orig := cursorMkdir
	t.Cleanup(func() { cursorMkdir = orig })
	repo := t.TempDir()
	cursorMkdir = func(*os.Root, string) error { return errors.New("mkdir refused") }
	err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "mkdir refused") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, ".cursor", "cli.json")) {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor")); !os.IsNotExist(statErr) {
		t.Fatalf("directory created after mkdir failed: %v", statErr)
	}

	cursorMkdir = func(root *os.Root, name string) error {
		if name == cursorDataDir {
			return errors.New("data dir refused")
		}
		return orig(root, name)
	}
	err = cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", nil)
	if err == nil || !strings.Contains(err.Error(), "data dir refused") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(repo, cursorDataDir)) || strings.Contains(err.Error(), "cli.json") {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "cli.json")); !os.IsNotExist(statErr) {
		t.Fatalf("cli.json written when the data directory was refused: %v", statErr)
	}
	if _, statErr := os.Lstat(filepath.Join(repo, ".cursor", "mcp.json")); !os.IsNotExist(statErr) {
		t.Fatalf("mcp.json written when the data directory was refused: %v", statErr)
	}
}

func TestCursorProjectApprovalRequiresTheScratchFile(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	if err := cursorProjectApproval(filepath.Join(data, "missing"), repo, testCursorServerName, command, hub, token); err == nil || !strings.Contains(err.Error(), "not in the scratch data directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	id := cursorApprovalID(projectRoot, testCursorServerName, command, hub, token)
	writeApproval(t, data, filepath.Join("projects", "other-project", "mcp-approvals.json"), "[\""+id+"\"]\n")
	if err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token); err == nil || !strings.Contains(err.Error(), "not in the scratch data directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	writeApproval(t, data, rel, "{}\n")
	if err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token); err == nil || !strings.Contains(err.Error(), "not a list of ids") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	writeApproval(t, data, rel, "[\"iris-0123456789abcdef\"]\n")
	if err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token); err == nil || !strings.Contains(err.Error(), "does not match") || !strings.Contains(err.Error(), "cursor-agent was not run") || strings.Contains(err.Error(), "not in the scratch data directory") {
		t.Fatal(err)
	}
	writeApproval(t, data, rel, "[\""+id+"\",\"other-1\"]\n")
	if err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token); err != nil {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalIgnoresALinkedFile(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	outside := filepath.Join(t.TempDir(), "outside.json")
	if err := os.WriteFile(outside, []byte("[\"iris-0123456789abcdef\"]\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(data, rel)
	if err := os.MkdirAll(filepath.Dir(link), 0o700); err != nil {
		t.Fatal(err)
	}
	symlinkTo(t, outside, link)
	err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	if err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "cursor-agent was not run") || strings.Contains(err.Error(), "not in the scratch data directory") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(outside); readErr != nil || string(got) != "[\"iris-0123456789abcdef\"]\n" {
		t.Fatalf("linked file changed: %q %v", got, readErr)
	}
}

func TestCursorEnableRejectsSuccessWithoutAProjectApproval(t *testing.T) {
	repo := t.TempDir()
	data := filepath.Join(repo, cursorDataDir)
	config := filepath.Join(repo, "config")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(config, 0o700); err != nil {
		t.Fatal(err)
	}
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	env := setEnv(os.Environ(), "IRIS_FAKE_CURSOR_ENABLE", "1")
	env = setEnv(env, "IRIS_FAKE_CURSOR_ENABLE_NO_APPROVAL", "1")
	err = runCursorEnable(context.Background(), repo, exe, data, config, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", env)
	if err == nil || !strings.Contains(err.Error(), "not in the scratch data directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

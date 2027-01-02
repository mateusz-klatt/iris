package doctor

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

// TestMain lets the test binary stand in for a client. RunLive starts it as
// it would start claude, so the process, its directory and its environment are
// the real ones; only the client's behaviour is scripted.
func TestMain(m *testing.M) {
	if version := os.Getenv("IRIS_FAKE_CURSOR_VERSION"); version != "" && len(os.Args) == 2 && os.Args[1] == "--version" {
		fmt.Println(version)
		os.Exit(0)
	}
	if os.Getenv("IRIS_FAKE_CURSOR_ENABLE") == "1" {
		os.Exit(fakeCursorEnable())
	}
	if mode := os.Getenv("IRIS_FAKE_LIVE_CLIENT"); mode != "" {
		os.Exit(fakeLiveClient(mode, os.Args[1:]))
	}
	dir, err := os.MkdirTemp("", "iris-test-home")
	if err != nil {
		panic(err)
	}
	// Suites must not read the developer's cli-config.json. A test that needs
	// a fixture replaces this and puts it back.
	cursorUserConfigPath = func() (string, error) {
		return filepath.Join(dir, "missing-cli-config.json"), nil
	}
	restore := config.SetPinnedForTest(filepath.Join(dir, "pinned-iris"))
	code := m.Run()
	restore()
	integrate.CleanupFake()
	integrate.CleanupTestDir(dir, "iris-test-home")
	os.Exit(code)
}

var nonceInPrompt = regexp.MustCompile(`containing exactly ([0-9a-f]+) to`)
var cursorServerInPrompt = regexp.MustCompile(`call the whoami tool of the MCP server named (iris-doctor-[0-9a-f]{24}) and`)

// fakeLiveClient does what a hooked client does on the live prompt: its hook
// registers the session and claims the file, its MCP server returns the
// repository id, and the model writes the line and repeats the id.
func fakeLiveClient(mode string, args []string) int {
	cwd, _ := os.Getwd()
	if report := os.Getenv("IRIS_FAKE_CURSOR_REPORT"); report != "" {
		if err := reportCursorCLI(report, cwd); err != nil {
			fmt.Print(err)
			return 14
		}
	}
	if mode == "fail" {
		fmt.Print("the model is not available")
		return 3
	}
	if mode == "sleep" {
		time.Sleep(time.Minute)
		return 0
	}
	if mode == "holdout" {
		return holdStdout(os.Getenv("IRIS_FAKE_HOLDOUT_PID"))
	}
	nonce := nonceInPrompt.FindStringSubmatch(strings.Join(args, " "))
	if nonce == nil {
		fmt.Print("no nonce in ", args)
		return 4
	}
	if mode != "nohook" {
		ctx := context.Background()
		cfg := hubclient.NewConfig()
		hub := &hubclient.Client{Config: cfg}
		host, err := cfg.EffectiveHost(nil)
		if err != nil {
			fmt.Print(err)
			return 5
		}
		repo, err := gitinfo.Find(cwd)
		if err != nil {
			fmt.Print(err)
			return 5
		}
		if mode == "foreign" {
			repo.RemoteURL = "https://example.invalid/somebody-else.git"
		}
		// Grok also loads Claude's hooks, so the session is not Grok's own.
		client := "claude"
		if name := os.Getenv("IRIS_FAKE_LIVE_NAME"); name != "" {
			client = name
		}
		if mode == "otherclient" {
			client = "grok"
		}
		source := "hook"
		if s, ok := os.LookupEnv("IRIS_FAKE_LIVE_SOURCE"); ok {
			source = s
		}
		register := func(session string) hubclient.SessionResponse {
			resp, err := hub.RegisterSession(ctx, hubclient.SessionRequest{CommonDir: repo.CommonDir, Client: client, SessionID: session, Host: host, CWD: cwd, Worktree: repo.Worktree, RemoteURL: repo.RemoteURL, Source: source})
			if err != nil {
				fmt.Print(err)
				os.Exit(6)
			}
			return resp
		}
		if mode == "held" {
			// Another session holds the file, so the pre-edit claim is refused.
			other := register("fake-other")
			if err := hub.Do(ctx, "POST", "/v1/claims", map[string]any{"execution_id": other.ExecutionID, "generation": other.Generation, "kind": "exact", "path": scratchFile, "key": "fake-held"}, nil); err != nil {
				fmt.Print(err)
				return 7
			}
		}
		// A refused request proves nothing and must not count.
		_, _ = hub.Touch(ctx, hubclient.TouchRequest{ExecutionID: "ex_unknown", Paths: []string{scratchFile}})
		own := register("fake-session")
		if source == "hook" {
			if _, err := hub.Touch(ctx, hubclient.TouchRequest{ExecutionID: own.ExecutionID, Generation: own.Generation, ToolCallID: "t1", Paths: []string{"other.txt", scratchFile}}); err != nil {
				fmt.Print(err)
				return 8
			}
		}
		switch mode {
		case "nomcp":
		case "echo":
			// The handle from the hook's session context, echoed with no MCP call behind it.
			fmt.Println("execution_id:", own.ExecutionID)
		default:
			// What the Iris whoami tool does: bind with the handle and report the binding.
			// Cursor does not pass the process environment to the MCP server. The
			// project file is the only source, so a poisoned process variable must
			// not be the one that reaches the hub.
			mcp := hub
			if client == integrate.Cursor {
				server := cursorServerInPrompt.FindStringSubmatch(strings.Join(args, " "))
				if server == nil {
					fmt.Print("no scratch MCP server named in the prompt")
					return 12
				}
				hubURL, tokenFile, err := cursorProjectHub(cwd, server[1])
				if err != nil {
					fmt.Print(err)
					return 12
				}
				const ignored = "http://127.0.0.1:1"
				if err := os.Setenv("IRIS_HUB_URL", ignored); err != nil {
					fmt.Print(err)
					return 12
				}
				if err := os.Setenv("IRIS_TOKEN_FILE", filepath.Join(cwd, "not-the-project-token")); err != nil {
					fmt.Print(err)
					return 12
				}
				if report := os.Getenv("IRIS_FAKE_CURSOR_REPORT"); report != "" {
					f, err := os.OpenFile(report, os.O_APPEND|os.O_WRONLY, 0)
					if err != nil {
						fmt.Print(err)
						return 12
					}
					_, err = fmt.Fprintf(f, "--\nbound %s\nignored %s\n", hubURL, ignored)
					_ = f.Close()
					if err != nil {
						fmt.Print(err)
						return 12
					}
				}
				mcp = &hubclient.Client{Config: hubclient.EnvConfig{Getenv: func(key string) string {
					switch key {
					case "IRIS_HUB_URL":
						return hubURL
					case "IRIS_TOKEN_FILE":
						return tokenFile
					default:
						return ""
					}
				}}.Load()}
			}
			var bound struct {
				RepositoryID string `json:"repository_id"`
			}
			if err := mcp.Do(ctx, "POST", "/v1/bind", map[string]any{"client": client, "host": host, "cwd": cwd, "execution": own.ExecutionID}, &bound); err != nil {
				fmt.Print(err)
				return 11
			}
			fmt.Println("repository_id:", bound.RepositoryID)
		}
	}
	if config := os.Getenv("IRIS_FAKE_CODEX_CONFIG"); config != "" {
		// Codex trusts every directory it runs in, in the user's config.toml.
		raw, _ := os.ReadFile(config)
		raw = append(raw, "\n[projects."+integrate.TOMLString(cwd)+"]\ntrust_level = \"trusted\"\n"...)
		raw = append(raw, os.Getenv("IRIS_FAKE_CODEX_EXTRA")...)
		if err := os.WriteFile(config, raw, 0o600); err != nil {
			fmt.Print(err)
			return 10
		}
	}
	old, _ := os.ReadFile(filepath.Join(cwd, scratchFile))
	if err := os.WriteFile(filepath.Join(cwd, scratchFile), append(old, nonce[1]+"\n"...), 0o600); err != nil {
		fmt.Print(err)
		return 9
	}
	return 0
}

// reportCursorCLI records the permission file the client saw. The scratch
// directory is removed before the test can read it.
func reportCursorCLI(report, cwd string) error {
	body, err := os.ReadFile(filepath.Join(cwd, ".cursor", "cli.json"))
	text := "absent\n" + cwd + "\n"
	if err == nil {
		text = string(body) + "\n--\n" + cwd + "\n"
	} else if !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return os.WriteFile(report, []byte(text), 0o600)
}

func fakeCursorEnable() int {
	if os.Getenv("IRIS_FAKE_CURSOR_ENABLE_SLEEP") == "1" {
		time.Sleep(time.Minute)
		return 0
	}
	if os.Getenv("IRIS_FAKE_CURSOR_ENABLE_HOLDOUT") == "1" {
		return holdStdout(os.Getenv("IRIS_FAKE_HOLDOUT_PID"))
	}
	report := os.Getenv("IRIS_FAKE_CURSOR_ENABLE_REPORT")
	cwd, _ := os.Getwd()
	text := strings.Join(os.Args[1:], "\n") + "\n--\n" + cwd + "\n--\n" + os.Getenv("CURSOR_DATA_DIR") + "\n--\n" + os.Getenv("CURSOR_CONFIG_DIR") + "\n"
	if strings.Contains(text, "--approve-mcps") || strings.Contains(text, "--force") {
		fmt.Fprint(os.Stderr, "trust bypass")
		return 9
	}
	if report != "" {
		if err := os.WriteFile(report, []byte(text), 0o600); err != nil {
			fmt.Fprint(os.Stderr, err)
			return 8
		}
	}
	code := 0
	if raw := os.Getenv("IRIS_FAKE_CURSOR_ENABLE_EXIT"); raw != "" {
		n, err := strconv.Atoi(raw)
		if err != nil {
			return 7
		}
		code = n
	}
	if code == 0 && os.Getenv("IRIS_FAKE_CURSOR_ENABLE_NO_APPROVAL") != "1" {
		if len(os.Args) != 4 || os.Args[1] != "mcp" || os.Args[2] != "enable" {
			fmt.Fprint(os.Stderr, "expected mcp enable <server>")
			return 8
		}
		if err := writeFakeApproval(os.Getenv("CURSOR_DATA_DIR"), os.Args[3]); err != nil {
			fmt.Fprint(os.Stderr, err)
			return 8
		}
	}
	return code
}

// holdStdout exits immediately and leaves a child holding the output pipe.
// The child is the sleep mode, so a caller without WaitDelay waits out the minute.
func holdStdout(pidPath string) int {
	cmd := exec.Command(os.Args[0])
	env := make([]string, 0, len(os.Environ()))
	for _, kv := range os.Environ() {
		key, _, _ := strings.Cut(kv, "=")
		switch strings.ToUpper(key) {
		case "IRIS_FAKE_CURSOR_ENABLE", "IRIS_FAKE_CURSOR_ENABLE_HOLDOUT", "IRIS_FAKE_LIVE_CLIENT":
			continue
		}
		env = append(env, kv)
	}
	cmd.Env = append(env, "IRIS_FAKE_LIVE_CLIENT=sleep")
	cmd.Stdout = os.Stdout
	cmd.Stderr = os.Stderr
	if err := cmd.Start(); err != nil {
		fmt.Fprint(os.Stderr, err)
		return 15
	}
	if pidPath != "" {
		if err := os.WriteFile(pidPath, []byte(strconv.Itoa(cmd.Process.Pid)), 0o600); err != nil {
			fmt.Fprint(os.Stderr, err)
			return 16
		}
	}
	return 0
}

func writeFakeApproval(dataDir, serverName string) error {
	if dataDir == "" {
		return errors.New("no data dir")
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	raw, err := os.ReadFile(filepath.Join(cwd, ".cursor", "mcp.json"))
	if err != nil {
		return err
	}
	var doc struct {
		MCPServers map[string]struct {
			Command string            `json:"command"`
			Env     map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return err
	}
	srv := doc.MCPServers[serverName]
	if srv.Command == "" || srv.Env["IRIS_HUB_URL"] == "" || srv.Env["IRIS_TOKEN_FILE"] == "" {
		return errors.New("project mcp.json has no scratch iris server")
	}
	projectRoot, err := filepath.EvalSymlinks(cwd)
	if err != nil {
		return err
	}
	id := cursorApprovalID(projectRoot, serverName, srv.Command, srv.Env["IRIS_HUB_URL"], srv.Env["IRIS_TOKEN_FILE"])
	slug := cursorProjectSlug(projectRoot)
	path := filepath.Join(dataDir, "projects", slug, "mcp-approvals.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		return err
	}
	body, err := json.Marshal([]string{id})
	if err != nil {
		return err
	}
	return os.WriteFile(path, append(body, '\n'), 0o600)
}

// cursorProjectHub reads the scratch server selected by the prompt.
func cursorProjectHub(cwd, serverName string) (hubURL, tokenFile string, err error) {
	raw, err := os.ReadFile(filepath.Join(cwd, ".cursor", "mcp.json"))
	if err != nil {
		return "", "", err
	}
	var doc struct {
		MCPServers map[string]struct {
			Env map[string]string `json:"env"`
		} `json:"mcpServers"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		return "", "", err
	}
	env := doc.MCPServers[serverName].Env
	if env["IRIS_HUB_URL"] == "" || env["IRIS_TOKEN_FILE"] == "" {
		return "", "", errors.New("project mcp.json has no scratch hub env")
	}
	return env["IRIS_HUB_URL"], env["IRIS_TOKEN_FILE"], nil
}

func fakePlan(t *testing.T, mode string) LivePlan {
	t.Helper()
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_FAKE_LIVE_CLIENT", mode)
	return LivePlan{Client: integrate.Claude, Binary: exe, Model: "haiku"}
}

func fakeCursorPlan(t *testing.T) LivePlan {
	t.Helper()
	plan := fakePlan(t, "full")
	plan.Client, plan.Model = integrate.Cursor, "auto"
	t.Setenv("IRIS_FAKE_CURSOR_VERSION", testCursorVersion)
	t.Setenv("IRIS_FAKE_LIVE_NAME", integrate.Cursor)
	return plan
}

func TestLiveRunProvesEveryPart(t *testing.T) {
	// The configured hub must never be used: the client inherits these and they are replaced.
	t.Setenv("IRIS_HUB_URL", "http://127.0.0.1:1")
	t.Setenv("IRIS_EXECUTION", "ex_from_the_parent")
	res := RunLive(context.Background(), LiveOptions{Timeout: time.Minute}, fakePlan(t, "full"))
	if !res.OK() {
		t.Fatalf("%+v", res)
	}
	if !strings.HasPrefix(res.Marker, "https://example.invalid/iris-doctor-live/") {
		t.Fatal(res.Marker)
	}
	text := FormatLive([]LiveResult{res})
	for _, want := range []string{"claude (", "model haiku): ok", "hook fired: yes", "claim reached the hub: yes", "MCP tools answered: yes", "scratch file edited: yes"} {
		if !strings.Contains(text, want) {
			t.Fatalf("missing %q in\n%s", want, text)
		}
	}
}

func TestRecorderCountsGroupedTouchesInTheScratchRepository(t *testing.T) {
	for _, tc := range []struct {
		name, action string
		otherClient  bool
		otherRepo    bool
		claimed      bool
	}{
		{name: "allowed", action: "allow", claimed: true},
		{name: "denied", action: "deny"},
		{name: "other execution", action: "allow", otherClient: true},
		{name: "same filename in another repository", action: "allow", otherRepo: true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const marker = "https://example.invalid/iris-doctor-live/grouped.git"
			const host = "Scratch-Test"
			dir := t.TempDir()
			if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte(`{"host_id":"`+host+`"}`), 0o600); err != nil {
				t.Fatal(err)
			}
			ctx := t.Context()
			worktree, h, err := setupScratch(ctx, dir, marker)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(h.close)
			t.Setenv("IRIS_HUB_URL", h.url)
			t.Setenv("IRIS_TOKEN_FILE", h.tokenFile)
			client := &hubclient.Client{Config: hubclient.NewConfig()}
			register := func(name string) hubclient.SessionResponse {
				t.Helper()
				s, err := client.RegisterSession(ctx, hubclient.SessionRequest{
					Client: name, SessionID: name, Host: host, CWD: worktree, Worktree: worktree, RemoteURL: marker, Source: "hook",
				})
				if err != nil {
					t.Fatal(err)
				}
				return s
			}
			own := register(integrate.Claude)
			if !hubclient.FileClaimsCapable(own.Capabilities) {
				t.Fatalf("scratch hub capabilities %v lack file_claims", own.Capabilities)
			}
			execution := own
			if tc.otherClient || tc.action == "deny" {
				other := register(integrate.Grok)
				if tc.otherClient {
					execution = other
				} else {
					held, err := client.Touch(ctx, hubclient.TouchRequest{ExecutionID: other.ExecutionID, Generation: other.Generation, ToolCallID: "hold", Paths: []string{scratchFile}})
					if err != nil || held.Action != "allow" {
						t.Fatalf("holding the scratch file: %+v, %v", held, err)
					}
				}
			}
			groups := []hubclient.ClaimGroup{
				{Worktree: filepath.Join(worktree, "nested"), RemoteURL: "https://example.invalid/nested.git", Paths: []string{scratchFile}},
				{Worktree: worktree, RemoteURL: marker, Paths: []string{"other.txt"}},
			}
			if !tc.otherRepo {
				groups[1].Paths = append(groups[1].Paths, scratchFile)
			}
			out, err := client.TouchFiles(ctx, hubclient.TouchFilesRequest{
				ExecutionID: execution.ExecutionID, Generation: execution.Generation, ToolCallID: "edit", Groups: groups,
			})
			if err != nil || out.Action != tc.action {
				t.Fatalf("grouped touch: %+v, %v, want %s", out, err, tc.action)
			}
			seen := h.rec.snapshot(marker, integrate.Claude)
			if len(seen.executions) != 1 || seen.executions[0] != own.ExecutionID || seen.claimed != tc.claimed {
				t.Fatalf("observed %+v, want execution %s and claimed %v", seen, own.ExecutionID, tc.claimed)
			}
		})
	}
}

func TestLiveRunSaysWhichPartFailed(t *testing.T) {
	for _, tc := range []struct {
		mode                     string
		hook, claim, tools, edit bool
		detail                   string
	}{
		{mode: "nohook", edit: true, detail: "the hook used the configured hub"},
		{mode: "foreign", edit: true, detail: "the hook used the configured hub"},
		{mode: "otherclient", edit: true, detail: "the hook used the configured hub"},
		{mode: "nomcp", hook: true, claim: true, edit: true},
		// The execution id is in the hook's session context, so echoing it proves no MCP call (gap B7).
		{mode: "echo", hook: true, claim: true, edit: true},
		{mode: "held", hook: true, tools: true, edit: true},
		{mode: "fail", detail: "client failed: "},
	} {
		t.Run(tc.mode, func(t *testing.T) {
			res := RunLive(context.Background(), LiveOptions{Timeout: time.Minute}, fakePlan(t, tc.mode))
			if res.OK() || res.HookFired != tc.hook || res.ClaimReached != tc.claim || res.ToolsAnswered != tc.tools || res.FileEdited != tc.edit {
				t.Fatalf("%+v", res)
			}
			if !strings.Contains(res.Detail, tc.detail) {
				t.Fatalf("detail %q", res.Detail)
			}
			if tc.detail == "the hook used the configured hub" && (!strings.Contains(res.Detail, res.Marker) || !strings.Contains(res.Detail, "iris admin forget")) {
				t.Fatalf("no way to find stray records: %q", res.Detail)
			}
			// Whatever fact failed, a client that exited 0 shows what it did.
			if tc.mode != "fail" && !strings.Contains(res.Detail, "client output: ") {
				t.Fatalf("a client that exits 0 must show its output when a fact fails: %q", res.Detail)
			}
			if (tc.mode == "nomcp" || tc.mode == "echo") && !strings.HasPrefix(res.Detail, "client output: ") {
				t.Fatalf("MCP failed alone, so the output is the whole explanation: %q", res.Detail)
			}
			if tc.mode == "fail" && !strings.Contains(res.Detail, "the model is not available") {
				t.Fatalf("client output lost: %q", res.Detail)
			}
			if !strings.Contains(FormatLive([]LiveResult{res}), ": failed\n") {
				t.Fatal(FormatLive([]LiveResult{res}))
			}
		})
	}
}

func TestLiveRunKeepsToItsTimeout(t *testing.T) {
	start := time.Now()
	res := RunLive(context.Background(), LiveOptions{Timeout: 200 * time.Millisecond}, fakePlan(t, "sleep"))
	if !strings.Contains(res.Detail, "timed out after 200ms") || time.Since(start) > 30*time.Second {
		t.Fatalf("%+v", res)
	}
}

func TestLiveRunLeavesNothingBehind(t *testing.T) {
	tmp := t.TempDir()
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, tmp)
	}
	res := RunLive(context.Background(), LiveOptions{}, fakePlan(t, "full"))
	if !res.OK() {
		t.Fatalf("%+v", res)
	}
	left, err := os.ReadDir(tmp)
	if err != nil || len(left) != 0 {
		t.Fatalf("left %v err %v", left, err)
	}
}

func TestLiveRunReportsItsOwnSetupFailures(t *testing.T) {
	plan := LivePlan{Client: integrate.Claude, Binary: "claude"}
	never := func(context.Context, string, []string, string, []string) ([]byte, error) {
		t.Fatal("the client ran")
		return nil, nil
	}
	if res := RunLive(context.Background(), LiveOptions{Run: never}, LivePlan{Client: "unheard-of"}); !strings.Contains(res.Detail, "no live invocation") {
		t.Fatalf("%+v", res)
	}
	missing := filepath.Join(t.TempDir(), "missing")
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, missing)
	}
	if res := RunLive(context.Background(), LiveOptions{Run: never}, plan); res.Detail == "" {
		t.Fatalf("%+v", res)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, t.TempDir())
	}
	orig := listen
	defer func() { listen = orig }()
	listen = func(string, string) (net.Listener, error) { return nil, errors.New("refused") }
	if res := RunLive(context.Background(), LiveOptions{Run: never}, plan); res.Detail != "scratch setup: refused" {
		t.Fatalf("%+v", res)
	}
}

func TestScratchRepoAndHubReportWhatTheyCannotWrite(t *testing.T) {
	ctx := t.Context()
	const host, owner = "Scratch-Test", "fixture-owner"
	file := filepath.Join(t.TempDir(), "file")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, _, err := setupScratch(ctx, file, "x"); err == nil {
		t.Fatal("repository under a file")
	}
	root := t.TempDir()
	if err := os.MkdirAll(filepath.Join(root, ".git", "HEAD"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := scratchRepo(root, "x"); err == nil {
		t.Fatal("HEAD is a directory")
	}
	dir := t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, "hub.db"), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := startScratchHub(ctx, dir, host, owner); err == nil {
		t.Fatal("database is a directory")
	}
	dir = t.TempDir()
	if err := os.Mkdir(filepath.Join(dir, scratchTokenName), 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := startScratchHub(ctx, dir, host, owner); err == nil {
		t.Fatal("token is a directory")
	}
}

func TestScratchSetupRefusesMalformedProfileAndFailedEnrollment(t *testing.T) {
	ctx := t.Context()
	for _, profile := range []string{`{"host_id":`, `{"host_id":"bad host"}`} {
		dir := t.TempDir()
		if err := os.WriteFile(filepath.Join(dir, "client.json"), []byte(profile), 0o600); err != nil {
			t.Fatal(err)
		}
		if _, _, err := setupScratch(ctx, dir, "x"); err == nil {
			t.Fatalf("invalid scratch profile accepted: %s", profile)
		}
	}
	dir := t.TempDir()
	if _, err := startScratchHub(ctx, dir, "bad host", "fixture-owner"); err == nil {
		t.Fatal("invalid enrollment succeeded")
	}
	if _, err := os.Lstat(filepath.Join(dir, scratchTokenName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("failed enrollment left a token file: %v", err)
	}
}

func TestScratchHubUsesSeparateOwnerAndBoundClient(t *testing.T) {
	const host, owner = "Scratch-Test", "fixture-owner"
	h, err := startScratchHub(t.Context(), t.TempDir(), host, owner)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(h.close)
	client, err := config.Token(h.tokenFile)
	if err != nil || client == owner {
		t.Fatalf("scratch client does not have a separate private bearer: %v", err)
	}

	get := func(path, token string, want int) map[string]any {
		t.Helper()
		req, err := http.NewRequestWithContext(t.Context(), http.MethodGet, h.url+path, nil)
		if err != nil {
			t.Fatal(err)
		}
		req.Header.Set("Authorization", "Bearer "+token)
		resp, err := http.DefaultClient.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = resp.Body.Close() }()
		if resp.StatusCode != want {
			t.Fatalf("GET %s: %s, want %d", path, resp.Status, want)
		}
		var out map[string]any
		if err := json.NewDecoder(resp.Body).Decode(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	if got := get("/v1/status", owner, http.StatusOK); got["version"] == nil {
		t.Fatal("owner status is missing the authenticated build version")
	}
	if got := get("/v1/tokens", owner, http.StatusOK); got["host_token_mode"] != "enforced" {
		t.Fatal("scratch hub did not enforce host tokens")
	}
	get("/v1/tokens", client, http.StatusForbidden)
	if got := get("/v1/token-scope?host="+url.QueryEscape(host), client, http.StatusOK); got["scope"] != "bound" {
		t.Fatal("scratch client token is not bound to its exact host")
	}
	get("/v1/token-scope?host="+url.QueryEscape(strings.ToLower(host)), client, http.StatusUnauthorized)
}

func TestScratchRepoIsARepositoryOfItsOwn(t *testing.T) {
	root := t.TempDir()
	marker := "https://example.invalid/iris-doctor-live/abc.git"
	if err := scratchRepo(root, marker); err != nil {
		t.Fatal(err)
	}
	repo, err := gitinfo.Find(root)
	if err != nil {
		t.Fatal(err)
	}
	if repo.RemoteURL != marker || repo.RootCommit != "" || repo.Branch != "main" {
		t.Fatalf("%+v", repo)
	}
}

func TestLiveEnvReplacesTheHubAndDropsTheParentSessionAndEphemeralOptIn(t *testing.T) {
	env := liveEnv([]string{
		"PATH=/bin",
		"CODEX_HOME=/home/user/.codex",
		"COPILOT_HOME=/home/user/.copilot",
		"GROK_HOME=/home/user/.grok",
		"KIMI_CODE_HOME=/home/user/.kimi",
		"IRIS_HUB_URL=http://configured",
		"iris_token_file=/real",
		"IRIS_EPHEMERAL=1",
		"IRIS_EXECUTION=ex_parent",
		"CLAUDE_CODE_SESSION_ID=parent",
		"CODEX_THREAD_ID=thread-parent",
		"COPILOT_AGENT_SESSION_ID=p",
		"GROK_SESSION_ID=p",
		"CURSOR_CONVERSATION_ID=cursor-parent",
		"CURSOR_PROJECT_DIR=/outer/project",
		"cursor_version=2026.11.22",
		"ANTIGRAVITY_CONVERSATION_ID=agy-parent",
		"ANTIGRAVITY_LS_ADDRESS=localhost:41234",
		"antigravity_csrf_token=synthetic-outer-csrf",
		"ANTIGRAVITY_PROJECT_ID=outer-project",
	}, "http://127.0.0.1:9", "/tmp/t")
	want := []string{
		"PATH=/bin",
		"CODEX_HOME=/home/user/.codex",
		"COPILOT_HOME=/home/user/.copilot",
		"GROK_HOME=/home/user/.grok",
		"KIMI_CODE_HOME=/home/user/.kimi",
		"IRIS_HUB_URL=http://127.0.0.1:9",
		"IRIS_TOKEN_FILE=/tmp/t",
	}
	if strings.Join(env, "\n") != strings.Join(want, "\n") {
		t.Fatal(env)
	}
	replaced := setEnv(append(env, "CURSOR_DATA_DIR=/home/user/.cursor"), "CURSOR_DATA_DIR", "/scratch/.cursor-data")
	if strings.Join(replaced, "\n") != strings.Join(append(want, "CURSOR_DATA_DIR=/scratch/.cursor-data"), "\n") {
		t.Fatal(replaced)
	}
}

func TestLiveRunDropsOuterAntigravityAndCursorRuntimeVariables(t *testing.T) {
	outer := map[string]string{
		"ANTIGRAVITY_CONVERSATION_ID":      "3cf90815-dc4c-4655-8ced-ff505b21f5c8",
		"ANTIGRAVITY_ROOT_CONVERSATION_ID": "3cf90815-dc4c-4655-8ced-ff505b21f5c8",
		"ANTIGRAVITY_TRAJECTORY_ID":        "traj-parent",
		"ANTIGRAVITY_LS_ADDRESS":           "localhost:45123",
		"ANTIGRAVITY_CSRF_TOKEN":           "synthetic-outer-ls-csrf",
		"CURSOR_CONVERSATION_ID":           "cursor-conv-parent",
		"CURSOR_PROJECT_DIR":               "/outer/cursor/project",
		"CURSOR_VERSION":                   "2026.11.22",
		"CODEX_THREAD_ID":                  "codex-thread-parent",
	}
	for k, v := range outer {
		t.Setenv(k, v)
	}
	t.Setenv("CODEX_HOME", "/custom/codex-home")

	var childEnv []string
	plan := fakePlan(t, "full")
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		Run: func(ctx context.Context, dir string, env []string, name string, args []string) ([]byte, error) {
			childEnv = slices.Clone(env)
			return execLive(ctx, dir, env, name, args)
		},
	}, plan)
	if !res.OK() {
		t.Fatalf("RunLive failed: %+v", res)
	}
	for _, kv := range childEnv {
		k, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(k), "ANTIGRAVITY_") {
			t.Fatalf("outer Antigravity variable %q leaked into child env", k)
		}
		if _, leaked := outer[strings.ToUpper(k)]; leaked {
			t.Fatalf("outer parent session variable %q leaked into child env", k)
		}
	}
	if !slices.Contains(childEnv, "CODEX_HOME=/custom/codex-home") {
		t.Fatalf("child env dropped CODEX_HOME: %v", childEnv)
	}
}

func TestLiveRunIsolatesOnlyTheWindowsCursorExecutor(t *testing.T) {
	orig := cursorEnableProject
	t.Cleanup(func() { cursorEnableProject = orig })
	var enableEnv []string
	cursorEnableProject = func(_ context.Context, _, _, _, _, _, _, _, _ string, env []string) error {
		enableEnv = env
		return nil
	}
	hinted := func(env []string, key, value string, isolated bool) bool {
		return slices.ContainsFunc(env, func(kv string) bool {
			k, v, _ := strings.Cut(kv, "=")
			return strings.EqualFold(k, key) && (isolated || v == value)
		})
	}
	for _, tc := range []struct {
		client, goos string
		isolated     bool
	}{
		{integrate.Cursor, "windows", true},
		{integrate.Cursor, "linux", false},
		{integrate.Claude, "windows", false},
	} {
		t.Run(tc.client+"/"+tc.goos, func(t *testing.T) {
			hints := map[string]string{"sHeLl": "/usr/bin/bash", "MSYSTEM": "MINGW64", "EXEPATH": `C:\Program Files\Git`}
			for key, value := range hints {
				t.Setenv(key, value)
			}
			var plan LivePlan
			if tc.client == integrate.Cursor {
				plan = fakeCursorPlan(t)
			} else {
				t.Setenv("IRIS_FAKE_LIVE_NAME", tc.client)
				plan = fakePlan(t, "full")
			}
			enableEnv = nil
			res := RunLive(context.Background(), LiveOptions{
				Layout: integrate.Layout{GOOS: tc.goos},
				Run: func(ctx context.Context, dir string, env []string, name string, args []string) ([]byte, error) {
					for key, value := range hints {
						if found := hinted(env, key, value, tc.isolated); found == tc.isolated {
							t.Errorf("child environment %s present = %v, want %v", key, found, !tc.isolated)
						}
					}
					return execLive(ctx, dir, env, name, args)
				},
			}, plan)
			if !res.OK() {
				t.Fatalf("%+v", res)
			}
			// The approval step runs cursor-agent too, so it gets the same environment.
			if (enableEnv != nil) != (tc.client == integrate.Cursor) {
				t.Fatalf("approval ran = %v for %s", enableEnv != nil, tc.client)
			}
			for key, value := range hints {
				if enableEnv != nil && hinted(enableEnv, key, value, tc.isolated) == tc.isolated {
					t.Errorf("approval environment %s isolation wrong for %s/%s", key, tc.client, tc.goos)
				}
			}
			out := FormatLive([]LiveResult{res})
			if strings.Contains(out, "launch omits SHELL, MSYSTEM and EXEPATH so Cursor can select PowerShell on Windows.") != tc.isolated {
				t.Fatal(out)
			}
			for key, value := range hints {
				if got := os.Getenv(key); got != value {
					t.Errorf("parent environment %s = %q, want %q", key, got, value)
				}
			}
		})
	}
}

func TestLiveCodexPutsItsConfigBack(t *testing.T) {
	layout, config := codexLayout(t)
	writeConfig(t, config, userCodexConfig)
	t.Setenv("IRIS_FAKE_CODEX_CONFIG", config)
	t.Setenv("IRIS_FAKE_LIVE_NAME", integrate.Codex)
	plan := fakePlan(t, "nohook")
	plan.Client = integrate.Codex
	plans, skipped := LivePlans(integrate.Layout{LookPath: func(string) (string, error) { return plan.Binary, nil }}, []ClientReport{{Client: integrate.Codex, Status: StatusNeedsHuman, Detail: "Review hooks once in /hooks"}}, integrate.Codex)
	if len(plans) != 1 || len(skipped) != 0 {
		t.Fatalf("explicit Codex must run with its unconfirmed step: plans %+v, skipped %v", plans, skipped)
	}
	plan = plans[0]
	res := RunLive(context.Background(), LiveOptions{Layout: layout, Timeout: time.Minute}, plan)
	if res.HookFired || !strings.Contains(res.Detail, "doctor could not confirm this step: Review hooks once in /hooks; the hook may not run until it is completed") || !strings.Contains(res.Detail, "the scratch hub saw no session from this client's hook") {
		t.Fatalf("%+v", res)
	}
	if got, _ := os.ReadFile(config); string(got) != userCodexConfig {
		t.Fatalf("config.toml not restored:\n%s", got)
	}
	// A file the user changed meanwhile is left alone, and the report says so.
	writeConfig(t, config, userCodexConfig)
	t.Setenv("IRIS_FAKE_CODEX_EXTRA", "# the user edited this meanwhile\n")
	plan = fakePlan(t, "full")
	plan.Client = integrate.Codex
	res = RunLive(context.Background(), LiveOptions{Layout: layout, Timeout: time.Minute}, plan)
	if res.OK() || !res.HookFired || !strings.HasPrefix(res.Detail, config+" changed during the run in other ways") {
		t.Fatalf("%+v", res)
	}
	if got, _ := os.ReadFile(config); !strings.HasSuffix(string(got), "# the user edited this meanwhile\n") {
		t.Fatalf("an edited config.toml was rewritten:\n%s", got)
	}
}

func TestLivePlansNeedAWorkingHookAndABinary(t *testing.T) {
	layout := integrate.Layout{LookPath: func(name string) (string, error) {
		if name == "kimi" {
			return "", errors.New("not found")
		}
		return "/bin/" + name, nil
	}}
	rows := []ClientReport{
		{Client: integrate.Claude, Status: StatusOK},
		{Client: integrate.Codex, Status: StatusNeedsHuman, Detail: "Review hooks once in /hooks"},
		{Client: integrate.Copilot, Status: StatusSilent},
		{Client: integrate.Cursor, Status: StatusNotConfigured, Detail: "configuration is absent"},
		// An unknown status cannot authorize a billable run.
		{Client: integrate.Antigravity, Status: "unknown"},
		{Client: integrate.Grok, Status: StatusOK},
		{Client: integrate.Kimi, Status: StatusOK},
	}
	plans, skipped := LivePlans(layout, rows, "")
	// A silent row may be an old failure, and live is how to prove the client works now.
	if len(plans) != 3 || plans[0] != (LivePlan{Client: integrate.Claude, Binary: "/bin/claude", Model: "haiku"}) || plans[1].Client != integrate.Copilot || plans[2] != (LivePlan{Client: integrate.Grok, Binary: "/bin/grok", Model: "grok-4.7-build-fast"}) {
		t.Fatalf("%+v", plans)
	}
	if strings.Join(skipped, "\n") != "codex: Review hooks once in /hooks\ncursor: configuration is absent\nkimi: client binary not found" {
		t.Fatalf("%q", skipped)
	}
	if only, _ := LivePlans(layout, rows, integrate.Grok); len(only) != 1 || only[0].Client != integrate.Grok {
		t.Fatalf("%+v", only)
	}
	// A named client may run when doctor could not confirm its human step.
	if named, skipped := LivePlans(layout, rows, integrate.Codex); len(named) != 1 || named[0].Requires != "Review hooks once in /hooks" || len(skipped) != 0 {
		t.Fatalf("%+v %v", named, skipped)
	}
	if named, skipped := LivePlans(layout, rows, integrate.Cursor); len(named) != 0 || len(skipped) != 1 {
		t.Fatalf("an explicitly named unconfigured client must be skipped: %+v %v", named, skipped)
	}
	missing := []ClientReport{{Client: integrate.Codex, Status: StatusNeedsHuman, Detail: "client binary not found"}}
	if named, skipped := LivePlans(layout, missing, integrate.Codex); len(named) != 0 || len(skipped) != 1 {
		t.Fatalf("%+v %v", named, skipped)
	}
}

func TestLivePlansIncludeSlowClients(t *testing.T) {
	layout := integrate.Layout{LookPath: func(name string) (string, error) {
		if name == "kimi" {
			return "", errors.New("not found")
		}
		return "/bin/" + name, nil
	}}
	rows := []ClientReport{
		{Client: integrate.Codex, Status: StatusSlow, Detail: "47 shell reconciliations ran past their budget in 24 h"},
		{Client: integrate.Kimi, Status: StatusSlow},
	}
	want := LivePlan{Client: integrate.Codex, Binary: "/bin/codex", Model: "gpt-6.1-terra"}
	for _, only := range []string{"", integrate.Codex} {
		plans, skipped := LivePlans(layout, rows, only)
		if len(plans) != 1 || plans[0] != want {
			t.Fatalf("only %q: a slow client must run without a human prerequisite: %+v", only, plans)
		}
		wantSkipped := ""
		if only == "" {
			wantSkipped = "kimi: client binary not found"
		}
		if strings.Join(skipped, "\n") != wantSkipped {
			t.Fatalf("only %q: skipped %q, want %q", only, skipped, wantSkipped)
		}
	}
	if plans, skipped := LivePlans(layout, rows, integrate.Kimi); len(plans) != 0 || strings.Join(skipped, "\n") != "kimi: client binary not found" {
		t.Fatalf("a slow client still needs its binary: %+v %v", plans, skipped)
	}
}

func TestLiveInvocationsHaveNoTrustBypass(t *testing.T) {
	banned := []string{"--trust", "--always-approve", "--dangerously-skip-permissions", "--trust-folder", "--yolo", "bypassPermissions", "--approve-mcps", "--force"}
	for _, name := range integrate.Names {
		spec, ok := liveClients[name]
		if !ok {
			t.Fatalf("%s has no live invocation", name)
		}
		// A client default may be an expensive model, so every client names one.
		if spec.model == "" {
			t.Fatalf("%s runs on its default model", name)
		}
		args := spec.args(spec.model, livePrompt("n", ""))
		if !strings.Contains(strings.Join(args, " "), livePrompt("n", "")) || !strings.Contains(strings.Join(args, " "), spec.model) {
			t.Fatalf("%s drops the prompt or the model: %v", name, args)
		}
		for _, a := range args {
			for _, bad := range banned {
				// Cursor's --trust trusts only the scratch repository doctor made.
				if name == integrate.Cursor && a == "--trust" {
					continue
				}
				if strings.Contains(a, bad) {
					t.Fatalf("%s live args contain %s: %v", name, bad, args)
				}
			}
		}
	}
}

// The plan is what the operator saw and agreed to, so its model is the one the client gets.
func TestLiveRunStartsTheClientOnThePlansModel(t *testing.T) {
	var got []string
	res := RunLive(t.Context(), LiveOptions{
		Timeout: time.Minute,
		Run: func(_ context.Context, _ string, _ []string, _ string, args []string) ([]byte, error) {
			got = args
			return nil, nil
		},
	}, LivePlan{Client: integrate.Claude, Binary: "claude", Model: "operator-model"})
	if i := slices.Index(got, "--model"); i < 0 || got[i+1] != "operator-model" || slices.Contains(got, liveClients[integrate.Claude].model) {
		t.Fatalf("the client was started with %q", got)
	}
	if text := FormatLive([]LiveResult{res}); !strings.HasPrefix(text, "claude (claude, model operator-model): ") {
		t.Fatalf("the report names another model: %s", text)
	}
}

func TestAntigravityLivePlanUsesCurrentModel(t *testing.T) {
	layout := integrate.Layout{LookPath: func(name string) (string, error) {
		return "/bin/" + name, nil
	}}
	rows := []ClientReport{{Client: integrate.Antigravity, Status: StatusSilent}}
	plans, skipped := LivePlans(layout, rows, integrate.Antigravity)
	if len(skipped) != 0 || len(plans) != 1 {
		t.Fatalf("plans=%+v skipped=%v", plans, skipped)
	}
	if plans[0].Model != "gemini-4-hydrogen-low" {
		t.Fatalf("Antigravity live model = %q, want gemini-4-hydrogen-low", plans[0].Model)
	}
	spec := liveClients[integrate.Antigravity]
	args := spec.args(plans[0].Model, "probe")
	if !slices.Equal(args, []string{"--print=probe", "--model", "gemini-4-hydrogen-low"}) {
		t.Fatalf("unexpected Antigravity args: %v", args)
	}
}

func TestExecLiveClosesStdin(t *testing.T) {
	bin, err := integrate.PlaceFake(t.TempDir(), "codex")
	if err != nil {
		t.Fatal(err)
	}
	env := append(os.Environ(), "IRIS_FAKE_REQUIRE_CLOSED_STDIN=1", "IRIS_FAKE_EXIT=0", "IRIS_FAKE_STDOUT=done")
	// Generous: the first run of a fresh binary on Windows waits for the virus scanner.
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	defer cancel()
	out, err := execLive(ctx, t.TempDir(), env, bin, []string{"exec", "x"})
	if err != nil || strings.TrimSpace(string(out)) != "done" {
		t.Fatalf("out %q err %v", out, err)
	}
}

func TestLiveProtectsTheScratchDirectoryBeforeTheToken(t *testing.T) {
	orig := liveOwnerOnly
	t.Cleanup(func() { liveOwnerOnly = orig })
	tokenExisted, tokenProtectedBeforeWrite := false, false
	liveOwnerOnly = func(path string) error {
		if filepath.Base(path) == scratchTokenName {
			info, err := os.Stat(path)
			tokenProtectedBeforeWrite = err == nil && info.Size() == 0
		} else if _, err := os.Lstat(filepath.Join(path, scratchTokenName)); err == nil {
			tokenExisted = true
		}
		return orig(path)
	}
	res := RunLive(context.Background(), LiveOptions{Timeout: time.Minute}, fakePlan(t, "full"))
	if !res.OK() || tokenExisted || !tokenProtectedBeforeWrite {
		t.Fatalf("scratch protection order: token existed %v, protected before write %v, %+v", tokenExisted, tokenProtectedBeforeWrite, res)
	}
}

func TestScratchHubRemovesTokenWhenFileProtectionFails(t *testing.T) {
	orig := liveOwnerOnly
	t.Cleanup(func() { liveOwnerOnly = orig })
	want := errors.New("test token protection failure")
	liveOwnerOnly = func(string) error { return want }
	dir := t.TempDir()
	if h, err := startScratchHub(t.Context(), dir, "Scratch-Test", "fixture-owner"); h != nil || !errors.Is(err, want) {
		t.Fatalf("unprotected scratch hub started: %v", err)
	}
	if _, err := os.Lstat(filepath.Join(dir, scratchTokenName)); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("file protection failure left a token file: %v", err)
	}
}

func TestLiveStopsWhenTheScratchDirectoryCannotBeProtected(t *testing.T) {
	orig := liveOwnerOnly
	t.Cleanup(func() { liveOwnerOnly = orig })
	liveOwnerOnly = func(string) error { return errors.New("dacl") }
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, LivePlan{Client: integrate.Claude, Binary: "claude", Model: "haiku"})
	if ran || res.HookFired || res.ClaimReached || res.ToolsAnswered || res.FileEdited || !strings.Contains(res.Detail, "scratch setup: dacl") {
		t.Fatalf("%+v", res)
	}
}

func TestLiveReportsAScratchDirectoryItCannotRemove(t *testing.T) {
	orig := removeLiveDir
	t.Cleanup(func() { removeLiveDir = orig })
	kept := ""
	removeLiveDir = func(path string) error {
		kept = path
		return errors.New("busy")
	}
	t.Cleanup(func() {
		if kept != "" {
			_ = os.RemoveAll(kept)
		}
	})
	res := RunLive(context.Background(), LiveOptions{Timeout: time.Minute}, fakePlan(t, "full"))
	if !res.HookFired || !res.ClaimReached || !res.ToolsAnswered || !res.FileEdited || res.OK() {
		t.Fatalf("%+v", res)
	}
	if !strings.Contains(res.Detail, "could not remove the scratch directory") || !strings.Contains(res.Detail, "busy") {
		t.Fatal(res.Detail)
	}
	if _, err := os.Lstat(filepath.Join(kept, "hub.token")); err != nil {
		t.Fatalf("token was removed despite the reported failure: %v", err)
	}
}

func TestLiveCursorDoesNotStartWhenTheConfigDirectoryCannotBeCreated(t *testing.T) {
	orig := liveOwnerOnly
	t.Cleanup(func() { liveOwnerOnly = orig })
	liveOwnerOnly = func(path string) error {
		return os.WriteFile(filepath.Join(path, cursorConfigDirName), []byte("x"), 0o600)
	}
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, fakeCursorPlan(t))
	if ran || res.HookFired || res.ToolsAnswered || res.FileEdited {
		t.Fatalf("cursor-agent ran: %+v", res)
	}
	if !strings.Contains(res.Detail, cursorConfigDirName) || !strings.Contains(res.Detail, "could not write") || !strings.Contains(res.Detail, "cursor-agent was not run") || strings.Contains(res.Detail, "scratch hub") {
		t.Fatal(res.Detail)
	}
}

func TestLiveCursorRefusesAnUnverifiedResolvedBinary(t *testing.T) {
	orig := cursorEnableProject
	t.Cleanup(func() { cursorEnableProject = orig })
	cursorEnableProject = func(context.Context, string, string, string, string, string, string, string, string, []string) error {
		t.Fatal("an unverified Cursor binary reached MCP enable")
		return nil
	}
	bin, err := integrate.PlaceFake(t.TempDir(), "replacement")
	if err != nil {
		t.Fatal(err)
	}
	version := strings.TrimSpace(unifiedGrokCapture(t, "version"))
	for _, tc := range []struct {
		name, want string
		exit       int
		timeout    time.Duration
	}{
		{name: "live path now reports unified Grok", exit: unifiedGrokCaptureExit,
			want: "Cursor CLI replaced by Grok Build (unified): " + bin + " reports " + version +
				"; not run as Cursor. Versioned Cursor binaries may remain under ~/.local/share/cursor-agent/versions/ (no automatic fallback)"},
		{name: "version command failed", exit: 17, want: "cursor-agent was not run live: version check failed:"},
		{name: "version is bounded by the live timeout", timeout: time.Nanosecond, want: "cursor-agent was not run live: version check timed out"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("IRIS_FAKE_STDOUT", version)
			t.Setenv("IRIS_FAKE_EXIT", strconv.Itoa(tc.exit))
			// A plan may have resolved a different path than the offline check did.
			plan := LivePlan{Client: integrate.Cursor, Binary: bin, Model: "auto"}
			res := RunLive(context.Background(), LiveOptions{
				Layout:  integrate.Layout{GOOS: "darwin"},
				Timeout: tc.timeout,
				prepare: func(string) { t.Fatal("an unverified Cursor binary reached scratch setup") },
				Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
					t.Fatal("an unverified Cursor binary ran headless")
					return nil, nil
				},
			}, plan)
			if res.LivePlan != plan || res.OK() || res.Marker != "" || res.HookFired || res.ClaimReached || res.ToolsAnswered ||
				res.FileEdited || !strings.HasPrefix(res.Detail, tc.want) || !strings.Contains(FormatLive([]LiveResult{res}), ": failed\n") {
				t.Fatalf("%+v", res)
			}
		})
	}
}

func TestExecLiveDoesNotWaitOnADescendantPipe(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(t.TempDir(), "pid")
	t.Setenv("IRIS_FAKE_LIVE_CLIENT", "holdout")
	t.Setenv("IRIS_FAKE_HOLDOUT_PID", pidPath)
	t.Cleanup(func() { killHeld(pidPath) })
	start := time.Now()
	_, err = execLive(context.Background(), t.TempDir(), os.Environ(), exe, []string{"x"})
	if time.Since(start) > 15*time.Second {
		t.Fatalf("waited %s for a descendant pipe", time.Since(start))
	}
	if err == nil {
		t.Fatal("a descendant holding the pipe was a success")
	}
}

func TestRunCursorEnableReturnsWhenCancelled(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_FAKE_CURSOR_ENABLE", "1")
	t.Setenv("IRIS_FAKE_CURSOR_ENABLE_SLEEP", "1")
	ctx, cancel := context.WithCancel(context.Background())
	go func() {
		time.Sleep(100 * time.Millisecond)
		cancel()
	}()
	start := time.Now()
	err = runCursorEnable(ctx, t.TempDir(), exe, t.TempDir(), t.TempDir(), testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", os.Environ())
	if time.Since(start) > 15*time.Second || err == nil || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

func TestRunCursorEnableDoesNotWaitOnADescendantPipe(t *testing.T) {
	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	pidPath := filepath.Join(t.TempDir(), "pid")
	t.Setenv("IRIS_FAKE_CURSOR_ENABLE", "1")
	t.Setenv("IRIS_FAKE_CURSOR_ENABLE_HOLDOUT", "1")
	t.Setenv("IRIS_FAKE_HOLDOUT_PID", pidPath)
	t.Cleanup(func() { killHeld(pidPath) })
	start := time.Now()
	err = runCursorEnable(context.Background(), t.TempDir(), exe, t.TempDir(), t.TempDir(), testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", os.Environ())
	if time.Since(start) > 15*time.Second || err == nil || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatalf("%v after %s", err, time.Since(start))
	}
}

func killHeld(pidPath string) {
	raw, err := os.ReadFile(pidPath)
	if err != nil {
		return
	}
	pid, err := strconv.Atoi(strings.TrimSpace(string(raw)))
	if err != nil {
		return
	}
	proc, err := os.FindProcess(pid)
	if err != nil {
		return
	}
	_ = proc.Kill()
}

func TestClipKeepsTheStartOfLongOutput(t *testing.T) {
	if got := clip([]byte(" short \n")); got != "short" {
		t.Fatal(got)
	}
	if got := clip([]byte(strings.Repeat("x", 500))); got != strings.Repeat("x", 400) {
		t.Fatal(len(got))
	}
}

// A client's own output enters every diagnostic redacted.
func TestClipRedactsClientOutput(t *testing.T) {
	if got := clip([]byte("  failed at https://user:s3cret@hub.example/ \n")); got != "failed at https://hub.example/" {
		t.Fatal(got)
	}
}

func TestLiveRunDoesNotCountNonHookOrSourcelessSessionsAsHookFired(t *testing.T) {
	for _, tc := range []struct {
		name     string
		source   string
		hookLine string
		detail   string
	}{
		{
			name:     "mcp fallback",
			source:   "mcp",
			hookLine: "  hook fired: no\n",
			detail:   "the scratch hub saw a session from this client with source mcp, not from its hook.",
		},
		{
			name:     "legacy empty source",
			source:   "",
			hookLine: "  hook fired: unknown\n",
			detail:   "the scratch hub saw a session from this client without a source, so doctor cannot tell whether its hook ran.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			t.Setenv("IRIS_FAKE_LIVE_SOURCE", tc.source)
			res := RunLive(context.Background(), LiveOptions{Timeout: time.Minute}, fakePlan(t, "full"))
			if res.OK() || res.HookFired || res.ClaimReached || !res.ToolsAnswered || !res.FileEdited {
				t.Fatalf("%+v", res)
			}
			if !strings.Contains(res.Detail, tc.detail) || !strings.Contains(res.Detail, res.Marker) || !strings.Contains(res.Detail, "iris admin forget") {
				t.Fatalf("detail %q", res.Detail)
			}
			if !strings.Contains(res.Detail, "client output: ") {
				t.Fatalf("missing client output: %q", res.Detail)
			}
			text := FormatLive([]LiveResult{res})
			if !strings.Contains(text, tc.hookLine) || !strings.Contains(text, "  MCP tools answered: yes\n") {
				t.Fatalf("unexpected format:\n%s", text)
			}
		})
	}
}

func TestRecorderSeparatesHookAndNonHookSessionSources(t *testing.T) {
	const marker = "https://example.invalid/iris-doctor-live/sources.git"
	for _, tc := range []struct {
		name        string
		sources     []string
		wantHook    bool
		wantUnknown bool
		wantDetail  string
	}{
		{
			name:       "hook overrides non-hook and empty",
			sources:    []string{"mcp", "", "hook"},
			wantHook:   true,
			wantDetail: "",
		},
		{
			name:       "other sources are deduplicated and sorted",
			sources:    []string{"watch", "shim", "watch"},
			wantDetail: "the scratch hub saw a session from this client with source shim, watch, not from its hook.",
		},
		{
			name:        "empty and non-hook together stay unknown and name source",
			sources:     []string{"mcp", "", "mcp"},
			wantUnknown: true,
			wantDetail:  "the scratch hub saw a session from this client without a source (and from source mcp), so doctor cannot tell whether its hook ran.",
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rec := &recorder{next: http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				w.Header().Set("Content-Type", "application/json")
				_, _ = w.Write([]byte(`{"execution_id":"ex-1","repository_id":"rp-1"}`))
			})}
			for _, src := range tc.sources {
				body, err := json.Marshal(hubclient.SessionRequest{Client: integrate.Claude, RemoteURL: marker, Source: src})
				if err != nil {
					t.Fatal(err)
				}
				req, err := http.NewRequestWithContext(t.Context(), http.MethodPost, "/v1/sessions", strings.NewReader(string(body)))
				if err != nil {
					t.Fatal(err)
				}
				rec.ServeHTTP(&responseCapture{ResponseWriter: noopResponseWriter{}}, req)
			}
			seen := rec.snapshot(marker, integrate.Claude)
			if seen.hookFired != tc.wantHook || (!seen.hookFired && seen.unknownSource) != tc.wantUnknown {
				t.Fatalf("seen = %+v, want hook=%v unknown=%v", seen, tc.wantHook, tc.wantUnknown)
			}
			if len(seen.repositories) != len(tc.sources) {
				t.Fatalf("repositories = %v, want %d entries", seen.repositories, len(tc.sources))
			}
			if !tc.wantHook {
				if got := missingHookNote(seen, marker); !strings.Contains(got, tc.wantDetail) {
					t.Fatalf("missingHookNote = %q, want %q", got, tc.wantDetail)
				}
			}
		})
	}
}

type noopResponseWriter struct{}

func (noopResponseWriter) Header() http.Header         { return http.Header{} }
func (noopResponseWriter) Write(p []byte) (int, error) { return len(p), nil }
func (noopResponseWriter) WriteHeader(int)             {}

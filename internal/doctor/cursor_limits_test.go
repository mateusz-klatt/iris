package doctor

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

func withCursorConfig(t *testing.T, path string, pathErr error) {
	t.Helper()
	orig := cursorUserConfigPath
	t.Cleanup(func() { cursorUserConfigPath = orig })
	cursorUserConfigPath = func() (string, error) {
		if pathErr != nil {
			return "", pathErr
		}
		return path, nil
	}
}

func approvalFixture(t *testing.T) (data, repo, command, hub, token, rel string) {
	t.Helper()
	repo = t.TempDir()
	data = filepath.Join(repo, "data")
	if err := os.Mkdir(data, 0o700); err != nil {
		t.Fatal(err)
	}
	command, hub, token = "/opt/iris", "http://127.0.0.1:9", "/tmp/token"
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	rel = filepath.Join("projects", cursorProjectSlug(projectRoot), "mcp-approvals.json")
	return data, repo, command, hub, token, rel
}

func writeApproval(t *testing.T, data, rel, body string) {
	t.Helper()
	path := filepath.Join(data, rel)
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestCursorApprovalIDMatchesCursorAgent(t *testing.T) {
	const command, hub = "/opt/iris", "http://127.0.0.1:9"
	if got := cursorApprovalID("/private/tmp/iris-cursor-measure-eWIX/repo", "iris", command, hub, "/tmp/token"); got != "iris-f8f936e9be1790e5" {
		t.Fatal(got)
	}
	if got := cursorApprovalID("/tmp/a&b", testCursorServerName, command, hub, "/tmp/tok&en"); got != testCursorServerName+"-07161ffe251d6239" {
		t.Fatal(got)
	}
	if got := cursorApprovalID("/tmp/a\u2028b\u2029c", testCursorServerName, command, hub, `/tmp/tok\u2028en`); got != testCursorServerName+"-c77fcd7356206132" {
		t.Fatal(got)
	}
}

func TestCursorProjectSlugMatchesCursorAgent(t *testing.T) {
	cases := map[string]string{
		"/private/tmp/iris-cursor-measure-eWIX/repo": "private-tmp-iris-cursor-measure-eWIX-repo",
		"/tmp/a&b": "tmp-a-b",
		"a---b":    "a-b",
		"---":      "",
		"/":        "",
		"aüb":      "a-b",
	}
	for path, want := range cases {
		if got := cursorProjectSlug(path); got != want {
			t.Fatalf("%s: %q", path, got)
		}
	}
}

func TestCursorProjectApprovalRejectsTheWrongPlaceAndTheWrongServer(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	for _, other := range []string{
		cursorApprovalID(projectRoot, testCursorServerName, command, hub, "/other-token"),
		cursorApprovalID(projectRoot, "iris", command, hub, token),
	} {
		writeApproval(t, data, rel, "[\""+other+"\"]\n")
		if err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token); err == nil || !strings.Contains(err.Error(), "does not match") || !strings.Contains(err.Error(), "cursor-agent was not run") {
			t.Fatalf("approval %q: %v", other, err)
		}
	}
	if err := os.Remove(filepath.Join(data, rel)); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(data, rel), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token); err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	if err := os.Remove(filepath.Join(data, rel)); err != nil {
		t.Fatal(err)
	}
	writeApproval(t, data, rel, strings.Repeat("x", int(cursorApprovalMax)+1))
	if err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token); err == nil || !strings.Contains(err.Error(), "exceeds the read limit") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalRejectsALinkedDataDirectory(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	id := cursorApprovalID(projectRoot, testCursorServerName, command, hub, token)
	body := "[\"" + id + "\"]\n"
	writeApproval(t, data, rel, body)
	linked := filepath.Join(t.TempDir(), "linked-data")
	symlinkTo(t, data, linked)
	err = cursorProjectApproval(linked, repo, testCursorServerName, command, hub, token)
	if err == nil || !strings.Contains(err.Error(), "linked-data is not a directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(filepath.Join(data, rel)); readErr != nil || string(got) != body {
		t.Fatalf("approval changed through the linked data directory: %q %v", got, readErr)
	}
}

func TestCursorProjectApprovalRejectsALinkedProjectsDirectory(t *testing.T) {
	data, repo, command, hub, token, _ := approvalFixture(t)
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	body := "[\"" + cursorApprovalID(projectRoot, testCursorServerName, command, hub, token) + "\"]\n"
	kept := filepath.Join("real-projects", cursorProjectSlug(projectRoot), "mcp-approvals.json")
	writeApproval(t, data, kept, body)
	symlinkTo(t, "real-projects", filepath.Join(data, "projects"))
	err = cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	if err == nil || !strings.Contains(err.Error(), "projects is not a directory") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(filepath.Join(data, kept)); readErr != nil || string(got) != body {
		t.Fatalf("approval behind the projects symlink changed: %q %v", got, readErr)
	}
}

func TestCursorProjectApprovalRejectsADataPathThatIsNotADirectory(t *testing.T) {
	_, repo, command, hub, token, _ := approvalFixture(t)
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorProjectApproval(file, repo, testCursorServerName, command, hub, token)
	if err == nil || !strings.Contains(err.Error(), "is not a directory") || !strings.Contains(err.Error(), "cursor-agent was not run") || strings.Contains(err.Error(), "not in the scratch data directory") {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalReportsAMissingRepository(t *testing.T) {
	data, _, command, hub, token, _ := approvalFixture(t)
	missing := filepath.Join(t.TempDir(), "missing-repo")
	err := cursorProjectApproval(data, missing, testCursorServerName, command, hub, token)
	if err == nil || !strings.Contains(err.Error(), "cursor-agent was not run") || strings.Contains(err.Error(), "not in the scratch data directory") {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalReportsARootItCannotOpen(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	writeApproval(t, data, rel, "[]\n")
	orig := openDirRoot
	t.Cleanup(func() { openDirRoot = orig })
	openDirRoot = func(string) (*os.Root, error) { return nil, errors.New("root refused") }
	err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	if err == nil || !strings.Contains(err.Error(), "root refused") || !strings.Contains(err.Error(), "cursor-agent was not run") || strings.Contains(err.Error(), "not in the scratch data directory") {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalReportsAFileItCannotOpen(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	writeApproval(t, data, rel, "[]\n")
	orig := openRegular
	t.Cleanup(func() { openRegular = orig })
	openRegular = func(*os.Root, string) (*os.File, error) { return nil, errors.New("open refused") }
	err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	if err == nil || !strings.Contains(err.Error(), "open refused") || !strings.Contains(err.Error(), "cursor-agent was not run") || strings.Contains(err.Error(), "not in the scratch data directory") {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalReportsAFailedFileStat(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	writeApproval(t, data, rel, "[]\n")
	statErr := errors.New("stat refused")
	orig := statOpenFile
	t.Cleanup(func() { statOpenFile = orig })
	statOpenFile = func(*os.File) (os.FileInfo, error) { return nil, statErr }
	err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	if !errors.Is(err, statErr) || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalReportsAFileItCannotRead(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	writeApproval(t, data, rel, "[]\n")
	orig := openRegular
	t.Cleanup(func() { openRegular = orig })
	openRegular = func(root *os.Root, name string) (*os.File, error) {
		return root.OpenFile(name, os.O_WRONLY, 0)
	}
	err := cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	var pathErr *os.PathError
	if !errors.As(err, &pathErr) || pathErr.Op != "read" || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorProjectApprovalRejectsAReplacementFile(t *testing.T) {
	data, repo, command, hub, token, rel := approvalFixture(t)
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		t.Fatal(err)
	}
	body := "[\"" + cursorApprovalID(projectRoot, testCursorServerName, command, hub, token) + "\"]\n"
	writeApproval(t, data, rel, "[]\n")
	writeApproval(t, data, "replacement.json", body)
	orig := openRegular
	t.Cleanup(func() { openRegular = orig })
	openRegular = func(root *os.Root, name string) (*os.File, error) {
		if err := root.Rename(filepath.Join(filepath.Base(data), "replacement.json"), name); err != nil {
			return nil, err
		}
		return orig(root, name)
	}
	err = cursorProjectApproval(data, repo, testCursorServerName, command, hub, token)
	if !errors.Is(err, errNotRegular) || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorLimitsCopiesRestrictionsAndDropsSecrets(t *testing.T) {
	dir := t.TempDir()
	path := filepath.Join(dir, "cli-config.json")
	const user = `{
		"approvalMode": "unrestricted",
		"authInfo": {"email": "secret@example.com"},
		"editor": {"vimMode": true},
		"model": "secret-model",
		"permissions": {"allow": ["Shell(rm)"], "deny": ["Shell(curl)", "WebFetch(example.com)"]},
		"sandbox": {"readBoundary": "workspace", "mode": "enabled", "networkAccess": "user_config_only", "networkAllowlist": ["example.com"]},
		"network": {"useHttp1ForAgent": false},
		"webFetchDomainAllowlist": ["docs.example"]
	}`
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, path, nil)
	limits, err := loadCursorLimits()
	if err != nil {
		t.Fatal(err)
	}
	repo := t.TempDir()
	if err := cursorLiveFiles(repo, testCursorServerName, "/opt/iris", "http://127.0.0.1:9", "/tmp/token", limits.deny); err != nil {
		t.Fatal(err)
	}
	project, err := os.ReadFile(filepath.Join(repo, ".cursor", "cli.json"))
	if err != nil {
		t.Fatal(err)
	}
	const wantProject = "{\"permissions\":{\"allow\":[\"Mcp(" + testCursorServerName + ":whoami)\"],\"deny\":[\"Shell(curl)\",\"WebFetch(example.com)\"]}}\n"
	if string(project) != wantProject {
		t.Fatalf("project permissions %s", project)
	}
	scratchDir := t.TempDir()
	if err := writeCursorScratchConfig(scratchDir, limits); err != nil {
		t.Fatal(err)
	}
	scratch, err := os.ReadFile(filepath.Join(scratchDir, cursorConfigDirName, "cli-config.json"))
	if err != nil {
		t.Fatal(err)
	}
	const wantScratch = "{\"version\":1,\"editor\":{\"vimMode\":false},\"permissions\":{\"allow\":[],\"deny\":[\"Shell(curl)\",\"WebFetch(example.com)\"]},\"sandbox\":{\"mode\":\"enabled\",\"networkAccess\":\"user_config_only\",\"networkAllowlist\":[\"example.com\"],\"readBoundary\":\"workspace\"},\"network\":{\"useHttp1ForAgent\":false}}\n"
	if string(scratch) != wantScratch {
		t.Fatalf("scratch config %s", scratch)
	}
	for _, secret := range []string{"unrestricted", "secret@example.com", "secret-model", "Shell(rm)", "docs.example", "vimMode\":true"} {
		if strings.Contains(string(scratch), secret) || strings.Contains(string(project), secret) {
			t.Fatalf("copied %s into %s or %s", secret, scratch, project)
		}
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != user {
		t.Fatalf("user config changed: %q %v", got, readErr)
	}
}

func TestCursorLimitsKeepsKnownSandboxAndNetworkValues(t *testing.T) {
	cases := []struct {
		name, user, want string
	}{
		{
			name: "aliases and http1",
			user: `{"sandbox":{"mode":"disabled","networkAccess":"allowlist","readBoundary":"system"},"network":{"useHttp1ForAgent":true}}`,
			want: `{"version":1,"editor":{"vimMode":false},"permissions":{"allow":[],"deny":[]},"sandbox":{"mode":"disabled","networkAccess":"allowlist","readBoundary":"system"},"network":{"useHttp1ForAgent":true}}` + "\n",
		},
		{
			name: "enabled alias and empty sandbox",
			user: `{"sandbox":{"networkAccess":"enabled"}}`,
			want: `{"version":1,"editor":{"vimMode":false},"permissions":{"allow":[],"deny":[]},"sandbox":{"networkAccess":"enabled"}}` + "\n",
		},
		{
			name: "empty objects",
			user: `{"sandbox":{},"network":{},"permissions":{}}`,
			want: `{"version":1,"editor":{"vimMode":false},"permissions":{"allow":[],"deny":[]},"sandbox":{}}` + "\n",
		},
		{
			name: "allow_all",
			user: `{"sandbox":{"networkAccess":"allow_all","networkAllowlist":[]}}`,
			want: `{"version":1,"editor":{"vimMode":false},"permissions":{"allow":[],"deny":[]},"sandbox":{"networkAccess":"allow_all","networkAllowlist":[]}}` + "\n",
		},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cli-config.json")
			if err := os.WriteFile(path, []byte(tc.user), 0o600); err != nil {
				t.Fatal(err)
			}
			withCursorConfig(t, path, nil)
			limits, err := loadCursorLimits()
			if err != nil || !limits.found {
				t.Fatal(err, limits.found)
			}
			if got := string(scratchConfigBody(limits)); got != tc.want {
				t.Fatalf("got %s", got)
			}
		})
	}
}

func TestCursorLimitsRejectsWhatItCannotPreserve(t *testing.T) {
	cases := []struct{ name, body, want string }{
		{name: "not json", body: "{", want: "not a JSON object"},
		{name: "array", body: "[]", want: "not a JSON object"},
		{name: "null", body: "null", want: "not a JSON object"},
		{name: "permissions", body: `{"permissions":[]}`, want: "permissions is not an object"},
		{name: "permissions null", body: `{"permissions":null}`, want: "permissions is not an object"},
		{name: "permissions key", body: `{"permissions":{"newRestriction":true}}`, want: "permissions setting newRestriction cannot be preserved"},
		{name: "deny", body: `{"permissions":{"deny":"Shell(curl)"}}`, want: "permissions.deny cannot be preserved"},
		{name: "deny null", body: `{"permissions":{"deny":null}}`, want: "permissions.deny cannot be preserved"},
		{name: "deny null entry", body: `{"permissions":{"deny":[null]}}`, want: "permissions.deny cannot be preserved"},
		{name: "sandbox", body: `{"sandbox":[]}`, want: "sandbox is not an object"},
		{name: "sandbox null", body: `{"sandbox":null}`, want: "sandbox is not an object"},
		{name: "sandbox key", body: `{"sandbox":{"mode":"enabled","extra":true}}`, want: "sandbox setting extra cannot be preserved"},
		{name: "mode", body: `{"sandbox":{"mode":"on"}}`, want: "sandbox mode cannot be preserved"},
		{name: "access", body: `{"sandbox":{"networkAccess":"open"}}`, want: "sandbox network access cannot be preserved"},
		{name: "allowlist", body: `{"sandbox":{"networkAllowlist":[1]}}`, want: "sandbox network allowlist cannot be preserved"},
		{name: "boundary", body: `{"sandbox":{"readBoundary":"home"}}`, want: "sandbox read boundary cannot be preserved"},
		{name: "network", body: `{"network":[]}`, want: "network is not an object"},
		{name: "network null", body: `{"network":null}`, want: "network is not an object"},
		{name: "network key", body: `{"network":{"proxy":true}}`, want: "network setting proxy cannot be preserved"},
		{name: "http1", body: `{"network":{"useHttp1ForAgent":"yes"}}`, want: "network.useHttp1ForAgent cannot be preserved"},
		{name: "http1 null", body: `{"network":{"useHttp1ForAgent":null}}`, want: "network.useHttp1ForAgent cannot be preserved"},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "cli-config.json")
			if err := os.WriteFile(path, []byte(tc.body), 0o600); err != nil {
				t.Fatal(err)
			}
			withCursorConfig(t, path, nil)
			if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), tc.want) || !strings.Contains(err.Error(), "cursor-agent was not run") {
				t.Fatal(err)
			}
		})
	}
}

func TestCursorLimitsLeavesAMissingConfigUnread(t *testing.T) {
	withCursorConfig(t, filepath.Join(t.TempDir(), "missing", "cli-config.json"), nil)
	limits, err := loadCursorLimits()
	if err != nil || limits.found {
		t.Fatalf("missing directory: %v found %v", err, limits.found)
	}
	dir := t.TempDir()
	withCursorConfig(t, filepath.Join(dir, "cli-config.json"), nil)
	limits, err = loadCursorLimits()
	if err != nil || limits.found {
		t.Fatalf("missing file: %v found %v", err, limits.found)
	}
	scratchDir := t.TempDir()
	if err := writeCursorScratchConfig(scratchDir, limits); err != nil {
		t.Fatal(err)
	}
	if _, statErr := os.Lstat(filepath.Join(scratchDir, cursorConfigDirName, "cli-config.json")); !os.IsNotExist(statErr) {
		t.Fatalf("scratch config written when the user has none: %v", statErr)
	}
	repo := t.TempDir()
	if err := cursorLiveFiles(repo, testCursorServerName, "/iris", "http://127.0.0.1:9", "/token", limits.deny); err != nil {
		t.Fatal(err)
	}
	project, err := os.ReadFile(filepath.Join(repo, ".cursor", "cli.json"))
	if err != nil || string(project) != wantCursorCLI {
		t.Fatalf("project file %q %v", project, err)
	}
}

func TestCursorLimitsReadsABareFilenameFromTheWorkingDirectory(t *testing.T) {
	dir := t.TempDir()
	t.Chdir(dir)
	withCursorConfig(t, "cli-config.json", nil)
	limits, err := loadCursorLimits()
	if err != nil || limits.found {
		t.Fatalf("missing bare file: %v found %v", err, limits.found)
	}
	if err := os.WriteFile("cli-config.json", []byte(`{"permissions":{"deny":["Shell(curl)"]}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	limits, err = loadCursorLimits()
	if err != nil || !limits.found || len(limits.deny) != 1 || limits.deny[0] != "Shell(curl)" {
		t.Fatalf("%+v %v", limits, err)
	}
}

func TestCursorLimitsReportsAnUnreadablePath(t *testing.T) {
	withCursorConfig(t, "", errors.New("no home"))
	if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), "could not find") || !strings.Contains(err.Error(), "no home") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	parent := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(parent, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, filepath.Join(parent, "cli-config.json"), nil)
	if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), "could not read") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorLimitsRefusesALinkedConfig(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "real.json")
	const body = "{\"permissions\":{\"deny\":[\"Shell(curl)\"]}}\n"
	if err := os.WriteFile(target, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	link := filepath.Join(dir, "cli-config.json")
	symlinkTo(t, target, link)
	withCursorConfig(t, link, nil)
	if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "left unread") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(target); readErr != nil || string(got) != body {
		t.Fatalf("linked config changed: %q %v", got, readErr)
	}
}

func TestCursorLimitsRefusesADirectoryAndALargeFile(t *testing.T) {
	dir := t.TempDir()
	asDir := filepath.Join(dir, "cli-config.json")
	if err := os.Mkdir(asDir, 0o700); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, asDir, nil)
	if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), "not a regular file") || !strings.Contains(err.Error(), "left unread") {
		t.Fatal(err)
	}
	large := filepath.Join(t.TempDir(), "cli-config.json")
	if err := os.WriteFile(large, []byte(strings.Repeat("x", int(cursorConfigMax)+1)), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, large, nil)
	if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), "exceeds 1 MiB") || !strings.Contains(err.Error(), "left unread") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorLimitsReportsAConfigItCannotOpen(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli-config.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, path, nil)
	orig := openRegular
	t.Cleanup(func() { openRegular = orig })
	openRegular = func(*os.Root, string) (*os.File, error) { return nil, errors.New("open refused") }
	if _, err := loadCursorLimits(); err == nil || !strings.Contains(err.Error(), "could not read") || !strings.Contains(err.Error(), "open refused") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
}

func TestCursorScratchConfigRefusesAScratchRootThatIsNotADirectory(t *testing.T) {
	file := filepath.Join(t.TempDir(), "not-a-directory")
	if err := os.WriteFile(file, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	err := writeCursorScratchConfig(file, cursorLimits{found: true, deny: []string{}})
	if err == nil || !strings.Contains(err.Error(), "could not write") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(file, cursorConfigDirName)) {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(file); readErr != nil || string(got) != "x" {
		t.Fatalf("obstructing file changed: %q %v", got, readErr)
	}
}

func TestDefaultCursorUserConfigPathFollowsCursor(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	t.Setenv("USERPROFILE", home)
	t.Setenv("CURSOR_CONFIG_DIR", filepath.Join(home, "from-cursor "))
	t.Setenv("XDG_CONFIG_HOME", filepath.Join(home, "from-xdg"))
	got, err := defaultCursorUserConfigPath()
	if err != nil || got != filepath.Join(home, "from-cursor ", "cli-config.json") {
		t.Fatalf("cursor dir %s %v", got, err)
	}
	t.Setenv("CURSOR_CONFIG_DIR", "  ")
	got, err = defaultCursorUserConfigPath()
	if err != nil || got != filepath.Join(home, "from-xdg", "cursor", "cli-config.json") {
		t.Fatalf("xdg %s %v", got, err)
	}
	t.Setenv("XDG_CONFIG_HOME", " ")
	got, err = defaultCursorUserConfigPath()
	if err != nil || got != filepath.Join(home, ".cursor", "cli-config.json") {
		t.Fatalf("home %s %v", got, err)
	}
	t.Setenv("HOME", "")
	t.Setenv("USERPROFILE", "")
	if _, err := defaultCursorUserConfigPath(); err == nil || !strings.Contains(err.Error(), "is not defined") {
		t.Fatal(err)
	}
}

func TestLiveCursorDoesNotStartWhenTheUserConfigCannotBePreserved(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli-config.json")
	if err := os.WriteFile(path, []byte(`{"sandbox":{"mode":"on"}}`), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, path, nil)
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, LivePlan{Client: integrate.Cursor, Binary: "cursor-agent", Model: "auto"})
	if ran || res.HookFired || res.ToolsAnswered || res.FileEdited {
		t.Fatalf("cursor-agent ran: %+v", res)
	}
	if !strings.Contains(res.Detail, "sandbox mode cannot be preserved") || !strings.Contains(res.Detail, "cursor-agent was not run") {
		t.Fatal(res.Detail)
	}
}

func TestLiveCursorUsesTheSameRestrictionsInBothFiles(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli-config.json")
	const user = `{"permissions":{"allow":["Shell(rm)"],"deny":["Shell(curl)"]},"sandbox":{"mode":"enabled"},"approvalMode":"unrestricted"}`
	if err := os.WriteFile(path, []byte(user), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, path, nil)
	orig := cursorEnableProject
	t.Cleanup(func() { cursorEnableProject = orig })
	var project, scratch, approvedServer string
	cursorEnableProject = func(_ context.Context, repo, _, _, configDir, serverName, _, _, _ string, _ []string) error {
		approvedServer = serverName
		raw, err := os.ReadFile(filepath.Join(repo, ".cursor", "cli.json"))
		if err != nil {
			return err
		}
		project = string(raw)
		raw, err = os.ReadFile(filepath.Join(configDir, "cli-config.json"))
		if err != nil {
			return err
		}
		scratch = string(raw)
		return errors.New("stop before the client")
	}
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		prepare: func(string) {
			const updated = `{"permissions":{"deny":["Shell(wget)"]},"sandbox":{"mode":"disabled"}}`
			if err := os.WriteFile(path, []byte(updated), 0o600); err != nil {
				t.Fatal(err)
			}
		},
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, LivePlan{Client: integrate.Cursor, Binary: "cursor-agent", Model: "auto"})
	if ran {
		t.Fatal(res.Detail)
	}
	if approvedServer == "" || project != "{\"permissions\":{\"allow\":[\"Mcp("+approvedServer+":whoami)\"],\"deny\":[\"Shell(curl)\"]}}\n" {
		t.Fatalf("project %s", project)
	}
	if !strings.Contains(scratch, `"mode":"enabled"`) || !strings.Contains(scratch, `"deny":["Shell(curl)"]`) || strings.Contains(scratch, "unrestricted") || strings.Contains(scratch, "Shell(rm)") {
		t.Fatalf("scratch %s", scratch)
	}
	if !strings.Contains(res.Detail, "stop before the client") {
		t.Fatal(res.Detail)
	}
}

func TestLiveCursorDoesNotStartWhenTheScratchConfigAlreadyExists(t *testing.T) {
	path := filepath.Join(t.TempDir(), "cli-config.json")
	if err := os.WriteFile(path, []byte("{}"), 0o600); err != nil {
		t.Fatal(err)
	}
	withCursorConfig(t, path, nil)
	orig := cursorOwnerOnly
	t.Cleanup(func() { cursorOwnerOnly = orig })
	cursorOwnerOnly = func(dir string) error {
		if filepath.Base(dir) != cursorConfigDirName {
			return orig(dir)
		}
		return os.WriteFile(filepath.Join(dir, "cli-config.json"), []byte("keep\n"), 0o600)
	}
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
	if !strings.Contains(res.Detail, "could not write") || !strings.Contains(res.Detail, "cli-config.json") || !strings.Contains(res.Detail, "cursor-agent was not run") {
		t.Fatal(res.Detail)
	}
}

func TestLiveCursorDoesNotStartWhenTheConfigDirectoryCannotBeProtected(t *testing.T) {
	orig := cursorOwnerOnly
	t.Cleanup(func() { cursorOwnerOnly = orig })
	cursorOwnerOnly = func(path string) error {
		if filepath.Base(path) == cursorConfigDirName {
			return errors.New("dacl refused")
		}
		return orig(path)
	}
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
	if !strings.Contains(res.Detail, "dacl refused") || !strings.Contains(res.Detail, cursorConfigDirName) || !strings.Contains(res.Detail, "could not write") || !strings.Contains(res.Detail, "cursor-agent was not run") {
		t.Fatal(res.Detail)
	}
}

package guard

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	irisconfig "github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
	"io"
	"net/http"
	"net/http/httptest"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
)

func git(t *testing.T, dir string, args ...string) string {
	t.Helper()
	c := exec.Command("git", args...)
	c.Dir = dir
	out, err := c.CombinedOutput()
	if err != nil {
		t.Fatalf("git %v: %v: %s", args, err, out)
	}
	return string(out)
}

// realPath resolves what git resolves: /var is a link to /private/var on macOS, and the
// temporary directory on Windows runners uses a short name.
func realPath(t *testing.T, path string) string {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(path)
	if err != nil {
		t.Fatal(err)
	}
	return resolved
}

// TestMain keeps the developer's git configuration out of these repositories. A global
// commit.gpgsign otherwise makes every test commit depend on a signing tool.
func TestMain(m *testing.M) {
	for key, value := range map[string]string{"GIT_CONFIG_GLOBAL": os.DevNull, "GIT_CONFIG_NOSYSTEM": "1"} {
		if err := os.Setenv(key, value); err != nil {
			panic(err)
		}
	}
	dir, err := os.MkdirTemp("", "iris-guard-test")
	if err != nil {
		panic(err)
	}
	restore := irisconfig.SetPinnedForTest(filepath.Join(dir, "pinned-iris"))
	code := m.Run()
	restore()
	_ = os.RemoveAll(dir)
	os.Exit(code)
}

func TestInstallRemove(t *testing.T) {
	for _, custom := range []string{"", "relative hooks", "absolute"} {
		t.Run(custom, func(t *testing.T) {
			dir := realPath(t, t.TempDir())
			git(t, dir, "init")
			git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
			linked := filepath.Join(realPath(t, t.TempDir()), "linked")
			git(t, dir, "worktree", "add", "-b", "linked", linked)
			if custom != "" {
				p := custom
				if custom == "absolute" {
					p = filepath.Join(dir, "absolute hooks")
				}
				git(t, dir, "config", "core.hooksPath", p)
			}
			ctx := context.Background()
			nested := filepath.Join(linked, "nested")
			if err := os.MkdirAll(nested, 0755); err != nil {
				t.Fatal(err)
			}
			p, err := hookPath(ctx, nested)
			if err != nil {
				t.Fatal(err)
			}
			if custom == "" && p != filepath.Join(dir, ".git", "hooks", "pre-commit") {
				t.Fatalf("wrong shared hooks path %s", p)
			}
			if custom == "relative hooks" && p != filepath.Join(linked, custom, "pre-commit") {
				t.Fatalf("wrong relative hooks path %s", p)
			}
			if err = os.MkdirAll(filepath.Dir(p), 0755); err != nil {
				t.Fatal(err)
			}
			original := []byte("#!/bin/sh\nexit 7\n")
			if err = os.WriteFile(p, original, 0755); err != nil {
				t.Fatal(err)
			}
			for range 2 {
				if err = Install(ctx, nested, testIris); err != nil {
					t.Fatal(err)
				}
			}
			backup, err := os.ReadFile(p + ".iris-original")
			if err != nil || !bytes.Equal(original, backup) {
				t.Fatalf("backup %s: %v", backup, err)
			}
			if err = os.WriteFile(p, []byte("user changed hook"), 0755); err != nil {
				t.Fatal(err)
			}
			if Remove(ctx, nested) == nil {
				t.Fatal("removed changed hook")
			}
			if err = os.WriteFile(p, wrapper(testIris, true), 0755); err != nil {
				t.Fatal(err)
			}
			if err = Remove(ctx, nested); err != nil {
				t.Fatal(err)
			}
			if Remove(ctx, nested) == nil {
				t.Fatal("removed the restored original hook")
			}
			if !bytes.Equal(mustRead(t, p), original) {
				t.Fatal("original not restored")
			}
		})
	}
}
func mustRead(t *testing.T, p string) []byte {
	t.Helper()
	b, err := os.ReadFile(p)
	if err != nil {
		t.Fatal(err)
	}
	return b
}

func TestInstallWithoutExistingHook(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init")
	ctx := context.Background()
	if err := Install(ctx, dir, testIris); err != nil {
		t.Fatal(err)
	}
	if err := Remove(ctx, dir); err != nil {
		t.Fatal(err)
	}
	if err := Remove(ctx, dir); err != nil {
		t.Fatal(err)
	}
}

type config struct{ address string }

func (c config) HubURL() string       { return c.address }
func (config) Token() (string, error) { return "test-token", nil }

func TestCheckStagedRenameAndHubFailure(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init")
	git(t, dir, "remote", "add", "origin", "https://example.com/shop.git")
	const held = "held name/[slug].tsx"
	old := filepath.Join(dir, filepath.FromSlash(held))
	seed(t, old, "data")
	git(t, dir, "add", ".")
	git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")
	git(t, dir, "mv", held, "renamed")
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	registered, err := s.Call(ctx, "sessions", store.Request{Client: "codex", Host: "holder", SessionID: "holder", Cwd: "/other", Worktree: "/other", RemoteURL: "https://example.com/shop.git"})
	if err != nil {
		t.Fatal(err)
	}
	_, err = s.Call(ctx, "claim", store.Request{ExecutionID: registered["execution_id"].(string), Generation: registered["generation"].(int64), Key: "claim", Path: "held name", Kind: "prefix"})
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	u, _ := url.Parse("http://" + server.Listener.Addr().String())
	server.Config.Handler = hub.New(s, "test-token", []string{u.Host})
	server.Start()
	defer server.Close()
	client := &hubclient.Client{Config: config{server.URL}}
	message, err := Check(ctx, dir, client)
	if err != nil || !strings.Contains(message, held+" is held by") {
		t.Fatalf("staged old rename path not blocked: %q %v", message, err)
	}
	git(t, dir, "reset", "--hard", "HEAD")
	if err = os.WriteFile(old, []byte("unstaged"), 0600); err != nil {
		t.Fatal(err)
	}
	message, err = Check(ctx, dir, client)
	if err != nil || message != "" {
		t.Fatalf("unstaged path checked: %q %v", message, err)
	}
	git(t, dir, "add", ".")
	server.Close()
	if _, err = Check(ctx, dir, client); err == nil {
		t.Fatal("unreachable hub not reported")
	}
}

func TestCheckLinkedWorktreeCannotClaimTheHoldersSession(t *testing.T) {
	dir := realPath(t, t.TempDir())
	git(t, dir, "init")
	git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
	linked := filepath.Join(realPath(t, t.TempDir()), "linked")
	git(t, dir, "worktree", "add", "-b", "linked", linked)
	for _, worktree := range []string{dir, linked} {
		if err := os.WriteFile(filepath.Join(worktree, "held"), []byte("staged"), 0600); err != nil {
			t.Fatal(err)
		}
		git(t, worktree, "add", "held")
	}
	repo, err := gitinfo.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	holder, err := s.Call(ctx, "sessions", store.Request{Client: "claude", Host: host, SessionID: "holder-session", Cwd: dir, Worktree: repo.Worktree, WorktreeID: repo.WorktreeID, CommonDir: repo.CommonDir, RootCommit: repo.RootCommit, Source: "hook"})
	if err != nil {
		t.Fatal(err)
	}
	proof := store.Request{ExecutionID: holder["execution_id"].(string), Generation: holder["generation"].(int64), Key: "held", Path: "held", Kind: "exact"}
	claim, err := s.Call(ctx, "claim", proof)
	if err != nil {
		t.Fatal(err)
	}
	server := httptest.NewUnstartedServer(nil)
	u, _ := url.Parse("http://" + server.Listener.Addr().String())
	server.Config.Handler = hub.New(s, "test-token", []string{u.Host})
	server.Start()
	defer server.Close()
	client := &hubclient.Client{Config: config{server.URL}}
	if message, err := Check(ctx, dir, client); err != nil || message != "" {
		t.Fatalf("same checkout was refused: %q %v", message, err)
	}
	// Inherited or copied session markers cannot turn another checkout into the holder.
	t.Setenv("IRIS_EXECUTION", proof.ExecutionID)
	t.Setenv("CLAUDE_CODE_SESSION_ID", "holder-session")
	message, err := Check(ctx, linked, client)
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{
		"held is held by ",
		"The guard cannot identify the committing session.",
		"If this is your session in another worktree",
		fmt.Sprintf(`call the release tool with {"fence":%v} from that session, then retry the commit.`, claim["fence"]),
		"Otherwise message the holder with the send tool",
	} {
		if !strings.Contains(message, want) {
			t.Errorf("refusal %q does not contain %q", message, want)
		}
	}
	proof.Fence = claim["fence"].(int64)
	if _, err := s.Call(ctx, "release", proof); err != nil {
		t.Fatal(err)
	}
	if message, err := Check(ctx, linked, client); err != nil || message != "" {
		t.Fatalf("retry after the holder released the claim was refused: %q %v", message, err)
	}
}

// Check is the decision an older guard can make: it sees message and not
// advisories. Against a real hub, that allows only the exempt automatic overlap.
// An explicit claim is a refusal, and so is an automatic claim from a session
// that never sent a WorktreeID while the repository is worktree-scoped.
func TestAnOldGuardAllowsOnlyAnExemptAutomaticOverlap(t *testing.T) {
	dir := realPath(t, t.TempDir())
	git(t, dir, "init")
	git(t, dir, "remote", "add", "origin", "https://example.com/guard.git")
	git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "init")
	linked := filepath.Join(realPath(t, t.TempDir()), "linked")
	git(t, dir, "worktree", "add", "-b", "linked", linked)
	repo, err := gitinfo.Find(dir)
	if err != nil {
		t.Fatal(err)
	}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	holder, err := s.Call(ctx, "sessions", store.Request{Client: "codex", Host: host, SessionID: "holder", Cwd: repo.Worktree, Worktree: repo.Worktree, WorktreeID: repo.WorktreeID, CommonDir: repo.CommonDir, RemoteURL: repo.RemoteURL, RootCommit: repo.RootCommit, Source: "hook"})
	if err != nil {
		t.Fatal(err)
	}
	repoID := holder["repository_id"].(string)
	if _, err = s.Call(ctx, "policy", store.Request{RepositoryID: repoID, ClaimAutoScope: "worktree"}); err != nil {
		t.Fatal(err)
	}
	proof := store.Request{ExecutionID: holder["execution_id"].(string), Generation: holder["generation"].(int64)}
	touch := proof
	touch.ToolCallID, touch.Paths = "held", []string{"held.go"}
	if out, err := s.Call(ctx, "touch", touch); err != nil || out["action"] != "allow" {
		t.Fatal(out, err)
	}
	if err = os.WriteFile(filepath.Join(linked, "held.go"), []byte("package held\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, linked, "add", "held.go")
	server := httptest.NewUnstartedServer(nil)
	u, _ := url.Parse("http://" + server.Listener.Addr().String())
	server.Config.Handler = hub.New(s, "test-token", []string{u.Host})
	server.Start()
	defer server.Close()
	client := &hubclient.Client{Config: config{server.URL}}

	report, err := Classify(ctx, linked, client)
	if err != nil || report.Message != "" || len(report.Advisories) != 1 || report.Advisories[0].Path != "held.go" {
		t.Fatalf("exempt overlap: %+v %v", report, err)
	}
	if message, err := Check(ctx, linked, client); err != nil || message != "" {
		t.Fatalf("old guard refused the exempt overlap: %q %v", message, err)
	}
	if _, err = s.Call(ctx, "claim", store.Request{ExecutionID: proof.ExecutionID, Generation: proof.Generation, Key: "wide", Path: "held.go", Kind: "exact"}); err != nil {
		t.Fatal(err)
	}
	explicit, err := Classify(ctx, linked, client)
	if err != nil || explicit.Message == "" || len(explicit.Advisories) != 0 {
		t.Fatalf("explicit claim: %+v %v", explicit, err)
	}
	if message, err := Check(ctx, linked, client); err != nil || message == "" {
		t.Fatalf("old guard allowed an explicit claim: %q %v", message, err)
	}

	old, err := s.Call(ctx, "sessions", store.Request{Client: "codex", Host: host, SessionID: "old", Cwd: repo.Worktree, Worktree: repo.Worktree, CommonDir: repo.CommonDir, RemoteURL: repo.RemoteURL, RootCommit: repo.RootCommit, Source: "hook"})
	if err != nil || old["repository_id"] != repoID {
		t.Fatal("old session split the repository", old, err)
	}
	oldTouch := store.Request{ExecutionID: old["execution_id"].(string), Generation: old["generation"].(int64), ToolCallID: "old", Paths: []string{"legacy.go"}}
	if out, err := s.Call(ctx, "touch", oldTouch); err != nil || out["action"] != "allow" {
		t.Fatal(out, err)
	}
	git(t, linked, "rm", "--cached", "held.go")
	if err = os.WriteFile(filepath.Join(linked, "legacy.go"), []byte("package legacy\n"), 0600); err != nil {
		t.Fatal(err)
	}
	git(t, linked, "add", "legacy.go")
	legacy, err := Classify(ctx, linked, client)
	if err != nil || legacy.Message == "" || len(legacy.Advisories) != 0 {
		t.Fatalf("claim without a worktree id was exempt: %+v %v", legacy, err)
	}
	if message, err := Check(ctx, linked, client); err != nil || message == "" {
		t.Fatalf("old guard allowed a claim with no worktree id: %q %v", message, err)
	}
}

func TestInstalledHookChainsAndStopsOnDenial(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init")
	bin := t.TempDir()
	source := filepath.Join(bin, "fake.go")
	if err := os.WriteFile(source, []byte("package main\nimport (\"os\";\"strconv\")\nfunc main(){ code,_:=strconv.Atoi(os.Getenv(\"IRIS_GUARD_TEST_EXIT\")); os.Exit(code) }\n"), 0600); err != nil {
		t.Fatal(err)
	}
	name := "iris"
	if runtime.GOOS == "windows" {
		name += ".exe"
	}
	build := exec.Command("go", "build", "-o", filepath.Join(bin, name), source)
	if out, err := build.CombinedOutput(); err != nil {
		t.Fatalf("fake iris: %v: %s", err, out)
	}
	t.Setenv("PATH", bin+string(os.PathListSeparator)+os.Getenv("PATH"))
	p, err := hookPath(context.Background(), dir)
	if err != nil {
		t.Fatal(err)
	}
	original := []byte("#!/bin/sh\nprintf called > chain-ran\nexit 7\n")
	if err = os.WriteFile(p, original, 0755); err != nil {
		t.Fatal(err)
	}
	if err = Install(context.Background(), dir, filepath.Join(bin, name)); err != nil {
		t.Fatal(err)
	}
	commit := func() {
		t.Helper()
		cmd := exec.Command("git", "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "--allow-empty", "-m", "test")
		cmd.Dir = dir
		if out, err := cmd.CombinedOutput(); err == nil {
			t.Fatalf("hook should block commit: %s", out)
		}
	}
	t.Setenv("IRIS_GUARD_TEST_EXIT", "0")
	commit()
	marker := filepath.Join(dir, "chain-ran")
	if _, err = os.Stat(marker); err != nil {
		t.Fatalf("original hook did not run: %v", err)
	}
	if err = os.Remove(marker); err != nil {
		t.Fatal(err)
	}
	t.Setenv("IRIS_GUARD_TEST_EXIT", "1")
	commit()
	if _, err = os.Stat(marker); !os.IsNotExist(err) {
		t.Fatalf("original hook ran after Iris denied: %v", err)
	}
}

func TestClassifyChecksUsableStagedPathsAgainstOlderHub(t *testing.T) {
	dir := realPath(t, t.TempDir())
	git(t, dir, "init")
	git(t, dir, "remote", "add", "origin", "https://example.com/odd-guard.git")
	seed(t, filepath.Join(dir, "app", "[slug]", "page.tsx"), "export default function Page() {}\n")
	seed(t, filepath.Join(dir, "held.go"), "package held\n")
	git(t, dir, "add", ".")

	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	ctx := context.Background()
	registered, err := s.Call(ctx, "sessions", store.Request{
		Client: "codex", Host: "holder", SessionID: "holder",
		Cwd: "/other", Worktree: "/other", RemoteURL: "https://example.com/odd-guard.git",
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Call(ctx, "claim", store.Request{
		ExecutionID: registered["execution_id"].(string), Generation: registered["generation"].(int64),
		Key: "held", Path: "held.go", Kind: "exact",
	}); err != nil {
		t.Fatal(err)
	}

	// Simulate an older (pre-#712) hub that refuses the entire /v1/guard/check request
	// when any path contains glob or colon syntax.
	server := httptest.NewUnstartedServer(nil)
	u, _ := url.Parse("http://" + server.Listener.Addr().String())
	realHub := hub.New(s, "test-token", []string{u.Host})
	server.Config.Handler = olderGuardHub(realHub, true)
	server.Start()
	defer server.Close()
	client := &hubclient.Client{Config: config{server.URL}}

	report, err := Classify(ctx, dir, client)
	if err != nil {
		t.Fatalf("Classify failed as a whole against older hub: %v", err)
	}
	if !strings.Contains(report.Message, "held.go is held by") {
		t.Fatalf("usable staged conflict missed: %+v", report)
	}
	if !slices.Equal(report.UncheckedPaths, []string{"app/[slug]/page.tsx"}) {
		t.Fatalf("unchecked = %v, want [app/[slug]/page.tsx]", report.UncheckedPaths)
	}
}

func TestGuardMixedVersionHubAndClientCompatibility(t *testing.T) {
	ctx := context.Background()
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	const remote = "https://example.com/mixed-guard.git"
	registered, err := s.Call(ctx, "sessions", store.Request{
		Client: "codex", Host: "holder", SessionID: "holder",
		Cwd: "/other", Worktree: "/other", RemoteURL: remote,
	})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = s.Call(ctx, "claim", store.Request{
		ExecutionID: registered["execution_id"].(string), Generation: registered["generation"].(int64),
		Key: "held", Path: "held.go", Kind: "exact",
	}); err != nil {
		t.Fatal(err)
	}
	if _, err = s.Call(ctx, "claim", store.Request{
		ExecutionID: registered["execution_id"].(string), Generation: registered["generation"].(int64),
		Key: "route", Path: "app", Kind: "prefix",
	}); err != nil {
		t.Fatal(err)
	}

	req := hubclient.CheckRequest{Host: "committer", Worktree: "/committer", RemoteURL: remote}

	// 1. Old client + new hub: old client sends mixed paths and decodes only legacy fields.
	newSrv := httptest.NewUnstartedServer(nil)
	u, _ := url.Parse("http://" + newSrv.Listener.Addr().String())
	realHub := hub.New(s, "test-token", []string{u.Host})
	newSrv.Config.Handler = realHub
	newSrv.Start()
	defer newSrv.Close()
	newClient := &hubclient.Client{Config: config{newSrv.URL}}

	var oldMixed struct {
		Message   string            `json:"message"`
		Conflicts []hubclient.Claim `json:"conflicts"`
	}
	r := req
	r.Paths = []string{"a:1.txt", `back\slash`, "held.go"}
	if err := newClient.Do(ctx, http.MethodPost, "/v1/guard/check", r, &oldMixed); err != nil {
		t.Fatalf("old client + new hub mixed conflict failed: %v", err)
	}
	if len(oldMixed.Conflicts) != 1 || !strings.Contains(oldMixed.Message, "held.go is held by") {
		t.Fatalf("old client + new hub missed conflict: %+v", oldMixed)
	}

	// Old client + new hub on conflict-free mixed paths: message stays empty so it allows.
	var oldFree struct {
		Message   string            `json:"message"`
		Conflicts []hubclient.Claim `json:"conflicts"`
	}
	r.Paths = []string{"a:1.txt", "free.go"}
	if err := newClient.Do(ctx, http.MethodPost, "/v1/guard/check", r, &oldFree); err != nil {
		t.Fatalf("old client + new hub free mixed failed: %v", err)
	}
	if oldFree.Message != "" || len(oldFree.Conflicts) != 0 {
		t.Fatalf("old client + new hub refused conflict-free mixed paths: %+v", oldFree)
	}

	// Old client + new hub on all-unusable paths: returns bad_request so old guard warns.
	r.Paths = []string{"a:1.txt"}
	if err := newClient.Do(ctx, http.MethodPost, "/v1/guard/check", r, &oldFree); !hubclient.IsCode(err, "bad_request") {
		t.Fatalf("old client + new hub all-unusable err = %v, want bad_request", err)
	}

	// New client + new hub on all-unusable paths: falls back to empty check and reports unchecked.
	res, err := checkPaths(ctx, newClient, r)
	if err != nil || res.Message != "" || !slices.Equal(res.UncheckedPaths, []string{"a:1.txt"}) {
		t.Fatalf("new client + new hub all-unusable = %+v %v", res, err)
	}

	// 2. New client + #712-era older hub (accepts [slug], refuses a:1.txt and backslash whole-list).
	midSrv := httptest.NewUnstartedServer(nil)
	midU, _ := url.Parse("http://" + midSrv.Listener.Addr().String())
	midSrv.Config.Handler = olderGuardHub(hub.New(s, "test-token", []string{midU.Host}), false)
	midSrv.Start()
	defer midSrv.Close()
	midClient := &hubclient.Client{Config: config{midSrv.URL}}

	r.Paths = []string{"a:1.txt", `back\slash`, "app/[slug]/page.tsx"}
	res, err = checkPaths(ctx, midClient, r)
	if err != nil || !strings.Contains(res.Message, "app/[slug]/page.tsx is held by") || !slices.Equal(res.UncheckedPaths, []string{"a:1.txt", `back\slash`}) {
		t.Fatalf("new client + #712 hub = %+v %v", res, err)
	}

	// 3. New client + pre-#712 older hub (refuses both a:1.txt and [slug] whole-list).
	oldSrv := httptest.NewUnstartedServer(nil)
	oldU, _ := url.Parse("http://" + oldSrv.Listener.Addr().String())
	oldSrv.Config.Handler = olderGuardHub(hub.New(s, "test-token", []string{oldU.Host}), true)
	oldSrv.Start()
	defer oldSrv.Close()
	oldClient := &hubclient.Client{Config: config{oldSrv.URL}}

	r.Paths = []string{"a:1.txt", "app/[slug]/page.tsx", "held.go"}
	res, err = checkPaths(ctx, oldClient, r)
	if err != nil || !strings.Contains(res.Message, "held.go is held by") || !slices.Equal(res.UncheckedPaths, []string{"a:1.txt", "app/[slug]/page.tsx"}) {
		t.Fatalf("new client + pre-#712 hub = %+v %v", res, err)
	}

	// 4. Non-path bad_request is returned unchanged without infinite retries.
	alwaysBad := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "application/json")
		w.WriteHeader(http.StatusBadRequest)
		_, _ = w.Write([]byte(`{"error":{"code":"bad_request","message":"host required","details":{}}}`))
	}))
	defer alwaysBad.Close()
	r.Paths = []string{"a:1.txt", "held.go"}
	if _, err := checkPaths(ctx, &hubclient.Client{Config: config{alwaysBad.URL}}, r); !hubclient.IsCode(err, "bad_request") {
		t.Fatalf("non-path bad_request err = %v", err)
	}

	// 5. Non-bad_request error on retry stops immediately and surfaces that error.
	calls := 0
	badThenDenied := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		calls++
		w.Header().Set("Content-Type", "application/json")
		if calls == 1 {
			w.WriteHeader(http.StatusBadRequest)
			_, _ = w.Write([]byte(`{"error":{"code":"bad_request","message":"bad path","details":{}}}`))
			return
		}
		w.WriteHeader(http.StatusUnauthorized)
		_, _ = w.Write([]byte(`{"error":{"code":"unauthorized","message":"revoked","details":{}}}`))
	}))
	defer badThenDenied.Close()
	if _, err := checkPaths(ctx, &hubclient.Client{Config: config{badThenDenied.URL}}, r); !hubclient.IsCode(err, "unauthorized") {
		t.Fatalf("retry non-bad_request err = %v", err)
	}
}

func TestGuardPathUsableMatchesStoreRules(t *testing.T) {
	for _, bad := range []string{"", ".", "/abs", "../escape", "sub/../other", `a\b`, "nul\x00", "a:1.txt", "C:/drive", "./C:/drive"} {
		if guardPathUsable(bad, false) || guardPathUsable(bad, true) {
			t.Errorf("guardPathUsable(%q) accepted unusable path", bad)
		}
	}
	for _, literal := range []string{"app/[slug]/page.tsx", "1:/file", "dir/a:b.txt", "file*?.txt"} {
		if !guardPathUsable(literal, false) {
			t.Errorf("guardPathUsable(%q, false) rejected valid literal path", literal)
		}
		if guardPathUsable(literal, true) {
			t.Errorf("guardPathUsable(%q, true) accepted legacy-disallowed path", literal)
		}
	}
	for _, plain := range []string{"held.go", "src/sub/file.go"} {
		if !guardPathUsable(plain, false) || !guardPathUsable(plain, true) {
			t.Errorf("guardPathUsable(%q) rejected ordinary path", plain)
		}
	}
}

// olderGuardHub wraps a real hub to refuse the whole /v1/guard/check list when any path
// fails either the #712 rules (legacy=false) or the pre-#712 rules (legacy=true).
func olderGuardHub(next http.Handler, legacy bool) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		body, err := io.ReadAll(r.Body)
		if err != nil {
			http.Error(w, err.Error(), http.StatusInternalServerError)
			return
		}
		var req hubclient.CheckRequest
		if err := json.Unmarshal(body, &req); err == nil {
			for _, p := range req.Paths {
				bad := strings.ContainsAny(p, "\\\x00") || strings.HasPrefix(p, "/") ||
					(len(p) >= 2 && p[1] == ':' && (('A' <= p[0] && p[0] <= 'Z') || ('a' <= p[0] && p[0] <= 'z')))
				if legacy {
					bad = bad || strings.ContainsAny(p, "*?[]:")
				}
				if bad {
					w.Header().Set("Content-Type", "application/json")
					w.WriteHeader(http.StatusBadRequest)
					_, _ = w.Write([]byte(`{"error":{"code":"bad_request","message":"claim path must be a relative POSIX path without globs","details":{}}}`))
					return
				}
			}
		}
		r.Body = io.NopCloser(bytes.NewReader(body))
		next.ServeHTTP(w, r)
	})
}

// Git commits a staged submodule even where the configuration hides it from a diff.
func TestAStagedSubmoduleIsCheckedWhenConfigurationIgnoresIt(t *testing.T) {
	dir := t.TempDir()
	git(t, dir, "init")
	seed(t, filepath.Join(dir, ".gitmodules"), "[submodule \"lib\"]\n\tpath = lib\n\turl = https://example.com/lib.git\n")
	git(t, dir, "config", "submodule.lib.ignore", "all")
	git(t, dir, "add", ".gitmodules")
	git(t, dir, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-m", "init")
	git(t, dir, "update-index", "--add", "--cacheinfo", "160000,"+strings.TrimSpace(git(t, dir, "rev-parse", "HEAD"))+",lib")
	paths, err := staged(t.Context(), dir)
	if err != nil || len(paths) != 1 || paths[0] != "lib" {
		t.Fatalf("staged paths = %q, %v; want lib", paths, err)
	}
}

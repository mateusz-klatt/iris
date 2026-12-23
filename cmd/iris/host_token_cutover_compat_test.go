//go:build compat

package main

import (
	"bufio"
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"net/http/httputil"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/compattest"
	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/modelcontextprotocol/go-sdk/mcp"
)

func TestCompatHostTokenCutover(t *testing.T) {
	// A real process tuple lets both old and current watch bind through their
	// normal Claude paths. No Iris execution or config overrides are inherited.
	if _, child := compattest.RunUnderParent(t, "claude", os.Environ()); !child {
		return
	}
	root := compattest.RepoRoot(t)
	history := filepath.Join(t.TempDir(), "history")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	// Worktree add/remove will only update the scratch clone's Git metadata.
	cutoverGit(t, gitPath, root, "clone", "--shared", "--no-checkout", root, history)
	current := compattest.BuildCurrent(t)
	refs := []compattest.Ref{
		compattest.HistoricalRefs["v0.1.15"],
		{Name: "v0.1.17", Commit: "14bcfaf1ad31a1616ce811d4bfcf9e7668060e7c"},
		{Name: "v0.1.19", Commit: "ab609a3e8d3302b656d73a9a3920e889eb6b134f"},
	}
	clients := make(map[string]string, len(refs))
	for _, ref := range refs {
		clients[ref.Name] = compattest.BuildHistorical(t, history, ref)
	}
	data := t.TempDir()
	db := filepath.Join(data, "iris.db")
	ownerPath := filepath.Join(data, "owner.token")
	key := db + ".console.key"
	marker := filepath.Join(data, "host-tokens")
	pre := cutoverStartHub(t, clients["v0.1.19"], db, ownerPath, "", false, "")
	legacy := cutoverMint(t, clients["v0.1.19"], pre.url, ownerPath, "legacy", "")
	owner := strings.TrimSpace(string(cutoverRead(t, ownerPath)))
	pre.stop()
	if _, err := config.ConsoleKey(key); err != nil {
		t.Fatal(err)
	}
	live := cutoverStartHub(t, current, db, ownerPath, "", false, "")
	cutoverInventory(t, current, live.url, ownerPath, "compatibility", "legacy\tactive\thost_id=unbound")
	t.Log("v0.1.19 database upgraded in compatibility with its active legacy row")

	// Binaries from before host_id support send the OS hostname. The shared
	// home-ID case below separately verifies configured logical IDs.
	native, err := os.Hostname()
	if err != nil || !config.ValidHostID(native) {
		t.Fatal("a valid OS hostname is required for pre-binding clients")
	}
	nativeBound := cutoverMint(t, current, live.url, ownerPath, "native-bound", native)
	win := cutoverMint(t, current, live.url, ownerPath, "home-windows", "home")
	wsl := cutoverMint(t, current, live.url, ownerPath, "home-wsl", "home")
	other := cutoverMint(t, current, live.url, ownerPath, "other-host", "elsewhere")
	credentials := []struct{ label, secret string }{
		{"owner", owner}, {"legacy", legacy}, {"bound", nativeBound},
	}
	for _, name := range []string{"current", "v0.1.15", "v0.1.17", "v0.1.19"} {
		bin := current
		if name != "current" {
			bin = clients[name]
		}
		for _, credential := range credentials {
			t.Run("compatibility/"+name+"/"+credential.label, func(t *testing.T) {
				c := newCutoverClient(t, bin, gitPath, live.url, name+"-"+credential.label, "", credential.secret)
				c.exercise(t)
			})
		}
	}
	t.Run("live_replacement", func(t *testing.T) {
		c := newCutoverClient(t, current, gitPath, live.url, "replacement", "home", legacy)
		id := c.register(t)
		shim := c.mcp(t)
		watch := c.watch(t)
		c.admitted(t, legacy, id)
		c.claim(t, shim, "before.txt")

		cutoverPrivate(t, c.token, []byte(win))
		c.claim(t, shim, "after.txt")
		c.mail(t, shim, watch, "after replacement", id)
		c.assertBearer(t, "claim", win)
		c.assertBearer(t, "mail", win)
		select {
		case <-c.admissions:
			t.Fatal("the open watch unexpectedly reconnected during file replacement")
		default:
		}
		cutoverRevoke(t, current, live.url, ownerPath, "legacy")
		c.admitted(t, win, id)
		c.claim(t, shim, "after-revocation.txt")
		c.mail(t, shim, watch, "after revocation", id)
		t.Log("hook and MCP kept the execution; watch stayed open on replacement and reconnected with the bound token after revocation")
	})
	t.Run("shared_home", func(t *testing.T) {
		newCutoverClient(t, current, gitPath, live.url, "windows", "home", win).exercise(t)
		wslClient := newCutoverClient(t, current, gitPath, live.url, "wsl", "home", wsl)
		wslClient.exercise(t)
		cutoverRevoke(t, current, live.url, ownerPath, "home-windows")
		wslClient.exercise(t)
		cutoverRequest(t, live.url, win, "/v1/agents", http.StatusUnauthorized, "")
		t.Log("both same-host labels worked; revoking Windows blocked its credential and left WSL working")
	})
	t.Run("host_mismatch", func(t *testing.T) {
		c := newCutoverClient(t, current, gitPath, live.url, "mismatch", "home", other)
		c.refused(t, "host_mismatch")
		c.host = "elsewhere"
		c.exercise(t)
		out, _ := c.run(t, "", "doctor")
		if !strings.Contains(out, "token scope: bound") {
			t.Fatal("doctor did not confirm the now-matching bound token")
		}
	})

	cutoverMint(t, current, live.url, ownerPath, "forgotten", "")
	live.stop()
	cutoverStartHub(t, current, db, ownerPath, "", true, "cannot start with active unbound host tokens")
	if _, err := os.Stat(marker); !errors.Is(err, os.ErrNotExist) {
		t.Fatal("refusal must leave no enforcement marker")
	}
	live = cutoverStartHub(t, current, db, ownerPath, "", false, "")
	cutoverInventory(t, current, live.url, ownerPath, "compatibility", "forgotten\tactive\thost_id=unbound")
	t.Log("active legacy token refused enforced startup, left no marker and allowed compatibility restart")
	cutoverRevoke(t, current, live.url, ownerPath, "forgotten")
	before := t.TempDir()
	backup := filepath.Join(before, "iris.db")
	backupOwner := filepath.Join(before, "owner.token")
	cmd := cutoverCommand(t, current, before, "", "", "", "admin", "backup", db, backup)
	if err := cmd.Run(); err != nil {
		t.Fatalf("admin backup: %v", err)
	}
	cutoverPrivate(t, backupOwner, cutoverRead(t, ownerPath))
	cutoverPrivate(t, backup+".console.key", cutoverRead(t, key))
	live.stop()

	var secret [32]byte
	_, _ = rand.Read(secret[:])
	newOwner := hex.EncodeToString(secret[:])
	cutoverPrivate(t, ownerPath, []byte(newOwner))
	live = cutoverStartHub(t, current, db, ownerPath, "", true, "")
	cutoverInventory(t, current, live.url, ownerPath, "enforced", "home-wsl\tactive\thost_id=\"home\"")
	cutoverRequest(t, live.url, owner, "/v1/tokens", http.StatusUnauthorized, "")
	cutoverRequest(t, live.url, newOwner, "/v1/agents", http.StatusUnauthorized, "host_binding_required")
	out, stderr, err := cutoverToken(t, current, live.url, ownerPath, "add", "unbound")
	if err == nil || out != "" || !strings.Contains(stderr, "A host ID is required") {
		t.Fatal("enforced hub did not refuse an unbound mint")
	}
	t.Log("rotated owner can list tokens, cannot coordinate or mint an unbound token; old owner is rejected")
	for _, ref := range refs {
		t.Run("enforced/"+ref.Name, func(t *testing.T) {
			newCutoverClient(t, clients[ref.Name], gitPath, live.url, "enforced-"+ref.Name, "", nativeBound).exercise(t)
		})
	}
	t.Run("enforced/current", func(t *testing.T) {
		newCutoverClient(t, current, gitPath, live.url, "enforced-current", "home", wsl).exercise(t)
	})
	var repaired string
	t.Run("forgotten_owner_and_repair", func(t *testing.T) {
		c := newCutoverClient(t, current, gitPath, live.url, "forgotten-owner", "home", owner)
		c.refused(t, "unauthorized")
		cutoverPrivate(t, c.token, []byte(newOwner))
		c.refused(t, "host_binding_required")
		repaired = cutoverMint(t, current, live.url, ownerPath, "repaired", "home")
		cutoverPrivate(t, c.token, []byte(repaired))
		c.exercise(t)
	})
	live.stop()
	live = cutoverStartHub(t, current, db, ownerPath, "", false, "")
	cutoverInventory(t, current, live.url, ownerPath, "enforced", "repaired\tactive")
	t.Log("restart without --require-host-tokens remained enforced")
	live.stop()
	if err := os.Rename(marker, marker+".away"); err != nil {
		t.Fatal(err)
	}
	live = cutoverStartHub(t, current, db, ownerPath, "", false, "")
	cutoverInventory(t, current, live.url, ownerPath, "enforced", "repaired\tactive")
	if _, err := os.Stat(marker); err != nil {
		t.Fatal("enforced restart did not republish the missing marker")
	}
	live.stop()
	t.Log("removing the marker alone kept SQLite enforcement and startup republished the marker")

	// Use a disposable copy here so that the standalone restore below starts
	// with exactly the original backup, owner file, console key and no floor.
	underFloor := filepath.Join(t.TempDir(), "iris.db")
	cutoverPrivate(t, underFloor, cutoverRead(t, backup))
	cutoverStartHub(t, current, underFloor, ownerPath, marker, false, "an enforced restore requires revocation of all copied host tokens")
	t.Log("marked compatibility backup under the kept floor refused startup with copied active bound tokens")

	restored := cutoverStartHub(t, current, backup, backupOwner, "", false, "")
	cutoverInventory(t, current, restored.url, backupOwner, "compatibility", "home-wsl\tactive\thost_id=\"home\"")
	cutoverRequest(t, restored.url, newOwner, "/v1/tokens", http.StatusUnauthorized, "")
	if repaired != "" {
		cutoverRequest(t, restored.url, repaired, "/v1/agents", http.StatusUnauthorized, "")
	}
	t.Run("independent_compatibility_restore", func(t *testing.T) {
		newCutoverClient(t, current, gitPath, restored.url, "restored-bound", "home", wsl).exercise(t)
		newCutoverClient(t, current, gitPath, restored.url, "restored-owner", "home", owner).exercise(t)
	})
}

func cutoverEnv(home string) []string {
	env := compattest.ScrubEnv(os.Environ())
	env = append(env, "APPDATA="+home, "XDG_CONFIG_HOME="+home, "HOME="+home, "USERPROFILE="+home,
		"LOCALAPPDATA="+home, "XDG_DATA_HOME="+home, "XDG_CACHE_HOME="+home,
		"HTTP_PROXY=", "HTTPS_PROXY=", "ALL_PROXY=", "NO_PROXY=*",
		"GIT_CONFIG_GLOBAL="+os.DevNull, "GIT_CONFIG_NOSYSTEM=1", "GIT_CONFIG_COUNT=0")
	return env
}

func cutoverGit(t *testing.T, gitPath, dir string, args ...string) {
	t.Helper()
	cmd := exec.CommandContext(t.Context(), gitPath, args...)
	cmd.Dir, cmd.Env = dir, cutoverEnv(t.TempDir())
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("scratch Git %s: %v\n%s", args[0], err, out)
	}
}

func cutoverCommand(t *testing.T, bin, cwd, hub, token, host string, args ...string) *exec.Cmd {
	t.Helper()
	home, cfg := t.TempDir(), ""
	switch runtime.GOOS {
	case "darwin":
		cfg = filepath.Join(home, "Library", "Application Support", "iris")
	default:
		cfg = filepath.Join(home, "iris")
	}
	if hub != "" {
		cfgFields := map[string]string{"hub_url": hub, "token_file": token}
		if host != "" {
			cfgFields["host_id"] = host
		}
		raw, err := json.Marshal(cfgFields)
		if err != nil {
			t.Fatal(err)
		}
		cutoverPrivate(t, filepath.Join(cfg, "client.json"), raw)
	}
	cmd := exec.CommandContext(t.Context(), bin, args...)
	cmd.Dir, cmd.Env = cwd, cutoverEnv(home)
	if len(args) > 0 && args[0] == "doctor" {
		// Avoid starting real installed clients to collect their versions.
		cmd.Env = append(cmd.Env, "PATH="+home)
	}
	return cmd
}

func cutoverRead(t *testing.T, path string) []byte {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	return raw
}

func cutoverPrivate(t *testing.T, path string, raw []byte) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	tmp, err := os.CreateTemp(filepath.Dir(path), ".cutover-*")
	if err != nil {
		t.Fatal(err)
	}
	if err := config.OwnerOnly(tmp.Name()); err != nil {
		_ = tmp.Close()
		t.Fatal(err)
	}
	_, writeErr := tmp.Write(raw)
	if err := errors.Join(writeErr, tmp.Close()); err != nil {
		t.Fatal(err)
	}
	if err := os.Rename(tmp.Name(), path); err != nil {
		t.Fatal(err)
	}
}

type cutoverHub struct {
	url  string
	stop func()
}

func cutoverStartHub(t *testing.T, bin, db, owner, marker string, enforce bool, refusal string) cutoverHub {
	t.Helper()
	args := []string{"serve", "--listen", "127.0.0.1:0", "--db", db, "--token-file", owner}
	if marker != "" {
		args = append(args, "--host-token-marker", marker)
	}
	if enforce {
		args = append(args, "--require-host-tokens")
	}
	cmd := cutoverCommand(t, bin, filepath.Dir(db), "", "", "", args...)
	lines, stop, exited := cutoverStart(t, cmd, true)
	var diagnostics []string
	deadline := time.After(15 * time.Second)
	for {
		var line string
		var ok bool
		select {
		case line, ok = <-lines:
		case <-deadline:
			t.Fatal("timed out waiting for hub startup or refusal")
		}
		if !ok {
			if err := <-exited; refusal == "" || err == nil || !strings.Contains(strings.Join(diagnostics, "\n"), refusal) {
				t.Fatalf("unexpected hub exit: %v, stderr: %s", err, strings.Join(diagnostics, "\n"))
			}
			return cutoverHub{}
		}
		if addr, ok := strings.CutPrefix(line, "Iris listening on "); ok {
			if refusal != "" {
				t.Fatalf("hub listened despite expected refusal %q", refusal)
			}
			return cutoverHub{url: "http://" + addr, stop: stop}
		}
		diagnostics = append(diagnostics, line)
	}
}

// cutoverStart drains either the hub's stderr or a watcher's stdout. Cleanup
// stops only the child it started and waits for it before deleting directories.
func cutoverStart(t *testing.T, cmd *exec.Cmd, hub bool) (<-chan string, func(), <-chan error) {
	t.Helper()
	pipe := cmd.StdoutPipe
	if hub {
		pipe = cmd.StderrPipe
	}
	r, err := pipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatal(err)
	}
	lines, exited, done, stopping := make(chan string, 64), make(chan error, 1), make(chan struct{}), make(chan struct{})
	go func() {
		s := bufio.NewScanner(r)
		for s.Scan() {
			select {
			case lines <- s.Text():
			case <-stopping:
			}
		}
		close(lines)
		exited <- cmd.Wait()
		close(done)
	}()
	stop := func() {
		select {
		case <-stopping:
			return
		default:
			close(stopping)
		}
		if runtime.GOOS == "windows" || !hub || cmd.Process.Signal(os.Interrupt) != nil {
			_ = cmd.Process.Kill()
		}
		select {
		case <-done:
		case <-time.After(5 * time.Second):
			_ = cmd.Process.Kill()
			<-done
		}
	}
	t.Cleanup(stop)
	return lines, stop, exited
}

func cutoverToken(t *testing.T, bin, hub, owner string, args ...string) (string, string, error) {
	t.Helper()
	// Older binaries have no --owner-token-file option, so their isolated
	// client.json points at the owner file. Current commands use the option.
	tokenArgs := []string{"token"}
	if !strings.Contains(filepath.Base(bin), "iris-v0.1.") {
		tokenArgs = append(tokenArgs, "--owner-token-file", owner)
	}
	cmd := cutoverCommand(t, bin, filepath.Dir(owner), hub, owner, "", append(tokenArgs, args...)...)
	var stderr bytes.Buffer
	cmd.Stderr = &stderr
	out, err := cmd.Output()
	return strings.TrimSpace(string(out)), stderr.String(), err
}

func cutoverMint(t *testing.T, bin, hub, owner, label, host string) string {
	t.Helper()
	args := []string{"add"}
	if host != "" {
		args = append(args, "--host-id", host)
	}
	out, _, err := cutoverToken(t, bin, hub, owner, append(args, label)...)
	if err != nil || !usableTokenText(out) {
		t.Fatalf("mint %s: failed or no usable credential: %v", label, err)
	}
	return out
}

func cutoverRevoke(t *testing.T, bin, hub, owner, label string) {
	t.Helper()
	out, _, err := cutoverToken(t, bin, hub, owner, "revoke", label)
	if err != nil || out != "revoked "+label {
		t.Fatalf("revoke %s failed: %v", label, err)
	}
}

func cutoverInventory(t *testing.T, bin, hub, owner, mode, row string) {
	t.Helper()
	out, _, err := cutoverToken(t, bin, hub, owner, "list")
	if err != nil || !strings.Contains(out, "host_token_mode\t\""+mode+"\"") || !strings.Contains(out, row) {
		t.Fatalf("token inventory lacks mode %q or expected row %q: %v", mode, row, err)
	}
}

func cutoverRequest(t *testing.T, hub, token, path string, status int, reason string) {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 5*time.Second)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, http.MethodGet, hub+path, nil)
	if err != nil {
		t.Fatal(err)
	}
	req.Header.Set("Authorization", "Bearer "+token)
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = res.Body.Close() }()
	raw, err := io.ReadAll(res.Body)
	if err != nil || res.StatusCode != status || reason != "" && !strings.Contains(string(raw), `"reason":"`+reason+`"`) {
		t.Fatalf("GET %s: HTTP %d, want %d with reason %q: %v", path, res.StatusCode, status, reason, err)
	}
}

type cutoverAdmission struct {
	execution string
	token     [32]byte
}

type cutoverClient struct {
	bin, hub, repo, token, host, session string
	admissions                           chan cutoverAdmission
	lastBearer                           sync.Map
}

func newCutoverClient(t *testing.T, bin, gitPath, hub, label, host, token string) *cutoverClient {
	t.Helper()
	repo := t.TempDir()
	cutoverGit(t, gitPath, repo, "init", "-q")
	cutoverGit(t, gitPath, repo, "remote", "add", "origin", "https://example.test/"+label+".git")
	cutoverGit(t, gitPath, repo, "-c", "user.name=Cutover", "-c", "user.email=cutover@example.test",
		"-c", "commit.gpgsign=false", "commit", "-qm", "scratch", "--allow-empty")
	tokenPath := filepath.Join(t.TempDir(), "hub.token")
	cutoverPrivate(t, tokenPath, []byte(token))
	target, err := url.Parse(hub)
	if err != nil {
		t.Fatal(err)
	}
	c := &cutoverClient{bin: bin, repo: repo, token: tokenPath, host: host, session: label, admissions: make(chan cutoverAdmission, 16)}
	proxy := &httputil.ReverseProxy{Rewrite: func(r *httputil.ProxyRequest) { r.SetURL(target) }}
	proxy.ModifyResponse = func(r *http.Response) error {
		path := r.Request.URL.Path
		digest := sha256.Sum256([]byte(r.Request.Header.Get("Authorization")))
		switch {
		case r.StatusCode == http.StatusSwitchingProtocols && path == "/v1/watch":
			a := cutoverAdmission{r.Request.URL.Query().Get("execution_id"), digest}
			select {
			case c.admissions <- a:
			default:
				return errors.New("too many watch admissions")
			}
		case r.StatusCode == http.StatusOK && strings.HasPrefix(path, "/v1/claims/touch"):
			c.lastBearer.Store("claim", digest)
		case r.StatusCode == http.StatusOK && path == "/v1/messages" && r.Request.Method == http.MethodPost:
			c.lastBearer.Store("mail", digest)
		}
		return nil
	}
	server := httptest.NewServer(proxy)
	t.Cleanup(server.Close)
	c.hub = server.URL
	return c
}

func (c *cutoverClient) assertBearer(t *testing.T, operation, token string) {
	t.Helper()
	got, ok := c.lastBearer.Load(operation)
	if !ok || got != sha256.Sum256([]byte("Bearer "+token)) {
		t.Fatalf("%s did not use the replacement credential", operation)
	}
}

func (c *cutoverClient) command(t *testing.T, args ...string) *exec.Cmd {
	t.Helper()
	cmd := cutoverCommand(t, c.bin, c.repo, c.hub, c.token, c.host, args...)
	cmd.Env = append(cmd.Env, "CLAUDE_CODE_SESSION_ID="+c.session)
	return cmd
}

func (c *cutoverClient) run(t *testing.T, input string, args ...string) (string, error) {
	t.Helper()
	cmd := c.command(t, args...)
	cmd.Stdin = strings.NewReader(input)
	out, err := cmd.Output()
	return string(out), err
}

var cutoverHandle = regexp.MustCompile(`ex_[0-9a-f]{32}`)

// A late hook allows the action too, without the handle, claim or log entry that a test expects. Every
// caller that expects one repeats the hook with compattest.InTime.
func (c *cutoverClient) hook(t *testing.T, event, file string) (string, compattest.HookRun) {
	t.Helper()
	payload := map[string]any{"cwd": c.repo, "session_id": c.session, "hook_event_name": event}
	if event == "SessionStart" {
		payload["source"] = "startup"
	}
	if file != "" {
		payload["tool_name"], payload["tool_use_id"] = "Write", "write-"+file
		payload["tool_input"] = map[string]string{"file_path": filepath.Join(c.repo, file), "content": "scratch\n"}
	}
	raw, err := json.Marshal(payload)
	if err != nil {
		t.Fatal(err)
	}
	cmd := c.command(t, "hook", "--client", "claude", "--event", event)
	var stdout strings.Builder
	cmd.Stdin, cmd.Stdout = bytes.NewReader(raw), &stdout
	run, err := compattest.RunHook(cmd, c.token)
	out := stdout.String()
	var reply struct {
		Decision string `json:"decision"`
		Hook     struct {
			Decision string `json:"permissionDecision"`
		} `json:"hookSpecificOutput"`
	}
	if err != nil || strings.TrimSpace(out) != "" && json.Unmarshal([]byte(out), &reply) != nil ||
		reply.Decision == "block" || reply.Hook.Decision == "deny" {
		t.Fatalf("%s did not produce valid allow output: %v, %q", event, err, out)
	}
	return out, run
}

func (c *cutoverClient) register(t *testing.T) (id string) {
	t.Helper()
	compattest.InTime(t, func() string {
		out, run := c.hook(t, "SessionStart", "")
		if id = cutoverHandle.FindString(out); id != "" {
			return ""
		}
		what := fmt.Sprintf("SessionStart ran for %v, gave no handle in %q and logged %q", run.Took, out, run.Logged)
		if !run.Late(true) {
			t.Fatal(what)
		}
		return what
	})
	return id
}

func (c *cutoverClient) mcp(t *testing.T) *mcp.ClientSession {
	t.Helper()
	cmd := c.command(t, "mcp", "--client", "claude")
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	shim, err := mcp.NewClient(&mcp.Implementation{Name: "cutover", Version: "1"}, nil).
		Connect(ctx, &mcp.CommandTransport{Command: cmd}, nil)
	if err != nil {
		t.Fatalf("MCP initialize: %v", err)
	}
	t.Cleanup(func() { _ = shim.Close() })
	return shim
}

func cutoverTool(t *testing.T, shim *mcp.ClientSession, name string, args map[string]any) string {
	t.Helper()
	ctx, cancel := context.WithTimeout(t.Context(), 10*time.Second)
	defer cancel()
	res, err := shim.CallTool(ctx, &mcp.CallToolParams{Name: name, Arguments: args})
	if err != nil {
		t.Fatalf("MCP %s: %v", name, err)
	}
	raw, err := json.Marshal(res.StructuredContent)
	if err != nil || res.IsError {
		t.Fatalf("MCP %s failed: %s, %v", name, raw, err)
	}
	return string(raw)
}

func (c *cutoverClient) watch(t *testing.T) <-chan string {
	t.Helper()
	lines, _, _ := cutoverStart(t, c.command(t, "watch", "--client", "claude"), false)
	return lines
}

func (c *cutoverClient) admitted(t *testing.T, token, id string) {
	t.Helper()
	select {
	case a := <-c.admissions:
		if a.execution != id || a.token != sha256.Sum256([]byte("Bearer "+token)) {
			t.Fatal("watch was admitted with the wrong execution or credential")
		}
	case <-time.After(12 * time.Second):
		t.Fatal("no successful watch upgrade")
	}
}

func (c *cutoverClient) claim(t *testing.T, shim *mcp.ClientSession, file string) {
	t.Helper()
	compattest.InTime(t, func() string {
		_, run := c.hook(t, "PreToolUse", file)
		claims := cutoverTool(t, shim, "claims", nil)
		if strings.Contains(claims, `"path":"`+file+`"`) && strings.Contains(claims, `"origin":"auto"`) {
			return ""
		}
		what := fmt.Sprintf("PreToolUse ran for %v, logged %q and left no automatic claim for the edit: %s", run.Took, run.Logged, claims)
		if !run.Late(true) {
			t.Fatal(what)
		}
		return what
	})
}

func (c *cutoverClient) mail(t *testing.T, shim *mcp.ClientSession, watch <-chan string, subject, id string) {
	t.Helper()
	var who struct {
		Execution string                `json:"execution_id"`
		Agent     struct{ Name string } `json:"agent"`
	}
	if err := json.Unmarshal([]byte(cutoverTool(t, shim, "whoami", nil)), &who); err != nil || who.Execution != id || who.Agent.Name == "" {
		t.Fatalf("MCP did not resolve the registered execution: %+v, %v", who, err)
	}
	cutoverTool(t, shim, "send", map[string]any{"to": []string{who.Agent.Name}, "subject": subject, "body": "cutover rehearsal"})
	// The same watch coalesces announcements for 30 seconds, including
	// across a reconnect. Wait for the next announcement, without sleeping.
	deadline := time.After(40 * time.Second)
	for {
		select {
		case line, ok := <-watch:
			if !ok {
				t.Fatal("watch exited before announcing mail")
			}
			if strings.Contains(line, "new message") {
				inbox := cutoverTool(t, shim, "inbox", nil)
				if !strings.Contains(inbox, `"subject":"`+subject+`"`) {
					t.Fatal("inbox lacked the sent message after the watch announcement")
				}
				return
			}
		case <-deadline:
			t.Fatalf("watch did not announce %q", subject)
		}
	}
}

func (c *cutoverClient) exercise(t *testing.T) {
	t.Helper()
	c.session += "-next"
	id := c.register(t)
	// Finish the stream and shim before a second exercise uses this fixture.
	t.Run("coordination", func(t *testing.T) {
		shim := c.mcp(t)
		c.claim(t, shim, c.session+".txt")
		watch := c.watch(t)
		c.admitted(t, strings.TrimSpace(string(cutoverRead(t, c.token))), id)
		c.mail(t, shim, watch, c.session, id)
	})
	c.hook(t, "SessionEnd", "")
}

func (c *cutoverClient) refused(t *testing.T, reason string) {
	t.Helper()
	c.session += "-refused"
	want := "hub request failed: unauthorized"
	if reason != "unauthorized" {
		want += " (" + reason + ")"
	}
	for _, event := range []string{"SessionStart", "PreToolUse"} {
		file := ""
		if event == "PreToolUse" {
			file = c.session + ".txt"
		}
		compattest.InTime(t, func() string {
			out, run := c.hook(t, event, file)
			if cutoverHandle.MatchString(out) {
				t.Fatal("refused hook returned a handle")
			}
			if slices.Equal(run.Logged, []string{want}) {
				return ""
			}
			what := fmt.Sprintf("the refused %s ran for %v and logged %q, want %q", event, run.Took, run.Logged, want)
			// The hook has 50 ms to write its log, and then leaves the entry out.
			if len(run.Logged) != 0 && !run.Late(true) {
				t.Fatal(what)
			}
			return what
		})
	}
	out, err := c.run(t, "", "doctor")
	if err == nil || !strings.Contains(out, "token: not valid") || !strings.Contains(out, reason) {
		t.Fatalf("doctor did not report the failed token with %s: %v\n%s", reason, err, out)
	}
	t.Logf("valid allow output without handle, with %s in the failure log and doctor", reason)
}

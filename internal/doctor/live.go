package doctor

import (
	"bytes"
	"context"
	"crypto/rand"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"net/http"
	"net/url"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
	"github.com/mateusz-klatt/iris/internal/store"
)

// LivePlan is one billable client run, shown before anything is spent.
type LivePlan struct {
	Client string
	Binary string
	// Model is the one the client is started with. LivePlans fills in doctor's own choice, and an
	// operator may name another.
	Model string
	// Requires is the original readiness step for an explicitly selected
	// needs_human client. Doctor has not confirmed that the step is complete.
	Requires string
}

// LiveResult is what one live run proved. Each field is a separate claim, so a
// client whose hook works but whose MCP server does not reads as exactly that.
type LiveResult struct {
	LivePlan
	// HookFired means a session registration with self-declared source "hook" arrived
	// at the scratch hub. Source is not verified beyond what the client sent, so a
	// non-hook caller claiming "hook" would still satisfy this check, and a legacy
	// registration with an empty source reports unknown instead of yes.
	HookFired bool
	// hookUnknown is true when no "hook" registration arrived and at least one
	// registration for this client omitted source.
	hookUnknown bool
	// ClaimReached means the pre-edit hook asked the hub for scratch.txt and was allowed.
	ClaimReached bool
	// ToolsAnswered means the reply carries the scratch repository's id, which the Iris whoami
	// tool returns and the hook's session context does not: the execution id is in that context,
	// so a model could echo it with MCP missing (gap review C2).
	ToolsAnswered bool
	// FileEdited means the scratch file holds the line the prompt asked to add.
	FileEdited bool
	// Marker is the scratch repository's origin, by which stray records can be found.
	Marker string
	Detail string
	// cursorShellIsolated records which launch environment doctor prepared.
	cursorShellIsolated bool
}

// OK is true when every part of the client answered.
func (r LiveResult) OK() bool {
	return r.HookFired && r.ClaimReached && r.ToolsAnswered && r.FileEdited && r.Detail == ""
}

// LiveOptions configures live runs. Run replaces process execution in tests.
type LiveOptions struct {
	Layout integrate.Layout
	// Timeout limits one client. Zero means the default.
	Timeout time.Duration
	Run     func(ctx context.Context, dir string, env []string, name string, args []string) ([]byte, error)
	// prepare, when set, runs once the scratch repository exists and before
	// the project permission file is written. Tests plant a file the run must leave alone.
	prepare func(repo string)
}

const liveTimeout = 3 * time.Minute

// cursorConfigDirName is the scratch directory for cli-config.json.
// CURSOR_DATA_DIR does not move that file. Measured on cursor-agent 2026.11.22.
const cursorConfigDirName = "cursor-config"

// liveOwnerOnly protects the scratch directory and the client token file.
// Mode bits are not owner-only on Windows. Tests replace it.
var liveOwnerOnly = config.OwnerOnly

// removeLiveDir deletes the scratch directory. Tests replace it.
var removeLiveDir = os.RemoveAll

// scratchFile is the one file a live run edits.
const scratchFile = "scratch.txt"

// liveClient is how one client runs headless. Models are the cheapest ones
// named in the client reports that can pass, unless the operator names one.
// No flag bypasses workspace trust: a client that refuses an untrusted
// directory says so, which is what the user needs to know.
type liveClient struct {
	model string
	args  func(model, prompt string) []string
	// guard, when set, runs before the client and returns the clean-up that
	// runs after it, which reports what it could not undo.
	guard func(l integrate.Layout, repo string) func() string
}

var liveClients = map[string]liveClient{
	// The allow list names only the tools the prompt needs. The prompt comes
	// first because --allowedTools takes every later word as a tool name.
	integrate.Claude: {model: "haiku", args: func(model, prompt string) []string {
		return []string{"-p", prompt, "--model", model, "--allowedTools", "Read,Edit,Write,mcp__plugin_iris_iris__whoami"}
	}},
	// workspace-write lets the model edit only inside the scratch repository,
	// and approval_policy never keeps it from waiting for a person. The Iris
	// tools act only on the hub, so they are approved for this run.
	// Not the cheapest model: gpt-6-luna wrote the file through Code Mode's js
	// tool, which no pre-edit hook sees, in every measured run. gpt-6.1-terra
	// used apply_patch in 8 of 8 runs (measured on macOS by claude-laptop-iris).
	integrate.Codex: {model: "gpt-6.1-terra", guard: codexTrust, args: func(model, prompt string) []string {
		return []string{"exec", "-m", model, "-c", `sandbox_mode="workspace-write"`, "-c", `approval_policy="never"`, "-c", `mcp_servers.iris.default_tools_approval_mode="approve"`, prompt}
	}},
	integrate.Copilot: {model: "claude-haiku-4.5", args: func(model, prompt string) []string {
		return []string{"-p", prompt, "--model", model}
	}},
	// --trust trusts only the scratch repository doctor itself created under
	// the temporary directory, never one of the user's. Without it a headless
	// cursor-agent prints "Workspace Trust Required" and exits 0 having run
	// nothing (measured on holzera), so no hook could fire.
	// That trust does not approve an MCP call. Measured on macOS with
	// cursor-agent 2026.11.22 in -p: a call without approval is rejected, and
	// --approve-mcps alone is still rejected for each call. --force would
	// allow the call and is not passed. The scratch repository gets its own
	// server name and a permission for that server's whoami only. On Windows
	// the generic prompt picked plugin-iris-iris's whoami and was denied.
	// Naming the scratch server in the prompt guides the model's selection.
	// Global servers and plugins still load and can contact the configured
	// hub. The project server needs its own approval under CURSOR_DATA_DIR.
	// On native Windows on 2026-11-30 (ed17d23, cursor-agent 2026.11.22,
	// SHELL unset), the hook, claim and edit checks passed and doctor found
	// the scratch approval, but the iris-doctor-<hex> whoami call failed until
	// timeout: Cursor's Windows print-mode runtime does not load the project
	// .cursor/mcp.json ("MCP server does not exist"), although mcp enable and
	// list-tools see it. macOS passed. A measured Cursor limitation (#501).
	// cli-config.json follows CURSOR_CONFIG_DIR, which doctor sets to its
	// own scratch directory. The measured Windows run left cli-config.json,
	// mcp.json, and hooks.json under ~/.cursor untouched. Cursor still writes
	// its own caches there. Authentication stays in the macOS keychain.
	integrate.Cursor: {model: "auto", args: func(model, prompt string) []string {
		return []string{"-p", "--trust", "--model", model, prompt}
	}},
	// Antigravity 1.5.21 removed gemini-3.8-flash-low; gemini-4-hydrogen-low is its fast low-tier successor.
	integrate.Antigravity: {model: "gemini-4-hydrogen-low", guard: agyWrite, args: func(model, prompt string) []string {
		return []string{"--print=" + prompt, "--model", model}
	}},
	// A headless Grok cannot ask for approval, so the tools the prompt needs
	// are allowed by name. Measured on macOS by claude-laptop-iris.
	integrate.Grok: {model: "grok-4.7-build-fast", args: func(model, prompt string) []string {
		return []string{"-p", prompt, "-m", model, "--allow", "iris__whoami", "--allow", "Edit", "--allow", "Write"}
	}},
	// Kimi model names are aliases from the user's config.toml; this one is in
	// Kimi Code's own catalog, and an unknown alias fails before any spending.
	integrate.Kimi: {model: "moonshot-ai/kimi-k2.7-code-highspeed", args: func(model, prompt string) []string {
		return []string{"-p", prompt, "-m", model}
	}},
}

// LivePlans uses readiness from before historical grading: slow and silent
// history cannot erase a missing configuration or human step. Explicitly naming
// a needs_human client permits a run with its unconfirmed step in Requires;
// missing configuration, a missing binary or a known Cursor replacement still
// refuses it. Ready clients graded slow or silent still run. A non-empty only
// keeps that client alone.
func LivePlans(layout integrate.Layout, rows []ClientReport, only string) (plans []LivePlan, skipped []string) {
	for _, row := range rows {
		if only != "" && row.Client != only {
			continue
		}
		if row.cursorReplacement != "" {
			skipped = append(skipped, row.Client+": unverified: "+cursorLiveRefusal(row.cursorReplacement, layout.OS()))
			continue
		}
		status, detail := row.Status, row.Detail
		if row.readinessStatus != "" {
			status, detail = row.readinessStatus, row.readinessDetail
		}
		requires := ""
		switch {
		case status == StatusNeedsHuman && only == row.Client && detail != "client binary not found":
			requires = detail
		case status == StatusNeedsHuman || status == StatusNotConfigured:
			skipped = append(skipped, row.Client+": "+detail)
			continue
		case status != StatusOK && status != StatusSilent && status != StatusSlow:
			continue
		}
		bin, err := layout.Binary(row.Client)
		if err != nil {
			skipped = append(skipped, row.Client+": client binary not found")
			continue
		}
		plans = append(plans, LivePlan{Client: row.Client, Binary: bin, Model: liveClients[row.Client].model, Requires: requires})
	}
	return plans, skipped
}

// RunLive runs one client headless in a scratch repository with a temporary
// hub. Hooks can still reach the configured hub if the client hides their
// environment. Cursor still loads its global servers and plugins, which
// can contact the configured hub.
func RunLive(ctx context.Context, opt LiveOptions, plan LivePlan) (res LiveResult) {
	res = LiveResult{LivePlan: plan}
	spec, ok := liveClients[plan.Client]
	if !ok {
		res.Detail = "no live invocation for " + plan.Client
		return res
	}
	if opt.Timeout == 0 {
		opt.Timeout = liveTimeout
	}
	if plan.Client == integrate.Cursor {
		// Live planning resolves the path again. The bounded commandVersion probe
		// checks that path before scratch setup. A timeout or failure means no live run.
		// The path can still be repointed before mcp enable or the headless run.
		version, err := commandVersion(ctx, plan.Binary, min(versionTimeout, opt.Timeout))
		if err != nil {
			res.Detail = "cursor-agent was not run live: " + describeVersion(version, err)
			return res
		}
		if unifiedGrokVersion(version) {
			res.Detail = cursorLiveRefusal(cursorReplacementDetail(plan.Binary, version), opt.Layout.OS())
			return res
		}
	}
	dir, err := os.MkdirTemp("", "iris-doctor-live-")
	if err != nil {
		res.Detail = err.Error()
		return res
	}
	defer func() {
		if err := removeLiveDir(dir); err != nil {
			res.Detail = strings.TrimPrefix(res.Detail+"; could not remove the scratch directory: "+err.Error(), "; ")
		}
	}()
	// The token and the database are created in dir. Protect it first, so a
	// file does not briefly inherit a wider DACL. Removal can still fail,
	// and a failure does not prove a descendant has released the token.
	if err := liveOwnerOnly(dir); err != nil {
		res.Detail = "scratch setup: " + err.Error()
		return res
	}
	configDir := ""
	var limits cursorLimits
	if plan.Client == integrate.Cursor {
		configDir = filepath.Join(dir, cursorConfigDirName)
		limits, err = loadCursorLimits()
		if err != nil {
			res.Detail = err.Error()
			return res
		}
		if err := writeCursorScratchConfig(dir, limits); err != nil {
			res.Detail = err.Error()
			return res
		}
	}
	id, nonce := randomHex(), randomHex()
	res.Marker = "https://example.invalid/iris-doctor-live/" + id + ".git"
	repo, h, err := setupScratch(ctx, dir, res.Marker)
	if err != nil {
		res.Detail = "scratch setup: " + err.Error()
		return res
	}
	defer h.close()
	if opt.prepare != nil {
		opt.prepare(repo)
	}
	var irisExe, cursorServerName string
	if plan.Client == integrate.Cursor {
		cursorServerName = "iris-doctor-" + id
		irisExe, err = cursorIrisPath()
		if err != nil {
			res.Detail = "could not find the iris binary, so cursor-agent was not run: " + err.Error()
			return res
		}
		if err := cursorLiveFiles(repo, cursorServerName, irisExe, h.url, h.tokenFile, limits.deny); err != nil {
			res.Detail = err.Error()
			return res
		}
	}
	if spec.guard != nil {
		undo := spec.guard(opt.Layout, repo)
		defer func() {
			if note := undo(); note != "" {
				res.Detail = strings.TrimPrefix(res.Detail+"; "+note, "; ")
			}
		}()
	}
	var extraDrop []string
	if plan.Client == integrate.Cursor && opt.Layout.OS() == "windows" {
		// Cursor Agent 2026.11.22 can pick Git Bash from these hints, then send
		// its own PowerShell hook bootstrap to Bash before the hook can start.
		extraDrop = []string{"SHELL", "MSYSTEM", "EXEPATH"}
		res.cursorShellIsolated = true
	}
	env := liveEnv(os.Environ(), h.url, h.tokenFile, extraDrop...)
	if plan.Client == integrate.Cursor {
		env = setEnv(env, "CURSOR_DATA_DIR", filepath.Join(repo, cursorDataDir))
		env = setEnv(env, "CURSOR_CONFIG_DIR", configDir)
	}
	args := spec.args(plan.Model, livePrompt(nonce, cursorServerName))
	run := opt.Run
	if run == nil {
		run = execLive
	}
	cctx, cancel := context.WithTimeout(ctx, opt.Timeout)
	if plan.Client == integrate.Cursor {
		if err := cursorEnableProject(cctx, repo, plan.Binary, filepath.Join(repo, cursorDataDir), configDir, cursorServerName, irisExe, h.url, h.tokenFile, env); err != nil {
			cancel()
			res.Detail = err.Error()
			return res
		}
	}
	out, runErr := run(cctx, repo, env, plan.Binary, args)
	timedOut := cctx.Err() != nil
	cancel()
	seen := h.rec.snapshot(res.Marker, plan.Client)
	res.HookFired = seen.hookFired
	res.hookUnknown = !seen.hookFired && seen.unknownSource
	res.ClaimReached = seen.claimed
	for _, r := range seen.repositories {
		if bytes.Contains(out, []byte(r)) {
			res.ToolsAnswered = true
		}
	}
	got, _ := os.ReadFile(filepath.Join(repo, scratchFile))
	// The prompt asks for a line to be added: asked to replace the whole
	// file, Codex wrote an invalid patch every time (measured on macOS).
	for _, line := range strings.Split(string(got), "\n") {
		if strings.TrimSpace(line) == nonce {
			res.FileEdited = true
		}
	}
	var notes []string
	switch {
	case timedOut:
		notes = append(notes, fmt.Sprintf("timed out after %s", opt.Timeout))
	case runErr != nil:
		notes = append(notes, "client failed: "+runErr.Error()+": "+clip(out))
	}
	if !res.HookFired && plan.Requires != "" {
		notes = append(notes, "doctor could not confirm this step: "+plan.Requires+"; the hook may not run until it is completed")
	}
	if !res.HookFired {
		notes = append(notes, missingHookNote(seen, res.Marker))
	}
	// Any fact that failed is explained only by what the client did, such as
	// Cursor stopping with exit 0 in an untrusted workspace, or a model writing
	// the file with a tool no pre-edit hook sees. A failed run already shows it.
	failed := !res.HookFired || !res.ClaimReached || !res.ToolsAnswered || !res.FileEdited
	if failed && runErr == nil && !timedOut {
		notes = append(notes, "client output: "+clip(out))
	}
	res.Detail = strings.Join(notes, "; ")
	return res
}

func livePrompt(nonce, cursorServerName string) string {
	whoami := "the Iris MCP tool named whoami"
	if cursorServerName != "" {
		whoami = "the whoami tool of the MCP server named " + cursorServerName
	}
	return "This is an Iris doctor check in a scratch repository. Do exactly two things and nothing else. " +
		"First, call " + whoami + " and copy the repository_id value it returns into your reply. " +
		"Second, using your file editing tool, append one line containing exactly " + nonce + " to the end of the file " + scratchFile + " in the current directory, keeping what is there. " +
		"Do not run shell commands or code to write the file. End your reply with the repository_id."
}

// inherited are dropped from the client's environment. The hub variables are
// set again below. The live check needs a repository registration and a claim,
// so it drops IRIS_EPHEMERAL along with the parent session's identity and
// Cursor's cross-load markers. Top-level agy starts with no ANTIGRAVITY_*
// variables (ADR 028), whereas an outer agy shell injects the parent
// conversation ID, loopback Language Server address and CSRF token, which
// liveEnv drops by prefix below.
var inherited = []string{
	"IRIS_HUB_URL", "IRIS_TOKEN_FILE", "IRIS_EPHEMERAL", "IRIS_EXECUTION",
	"CLAUDE_CODE_SESSION_ID", "CODEX_THREAD_ID", "COPILOT_AGENT_SESSION_ID", "GROK_SESSION_ID",
	"CURSOR_CONVERSATION_ID", "CURSOR_PROJECT_DIR", "CURSOR_VERSION",
}

// liveEnv points the client and its hook at the scratch hub. Both variables
// win over client.json for a process that keeps its environment. Cursor's
// stdio MCP server does not keep it: measured on cursor-agent 2026.11.22, a
// server with no env block sees neither variable. The project mcp.json for
// that run carries them instead.
func liveEnv(base []string, url, tokenFile string, extraDrop ...string) []string {
	env := make([]string, 0, len(base)+2)
	drops := slices.Concat(inherited, extraDrop)
next:
	for _, kv := range base {
		key, _, _ := strings.Cut(kv, "=")
		if strings.HasPrefix(strings.ToUpper(key), "ANTIGRAVITY_") {
			continue
		}
		for _, drop := range drops {
			if strings.EqualFold(key, drop) {
				continue next
			}
		}
		env = append(env, kv)
	}
	return append(env, "IRIS_HUB_URL="+url, "IRIS_TOKEN_FILE="+tokenFile)
}

// setEnv replaces every value of key. The last value is the one the process
// sees when a key is repeated, and an earlier CURSOR_DATA_DIR must not win.
func setEnv(base []string, key, value string) []string {
	out := make([]string, 0, len(base)+1)
	for _, kv := range base {
		k, _, _ := strings.Cut(kv, "=")
		if strings.EqualFold(k, key) {
			continue
		}
		out = append(out, kv)
	}
	return append(out, key+"="+value)
}

// cursorEnableProject runs `cursor-agent mcp enable <name>` so the project
// server written for this run is approved. Tests replace it.
var cursorEnableProject = runCursorEnable

// runCursorEnable records the approval under CURSOR_DATA_DIR. It does not
// pass --approve-mcps or --force. Measured on cursor-agent 2026.11.22:
// without the approval the server is refused with "has not been approved"
// and is not started; with the project entry, the approval file is under
// CURSOR_DATA_DIR and the project command runs. The same command exits 0
// against a global iris entry and writes no approval there, so a missing
// file is not success.
//
// binary is the path LivePlans resolved and execLive runs. In the native
// Windows amd64 measurement, Go 1.27.4 ran cursor-agent.cmd for both this
// command and the agent invocation.
func runCursorEnable(ctx context.Context, repo, binary, dataDir, configDir, serverName, command, hubURL, tokenFile string, env []string) error {
	env = setEnv(setEnv(env, "CURSOR_DATA_DIR", dataDir), "CURSOR_CONFIG_DIR", configDir)
	out, err := execLive(ctx, repo, env, binary, []string{"mcp", "enable", serverName})
	if err != nil {
		return errors.New("could not approve the scratch repository's MCP server, so cursor-agent was not run: " + err.Error() + ": " + clip(out))
	}
	return cursorProjectApproval(dataDir, repo, serverName, command, hubURL, tokenFile)
}

// cursorProjectApproval requires the approval cursor-agent writes for this
// run's project and server. The path is projects/<slug>/mcp-approvals.json
// inside dataDir. The slug and the id are what cursor-agent 2026.11.22
// writes: the slug is the physical project path, and the id is <name>- plus
// the first 16 hex characters of SHA-256 over the JSON object
// {path, server} with the scratch server's command, args and env.
// Anchor the read at the scratch repository, the parent of dataDir, so a
// directory symlink cannot redirect the read outside that repository.
func cursorProjectApproval(dataDir, repo, serverName, command, hubURL, tokenFile string) error {
	projectRoot, err := filepath.EvalSymlinks(repo)
	if err != nil {
		return approvalErr(err)
	}
	root, err := openDirRoot(filepath.Dir(dataDir))
	if err != nil {
		return approvalReadErr(err)
	}
	defer func() { _ = root.Close() }()
	data := filepath.Base(dataDir)
	projects := filepath.Join(data, "projects")
	project := filepath.Join(projects, cursorProjectSlug(projectRoot))
	for _, dir := range []string{data, projects, project} {
		info, err := root.Lstat(dir)
		if err != nil {
			return approvalReadErr(err)
		}
		if !info.IsDir() {
			return approvalErr(fmt.Errorf("%s is not a directory", dir))
		}
	}
	body, err := readRootRegular(root, filepath.Join(project, "mcp-approvals.json"), cursorApprovalMax)
	if err != nil {
		return approvalReadErr(err)
	}
	var ids []string
	if json.Unmarshal(body, &ids) != nil {
		return approvalErr(errors.New("the approval file is not a list of ids"))
	}
	want := cursorApprovalID(projectRoot, serverName, command, hubURL, tokenFile)
	for _, id := range ids {
		if id == want {
			return nil
		}
	}
	return approvalErr(fmt.Errorf("the approval does not match the scratch repository's %s server", serverName))
}

func approvalReadErr(err error) error {
	if errors.Is(err, os.ErrNotExist) {
		return approvalErr(errors.New("the approval is not in the scratch data directory"))
	}
	return approvalErr(err)
}

func approvalErr(err error) error {
	return fmt.Errorf("could not approve the scratch repository's MCP server, so cursor-agent was not run: %w", err)
}

// cursorProjectSlug is cursor-agent's project directory name: every run of
// characters outside ASCII letters and digits becomes one hyphen, and the
// hyphens at either end are removed. Measured on 2026.11.22, the path is the
// physical one, so /tmp is recorded as private-tmp when /tmp is a symlink.
func cursorProjectSlug(projectRoot string) string {
	var b strings.Builder
	dash := false
	for _, r := range projectRoot {
		if r >= 'a' && r <= 'z' || r >= 'A' && r <= 'Z' || r >= '0' && r <= '9' {
			b.WriteRune(r)
			dash = false
			continue
		}
		if !dash {
			b.WriteByte('-')
			dash = true
		}
	}
	return strings.Trim(b.String(), "-")
}

// encoding/json always escapes the two Unicode line separators. Cursor's
// JSON.stringify leaves them literal. Keep doubled backslashes together so
// the replacer skips literal strings such as \u2028.
var cursorJSONSeparators = strings.NewReplacer(`\\`, `\\`, `\u2028`, "\u2028", `\u2029`, "\u2029")

// cursorApprovalID is the id cursor-agent 2026.11.22 writes for one server.
// JSON.stringify key order is path, then server, then command, args, env.
// Go's encoding escapes &, < and >; cursor does not, so this encoder does not
// either. Map keys are sorted, which matches the env object doctor writes.
func cursorApprovalID(projectRoot, serverName, command, hubURL, tokenFile string) string {
	doc := struct {
		Path   string       `json:"path"`
		Server cursorServer `json:"server"`
	}{Path: projectRoot, Server: cursorLiveServer(command, hubURL, tokenFile)}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(&doc)
	wire := cursorJSONSeparators.Replace(strings.TrimSuffix(buf.String(), "\n"))
	sum := sha256.Sum256([]byte(wire))
	return serverName + "-" + hex.EncodeToString(sum[:8])
}

const scratchTokenName = "hub.token"

// setupScratch makes the repository and the hub, both inside dir. The
// child selects the same client profile through its scratch token path.
func setupScratch(ctx context.Context, dir, marker string) (string, *scratchHub, error) {
	repo := filepath.Join(dir, "repo")
	if err := scratchRepo(repo, marker); err != nil {
		return "", nil, err
	}
	profile := (hubclient.EnvConfig{
		Getenv:           func(string) string { return "" },
		DefaultTokenFile: filepath.Join(dir, scratchTokenName),
	}).Load()
	// EffectiveHost reports the profile's configuration error before it looks at a host.
	host, err := profile.EffectiveHost(nil)
	if err != nil {
		return "", nil, err
	}
	var ownerBytes [32]byte
	_, _ = rand.Read(ownerBytes[:])
	h, err := startScratchHub(ctx, dir, host, hex.EncodeToString(ownerBytes[:]))
	return repo, h, err
}

// scratchRepo writes the smallest repository git accepts. It has no commit,
// so it shares no root commit with anything, and an origin that cannot resolve.
func scratchRepo(root, origin string) error {
	gitDir := filepath.Join(root, ".git")
	for _, d := range []string{filepath.Join(gitDir, "objects"), filepath.Join(gitDir, "refs", "heads")} {
		if err := os.MkdirAll(d, 0o700); err != nil {
			return err
		}
	}
	files := map[string]string{
		filepath.Join(gitDir, "HEAD"):    "ref: refs/heads/main\n",
		filepath.Join(gitDir, "config"):  "[core]\n\trepositoryformatversion = 0\n\tbare = false\n[remote \"origin\"]\n\turl = " + origin + "\n",
		filepath.Join(root, scratchFile): "replace this line\n",
	}
	for path, body := range files {
		if err := os.WriteFile(path, []byte(body), 0o600); err != nil {
			return err
		}
	}
	return nil
}

type scratchHub struct {
	url, tokenFile string
	rec            *recorder
	store          *store.Store
	server         *http.Server
}

// listen is replaced by a test that needs the port to be refused.
var listen = net.Listen

func startScratchHub(ctx context.Context, dir, host, owner string) (*scratchHub, error) {
	tokenFile := filepath.Join(dir, scratchTokenName)
	s, err := store.OpenWithHostTokens(filepath.Join(dir, "hub.db"), nil, "", true)
	if err != nil {
		return nil, err
	}
	// The owner token stays with the hub handler. The client file holds
	// only the separate bearer enrolled for this scratch profile.
	clientToken, err := s.AddHostToken(ctx, "doctor-live", host)
	if err == nil {
		err = writeScratchToken(tokenFile, clientToken)
	}
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	listener, err := listen("tcp", "127.0.0.1:0")
	if err != nil {
		_ = s.Close()
		return nil, err
	}
	addr := listener.Addr().String()
	handler := hub.New(s, owner, []string{addr})
	// The scratch hub's log lines are noise beside the report.
	handler.Log = log.New(io.Discard, "", 0)
	rec := &recorder{next: handler}
	server := &http.Server{Handler: rec, ReadHeaderTimeout: 5 * time.Second}
	go func() { _ = server.Serve(listener) }()
	return &scratchHub{url: (&url.URL{Scheme: "http", Host: addr}).String(), tokenFile: tokenFile, rec: rec, store: s, server: server}, nil
}

func writeScratchToken(path, token string) error {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0o600)
	if err != nil {
		return err
	}
	if err = liveOwnerOnly(path); err == nil {
		_, err = f.WriteString(token + "\n")
	}
	if err = errors.Join(err, f.Close()); err != nil {
		_ = os.Remove(path)
	}
	return err
}

func (h *scratchHub) close() {
	ctx, cancel := context.WithTimeout(context.Background(), 5*time.Second)
	defer cancel()
	_ = h.server.Shutdown(ctx)
	_ = h.store.Close()
}

// recorder notes the two hook calls a live run proves: the session the hook
// registered and the claim it took before the edit.
type recorder struct {
	next     http.Handler
	mu       sync.Mutex
	sessions []recordedSession
	claims   []recordedClaim
}

func missingHookNote(seen observed, marker string) string {
	tail := "under the repository with origin " + marker + ", which the hub's owner can remove with `iris admin forget`"
	switch {
	case seen.unknownSource && len(seen.otherSources) > 0:
		return "the scratch hub saw a session from this client without a source (and from source " + strings.Join(seen.otherSources, ", ") + "), so doctor cannot tell whether its hook ran. Either the client stopped before running the hook, or the hook used the configured hub, " + tail
	case seen.unknownSource:
		return "the scratch hub saw a session from this client without a source, so doctor cannot tell whether its hook ran. Either the client stopped before running the hook, or the hook used the configured hub, " + tail
	case len(seen.otherSources) > 0:
		return "the scratch hub saw a session from this client with source " + strings.Join(seen.otherSources, ", ") + ", not from its hook. Either the client stopped before running the hook, or the hook used the configured hub, " + tail
	default:
		return "the scratch hub saw no session from this client's hook. Either the client stopped before running it, or the hook used the configured hub, " + tail
	}
}

type recordedSession struct{ client, remote, execution, repository, source string }

// A legacy touch uses the Execution's repository and leaves repository empty here.
type recordedClaim struct{ execution, repository, path string }

func (rec *recorder) ServeHTTP(w http.ResponseWriter, r *http.Request) {
	route := r.Method + " " + r.URL.Path
	switch route {
	case "POST /v1/sessions", "POST /v1/claims/touch", "POST /v1/claims/touch/files":
	default:
		rec.next.ServeHTTP(w, r)
		return
	}
	body, _ := io.ReadAll(io.LimitReader(r.Body, 1<<20))
	r.Body = io.NopCloser(bytes.NewReader(body))
	cw := &responseCapture{ResponseWriter: w, status: http.StatusOK}
	rec.next.ServeHTTP(cw, r)
	if cw.status/100 != 2 {
		return
	}
	rec.mu.Lock()
	defer rec.mu.Unlock()
	switch route {
	case "POST /v1/sessions":
		var in hubclient.SessionRequest
		var out hubclient.SessionResponse
		_ = json.Unmarshal(body, &in)
		_ = json.Unmarshal(cw.body.Bytes(), &out)
		rec.sessions = append(rec.sessions, recordedSession{client: in.Client, remote: in.RemoteURL, execution: out.ExecutionID, repository: out.RepositoryID, source: in.Source})
	case "POST /v1/claims/touch":
		var in hubclient.TouchRequest
		var out hubclient.TouchResponse
		_ = json.Unmarshal(body, &in)
		_ = json.Unmarshal(cw.body.Bytes(), &out)
		if out.Action == "allow" {
			for _, p := range in.Paths {
				rec.claims = append(rec.claims, recordedClaim{execution: in.ExecutionID, path: p})
			}
		}
	case "POST /v1/claims/touch/files":
		var in hubclient.TouchFilesRequest
		// Group paths are checkout-relative. Each grant carries the repository the hub resolved.
		var out struct {
			hubclient.TouchResponse
			Granted []struct {
				RepositoryID string `json:"repository_id"`
				Path         string `json:"path"`
			} `json:"granted"`
		}
		_ = json.Unmarshal(body, &in)
		_ = json.Unmarshal(cw.body.Bytes(), &out)
		if out.Action == "allow" {
			for _, g := range out.Granted {
				rec.claims = append(rec.claims, recordedClaim{execution: in.ExecutionID, repository: g.RepositoryID, path: g.Path})
			}
		}
	}
}

type observed struct {
	executions    []string
	repositories  []string
	otherSources  []string
	hookFired     bool
	unknownSource bool
	claimed       bool
}

// snapshot keeps only what the named client did in the scratch repository.
// Some clients also load other clients' hooks (D5), and those must not count
// for it. Repository IDs are kept for every matching session because a whoami
// reply served through the MCP fallback still proves MCP answered, while
// hookFired only counts registrations with self-declared source "hook".
func (rec *recorder) snapshot(marker, client string) observed {
	rec.mu.Lock()
	defer rec.mu.Unlock()
	var s observed
	for _, sess := range rec.sessions {
		if sess.remote != marker || sess.client != client || sess.execution == "" {
			continue
		}
		s.executions = append(s.executions, sess.execution)
		s.repositories = append(s.repositories, sess.repository)
		switch sess.source {
		case "hook":
			s.hookFired = true
		case "":
			s.unknownSource = true
		default:
			if !slices.Contains(s.otherSources, sess.source) {
				s.otherSources = append(s.otherSources, sess.source)
			}
		}
		for _, c := range rec.claims {
			if c.execution == sess.execution && c.path == scratchFile && (c.repository == "" || c.repository == sess.repository) {
				s.claimed = true
			}
		}
	}
	slices.Sort(s.otherSources)
	return s
}

type responseCapture struct {
	http.ResponseWriter
	status int
	body   bytes.Buffer
}

func (c *responseCapture) WriteHeader(code int) {
	c.status = code
	c.ResponseWriter.WriteHeader(code)
}

func (c *responseCapture) Write(p []byte) (int, error) {
	c.body.Write(p)
	return c.ResponseWriter.Write(p)
}

// execLive runs the client with stdin closed: codex exec waits while stdin is open.
func execLive(ctx context.Context, dir string, env []string, name string, args []string) ([]byte, error) {
	cmd := exec.CommandContext(ctx, name, args...)
	cmd.Dir = dir
	cmd.Env = env
	cmd.Stdin = closedStdin()
	cmd.WaitDelay = processWaitDelay
	return combinedLiveOutput(ctx, cmd)
}

// clip is how a client's own output enters a diagnostic: redacted, then cut to 400 bytes.
func clip(out []byte) string {
	msg := strings.TrimSpace(hubclient.Sanitize(string(out)))
	if len(msg) > 400 {
		msg = msg[:400]
	}
	return msg
}

func randomHex() string {
	b := make([]byte, 12)
	_, _ = rand.Read(b)
	return hex.EncodeToString(b)
}

// FormatLive is the text a person reads, one block per client binary.
func FormatLive(results []LiveResult) string {
	var b strings.Builder
	mark := func(ok bool) string {
		if ok {
			return "yes"
		}
		return "no"
	}
	for _, r := range results {
		state := "ok"
		if !r.OK() {
			state = "failed"
		}
		writef(&b, "%s (%s, model %s): %s\n", r.Client, r.Binary, r.Model, state)
		if r.cursorShellIsolated {
			b.WriteString("  Cursor Agent launch omits SHELL, MSYSTEM and EXEPATH so Cursor can select PowerShell on Windows.\n")
		}
		hookMark := mark(r.HookFired)
		if !r.HookFired && r.hookUnknown {
			hookMark = "unknown"
		}
		writef(&b, "  hook fired: %s\n  claim reached the hub: %s\n  MCP tools answered: %s\n  scratch file edited: %s\n",
			hookMark, mark(r.ClaimReached), mark(r.ToolsAnswered), mark(r.FileEdited))
		if r.Detail != "" {
			writef(&b, "  %s\n", r.Detail)
		}
	}
	return b.String()
}

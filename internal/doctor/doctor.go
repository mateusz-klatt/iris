// Package doctor reports whether each client is actually hooked up.
package doctor

import (
	"bytes"
	"context"
	"crypto/rand"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"sort"
	"strconv"
	"strings"
	"time"
	"unicode"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/display"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/guard"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

const (
	StatusOK            = "ok"
	StatusNotConfigured = "not_configured"
	StatusNeedsHuman    = "needs_human"
	StatusSilent        = "silent"
	// StatusSlow is graded here only. Until the hub knows it, the report sends it as silent
	// with a "slow: " detail; see published.
	StatusSlow = "slow"
)

// Report is the body stored with PUT /v1/ui/doctor.
type Report struct {
	// Host is this machine's name as its hooks give it, so the hub keeps this report beside
	// other hosts' instead of over them (ADR 007).
	Host string `json:"host"`
	// Platform is the system that this doctor ran on, as Go names it. Windows and WSL on one computer
	// can share its name, and the hub keeps a report of each (#987).
	Platform  string         `json:"platform"`
	CheckedAt time.Time      `json:"checked_at"`
	Clients   []ClientReport `json:"clients"`
	// CurrentDamagedEndMarkers counts the local scan's findings without their paths or clients.
	// It is a lower bound when EndMarkerScanIncomplete is true.
	CurrentDamagedEndMarkers int  `json:"current_damaged_end_markers,omitempty"`
	EndMarkerScanIncomplete  bool `json:"end_marker_scan_incomplete,omitempty"`
}

// ClientReport is one client's doctor row.
type ClientReport struct {
	Client     string `json:"client"`
	Version    string `json:"version,omitempty"`
	Status     string `json:"status"`
	Detail     string `json:"detail,omitempty"`
	LastHookAt string `json:"last_hook_at,omitempty"`
	// Readiness is local to live planning. Historical grades must not erase a
	// missing configuration or human step, or its reason. It is not published.
	readinessStatus string
	readinessDetail string
	// currentDetail keeps the offline finding separate from historical hook diagnostics.
	currentDetail *string
	// cursorReplacement is current binary evidence, not a historical hook grade.
	cursorReplacement string
	// unusable says a call of this client named a session without a usable Execution in the
	// last 24 hours (ADR 017), which unusableHint explains from the hub's evidence.
	unusable bool
	// localProofDamage names local generation files for recovery, including an .ended
	// marker a refusal named. The report sent to the hub has only the observation kind and count.
	localProofDamage string
	// currentProofDamage is local-only evidence that a damaged end marker still blocks registration.
	currentProofDamage bool
}

// Result is the human-readable outcome plus the stored report.
type Result struct {
	HubURL    string
	HubSource string
	Report    Report
	HubUp     bool
	TokenOK   bool
	// TokenScope describes host authorization independently of legacy connectivity.
	TokenScope TokenScope
	// TokenUnchecked means the hub never judged the token, as opposed to rejecting it.
	TokenUnchecked bool
	// TokenUnavailable means no token could be read, so the hub never saw one.
	TokenUnavailable bool
	TokenDetail      string
	HubDetail        string
	hostRepair       string
	// DatabaseBytes is the hub database's size, when the hub says it.
	DatabaseBytes int64
	Stored        bool
	StoreError    string
	// Guard is the pre-commit guard line for the repository doctor ran in.
	Guard string
	// Case warns when the repository doctor ran in is case-sensitive at the hub while this
	// checkout folds case. Empty means there is nothing to warn about, or nothing known.
	Case string
	// ClaimScope is the checkout's automatic claim scope, or unknown if the hub cannot report it.
	// It is empty outside a git checkout.
	ClaimScope string
	// LineEndings warns when the repository doctor ran in holds CRLF files that this git reads
	// as modified, which keeps the shell reconcile past its budget. Empty means nothing to warn
	// about, or nothing known.
	LineEndings string
	// Scope is the shell scope of each worktree whose breaker tripped, followed by what reduced
	// scope cannot do (ADR 018). Empty where none tripped.
	Scope []string
	// Wake is local Codex configuration and client-labelled guard diagnostics, never delivery proof.
	Wake []string
	// KimiWake is Kimi's wake preference and its watcher records (ADR 030), never delivery proof.
	KimiWake []string
	// tokenFile is where the hook logs beside the token are, for a Bundle. Never shown.
	tokenFile string
	// fallbackTokenFile is the default token path when client.json relocated token_file to
	// another directory, so a Bundle also reads entries logged during slow client.json reads.
	fallbackTokenFile string
	// Current marker paths and scan errors are local only. The report carries counts and completion.
	localMarkerDamage   string
	currentMarkerDamage bool
	markerScanNote      string
	lastHostMismatchMS  int64
}

// Options configures one offline doctor run. RunLive is separate because it calls a model.
type Options struct {
	Layout    integrate.Layout
	HubURL    string
	TokenFile string
	HTTP      *http.Client
	Now       func() time.Time
	// VersionTimeout limits one client --version call. Zero means the default.
	VersionTimeout time.Duration
	// HubTimeout limits all questions to the hub together. Zero means the default.
	HubTimeout time.Duration
	// Dir is where the guard is looked for. Empty means the working directory.
	Dir string
	// Self is this doctor's own binary. Empty means the running executable.
	Self string
	// Host replaces the OS hostname fallback when the profile has no logical host ID.
	Host string
	// Package-private seams let doctor tests exercise the scan budgets deterministically.
	markerScanEntryLimit int
	markerScanTimeout    time.Duration
}

func (o Options) self() string {
	if o.Self != "" {
		return o.Self
	}
	exe, _ := os.Executable() // an error leaves "", which is never the same file as the hooks'
	return exe
}

// sameFile reports whether two paths name one file, through links.
func sameFile(a, b string) bool {
	ia, errA := os.Stat(a)
	ib, errB := os.Stat(b)
	return errA == nil && errB == nil && os.SameFile(ia, ib)
}

func (o Options) host() string {
	if o.Host != "" {
		return o.Host
	}
	// The machine name, which iris hook sends only when client.json names no host_id; a valid
	// host_id takes precedence (EffectiveHost). An error leaves "", and the scope is not checked.
	host, _ := os.Hostname()
	return host
}

func (o Options) endMarkerScanConfig() endMarkerScanConfig {
	config := defaultEndMarkerScanConfig()
	if o.markerScanEntryLimit != 0 {
		config.entryLimit = o.markerScanEntryLimit
	}
	if o.markerScanTimeout != 0 {
		config.timeout = o.markerScanTimeout
	}
	return config
}

// versionTimeout is long enough for a normal client and short enough to keep doctor usable.
// A first start under antivirus can still pass it, which says nothing about the client.
const versionTimeout = 3 * time.Second

// hubTimeout is long enough for a hub far away. Another program on the hub's port can accept the
// connection and never answer, and the other checks need the rest of the caller's time.
const hubTimeout = 20 * time.Second

// processWaitDelay bounds the wait for pipes a descendant keeps open.
const processWaitDelay = time.Second

// Run checks the hub and every client. It does not grant trust.
func Run(ctx context.Context, opt Options) (Result, error) {
	if opt.Now == nil {
		opt.Now = time.Now
	}
	if opt.HTTP == nil {
		opt.HTTP = http.DefaultClient
	}
	if opt.VersionTimeout == 0 {
		opt.VersionTimeout = versionTimeout
	}
	if opt.HubTimeout == 0 {
		opt.HubTimeout = hubTimeout
	}
	defaultToken := defaultTokenFile(opt.Layout)
	resolved := (hubclient.EnvConfig{Getenv: opt.Layout.GetenvOr, DefaultTokenFile: defaultToken}).Load()
	hubURL, source := resolved.HubURL(), resolved.Source
	if opt.HubURL != "" {
		hubURL = opt.HubURL
		source = "command line"
	}
	configErr := resolved.ConfigErr()
	invalidHostID := errors.Is(configErr, hubclient.ErrInvalidHostID)
	if configErr != nil && !invalidHostID {
		return Result{}, configErr
	}
	tokenFile := resolved.TokenFile
	if opt.TokenFile != "" {
		tokenFile = opt.TokenFile
	}
	fallbackTokenFile := ""
	if opt.TokenFile == "" || filepath.Clean(opt.TokenFile) == filepath.Clean(resolved.TokenFile) {
		fallbackTokenFile = defaultToken
	}
	token, tokenReadErr := readToken(tokenFile)
	host, _ := resolved.EffectiveHost(func() (string, error) { return opt.host(), nil })
	if !config.ValidHostID(host) {
		host = ""
	}
	hubCtx, cancelHub := context.WithTimeout(ctx, opt.HubTimeout)
	probe := probeHub(hubCtx, hubURL, token, host, tokenReadErr, opt.HTTP)
	cancelHub()
	res := Result{tokenFile: tokenFile, fallbackTokenFile: fallbackTokenFile, HubURL: hubURL, HubSource: source, HubUp: probe.up, TokenOK: probe.tokenOK, TokenScope: probe.scope, TokenUnchecked: probe.unchecked, TokenUnavailable: probe.unavailable, TokenDetail: probe.tokenDetail, HubDetail: probe.detail, DatabaseBytes: probe.databaseBytes, lastHostMismatchMS: probe.lastMismatchMS}
	switch {
	case invalidHostID:
		res.hostRepair = fmt.Sprintf("Correct or remove the invalid host_id in %s by hand.", resolved.ConfigFile)
	case probe.hostScopeMissing:
		res.hostRepair = "Save the ID the token is bound to with iris setup --host-id ID (docs/deploy.md), or ask the Iris owner to enroll this host."
	}
	res.Report.CheckedAt = opt.Now().UTC()
	res.Report.Host, res.Report.Platform = host, runtime.GOOS
	for _, c := range integrate.All() {
		res.Report.Clients = append(res.Report.Clients, checkClient(ctx, opt, c))
	}
	if err := applyFailuresFrom(ctx, &res, tokenFile, fallbackTokenFile, opt.Now(), opt.endMarkerScanConfig()); err != nil {
		res.HubDetail = joinDetail(res.HubDetail, "failure log: "+err.Error())
	}
	for i := range res.Report.Clients {
		row := &res.Report.Clients[i]
		applyVersion(row)
		applyCursorExecutorObservation(row, opt.Layout)
	}
	res.Guard = guardLine(ctx, opt.Dir)
	res.Case, res.ClaimScope = repositoryPolicyLines(ctx, hubURL, token, res.Report.Host, opt.Dir, opt.HTTP, probe.up && probe.tokenOK)
	res.LineEndings = lineEndingsLine(ctx, opt.Dir)
	res.Scope = scopeReport(tokenFile, opt.Now())
	res.Wake = wakeReport(opt.Layout, tokenFile, opt.Now())
	res.KimiWake = kimiWakeReport(opt.Layout, opt.Now())
	var seen map[string]string // nil when doctor could not ask the hub
	if probe.up && probe.tokenOK {
		observed := lastHooks(ctx, hubURL, token, res.Report.Host, opt.HTTP)
		seen = observed.Clients
		res.Wake = append(res.Wake, hubWakeLines(observed.Wake)...)
		for i := range res.Report.Clients {
			res.Report.Clients[i].LastHookAt = seen[res.Report.Clients[i].Client]
		}
	}
	for i := range res.Report.Clients {
		unusableHint(&res.Report.Clients[i], seen, opt.Now())
	}
	// A report names its host. Without a valid host ID there is none to name, so nothing is
	// stored, even when an old hub's legacy check accepted the token (#597).
	if probe.up && probe.tokenOK && res.Report.Host != "" {
		if err := storeReport(ctx, hubURL, token, res.Report, opt.HTTP); err != nil {
			res.StoreError = err.Error()
		} else {
			res.Stored = true
		}
	}
	return res, nil
}

// guardLine reports the pre-commit guard of the repository containing dir.
// A missing guard does not fail doctor: it is cooperative and per repository.
func guardLine(ctx context.Context, dir string) string {
	if dir == "" {
		dir = "."
	}
	state, path, err := guard.Status(ctx, dir)
	switch {
	case errors.Is(err, gitinfo.ErrNotRepo):
		return "not in a git repository"
	case err != nil:
		return "unknown (" + err.Error() + ")"
	case state == guard.StateInstalled:
		return state + " (" + path + ")"
	}
	return state + " (" + path + "); run `iris guard install`"
}

// ExitCode is 1 when the hub or token is unusable, any client is silent or slow, a damaged
// end marker still blocks registration, or the current marker scan is incomplete.
func (r Result) ExitCode() int {
	if !r.HubUp || !r.TokenOK || r.currentMarkerDamage || r.Report.EndMarkerScanIncomplete {
		return 1
	}
	for _, c := range r.Report.Clients {
		if c.Status == StatusSilent || c.Status == StatusSlow || c.currentProofDamage {
			return 1
		}
	}
	return 0
}

// writef formats a line for a terminal. Paths, versions, probe output and what the hub answered are
// not doctor's own text, so a string among args is redacted and its control characters escaped: it
// can then neither start a line of its own nor send the terminal an escape sequence. Only format
// supplies the line breaks and tabs.
func writef(b *strings.Builder, format string, args ...any) {
	for i, arg := range args {
		if s, ok := arg.(string); ok {
			args[i] = display.Inline(hubclient.Sanitize(s))
		}
	}
	fmt.Fprintf(b, format, args...)
}

// Format is the text a person reads.
func (r Result) Format() string {
	var b strings.Builder
	if r.HubURL != "" {
		writef(&b, "hub URL: %s (source: %s)\n", hubclient.RedactURL(r.HubURL), r.HubSource)
	}
	state := "unreachable"
	if r.HubUp {
		state = "ok"
	}
	writef(&b, "hub: %s", state)
	if r.DatabaseBytes > 0 {
		writef(&b, " (database %.1f MiB)", float64(r.DatabaseBytes)/(1<<20))
	}
	if r.HubDetail != "" {
		writef(&b, " (%s)", r.HubDetail)
	}
	b.WriteByte('\n')
	state = "not valid"
	switch {
	case !r.HubUp || r.TokenUnchecked:
		state = "not checked"
	case r.TokenOK:
		state = "ok"
	case r.TokenUnavailable:
		state = "not available"
	}
	writef(&b, "token: %s", state)
	if r.TokenDetail != "" {
		writef(&b, " (%s)", r.TokenDetail)
	}
	b.WriteByte('\n')
	if r.TokenScope != "" {
		writef(&b, "token scope: %s", r.TokenScope)
		if r.Report.Host != "" {
			writef(&b, " (local host \"%s\")", r.Report.Host)
		}
		b.WriteByte('\n')
		switch r.TokenScope {
		case TokenScopeLegacy:
			b.WriteString("Ask the Iris owner for a token bound to this host before enforcement.\n")
		case TokenScopeUnverified:
			b.WriteString("Upgrade the hub to verify the credential's host scope.\n")
		}
		if r.lastHostMismatchMS > 0 {
			kind := "observed"
			if r.TokenScope == TokenScopeBound {
				kind = "denied"
			}
			writef(&b, "last %s host mismatch: %s\n", kind, time.UnixMilli(r.lastHostMismatchMS).UTC().Format(time.RFC3339))
		}
	}
	if r.hostRepair != "" {
		writef(&b, "%s\n", r.hostRepair)
	}
	for _, c := range r.Report.Clients {
		writef(&b, "%s\t%s\t%s", c.Client, c.Status, c.Version)
		if c.Detail != "" {
			writef(&b, "\t%s", c.Detail)
		}
		if c.localProofDamage != "" {
			writef(&b, "\t%s", c.localProofDamage)
		}
		if c.LastHookAt != "" {
			writef(&b, "\tlast hook %s", c.LastHookAt)
		}
		b.WriteByte('\n')
	}
	if r.localMarkerDamage != "" {
		writef(&b, "local sessions without a client observation\t%s\t%s\n", r.localMarkerDamage, currentEndMarkerDiagnostic)
	}
	if r.markerScanNote != "" {
		writef(&b, "local sessions: %s\n", r.markerScanNote)
	}
	if r.Case != "" {
		writef(&b, "case policy: %s\n", r.Case)
	}
	if r.ClaimScope != "" {
		writef(&b, "claim auto scope: %s\n", r.ClaimScope)
	}
	if r.Guard != "" {
		writef(&b, "pre-commit guard: %s\n", r.Guard)
	}
	if r.LineEndings != "" {
		writef(&b, "line endings: %s\n", r.LineEndings)
	}
	for _, line := range r.Scope {
		writef(&b, "shell scope: %s\n", line)
	}
	for _, line := range r.Wake {
		writef(&b, "%s\n", line)
	}
	for _, line := range r.KimiWake {
		writef(&b, "kimi wake: %s\n", line)
	}
	if r.Stored {
		b.WriteString("stored: yes\n")
	} else if r.StoreError != "" {
		writef(&b, "stored: no (%s)\n", r.StoreError)
	}
	return b.String()
}

func checkClient(ctx context.Context, opt Options, c integrate.Client) (row ClientReport) {
	row = ClientReport{Client: c.Name(), Status: StatusNotConfigured, Detail: "configuration is absent"}
	bin, binErr := opt.Layout.Binary(c.Name())
	var versionErr error
	if binErr == nil {
		row.Version, versionErr = commandVersion(ctx, bin, opt.VersionTimeout)
		if row.Client == integrate.Cursor && unifiedGrokVersion(row.Version) {
			row.cursorReplacement = cursorReplacementDetail(bin, row.Version)
			row.Version = ""
			row.Status = StatusNeedsHuman
			row.Detail = row.cursorReplacement
			return row
		}
	}
	// Iris is measured on Kimi Code 2. An older kimi, whether an early Kimi Code or the
	// separate kimi-cli, says so here instead of reporting missing configuration.
	if oldKimi(row) {
		applyVersion(&row)
		return row
	}
	step, note := c.Human(), ""
	if r, ok := c.(integrate.Reviewer); ok {
		step, note = r.Review(opt.Layout)
	}
	// A canary failure must stay visible as silent, but cannot stand in for
	// a human step the client still needs. Check that step before any canary
	// error can return, and preserve it independently of the diagnostic grade.
	defer func() {
		if row.Status == StatusSilent && step != "" {
			row.readinessStatus, row.readinessDetail = StatusNeedsHuman, step
		}
	}()
	in, err := c.Canary(opt.Layout)
	if err != nil {
		if errors.Is(err, integrate.ErrNotConfigured) {
			if binErr != nil {
				row.Detail = "client binary not found"
			}
		} else {
			row.Status = StatusSilent
			row.Detail = err.Error()
		}
		return row
	}
	dir, dirErr := os.MkdirTemp("", "iris-canary-")
	if dirErr != nil {
		dir = string(os.PathSeparator)
	} else {
		defer func() { _ = os.RemoveAll(dir) }()
	}
	payload := canaryPayload(c.Name(), dir)
	nonce := canaryNonce()
	ran, runErr := in.Run(ctx, payload, hook.CanaryNonce+"="+nonce)
	if runErr != nil {
		row.Status = StatusSilent
		row.Detail = "hook command failed: " + runErr.Error()
		return row
	}
	if err := validHook(c.Name(), ran.Stdout, ran.Exit); err != nil {
		row.Status = StatusSilent
		row.Detail = err.Error()
		return row
	}
	// The canary ran one hook. The rest of the configuration, every other hook event and the
	// MCP entry, is checked against what iris integrate would write (gap review C3).
	drift, err := opt.Layout.Drift(c)
	if err != nil {
		row.Status = StatusSilent
		row.Detail = err.Error()
		return row
	}
	if len(drift) > 0 {
		row.Status = StatusNeedsHuman
		row.Detail = "configuration differs from what iris integrate installs (" + strings.Join(homeRelative(opt.Layout, drift), ", ") + "): run iris integrate " + c.Name()
		return row
	}
	// Exit 0 and valid JSON are what a stand-in prints too. Only iris hook answers the nonce,
	// so its line proves this configured command reaches Iris (gap review C3). It cannot prove
	// that the client loads the command and fires it; doctor --live does that. With no drift,
	// the command runs the iris that integrate would name. When that is another file than this
	// doctor, it may simply be an older iris, from before the receipt, so doctor says that.
	if !bytes.Contains(ran.Stderr, []byte("iris: canary "+nonce+"\n")) {
		if hooks := opt.Layout.Iris(); !sameFile(opt.self(), hooks) {
			row.Status = StatusNeedsHuman
			row.Detail = "the hooks run another iris than this doctor, " + hooks + " (" + describeVersion(commandVersion(ctx, hooks, opt.VersionTimeout)) + "), and it gave no canary receipt, as an iris from before the receipt does not: update that iris, or run doctor from it"
			return row
		}
		row.Status = StatusSilent
		row.Detail = "the hook command answered, but not from Iris: no canary receipt on stderr"
		return row
	}
	if step != "" {
		row.Status = StatusNeedsHuman
		row.Detail = step
		return row
	}
	row.Status = StatusOK
	row.Detail = note
	switch {
	case binErr != nil:
		row.Status = StatusNeedsHuman
		row.Detail = "client binary not found"
	case errors.Is(versionErr, context.DeadlineExceeded):
		// The hook has just answered, so a slow version call is a note, not a fault.
		row.Detail = "version check timed out"
	case versionErr != nil:
		row.Status = StatusNeedsHuman
		row.Detail = "version check failed: " + versionErr.Error()
	}
	return row
}

// failureWindow is how long a failed hook counts against a client. An old failure
// says nothing about whether the client is protected now.
const failureWindow = 24 * time.Hour

const cursorClaudeHookWarning = "warning: Cursor ran Claude Code hooks. Iris skipped their work and cannot prevent Cursor from launching them."
const grokClaudeHookWarning = "warning: Grok ran Claude Code hooks. Iris skipped their work and cannot prevent Grok from launching them."
const cursorClaudeMCPWarning = "warning: Cursor cross-loads the Claude Code plugin's MCP server. `agent mcp disable plugin-iris-iris` (~/.cursor/projects/<project>/mcp-disabled.json) disables that server for one project. Iris cannot prevent Cursor from launching plugin processes."

// slowLimit is how many over-budget shell reconciliations in failureWindow a client can have
// before doctor says so. One is a cold cache; many mean changes routinely go unclaimed.
const slowLimit = 10

// applyFailures grades each client by its entries in hook-failures.log, beside the token
// file. A failure that shows the hook is broken makes the client silent: that hook did not
// protect the turn. A shell reconcile that only ran past its budget is degraded: the row
// keeps its status with a note, unless there were more than slowLimit of them, which makes it
// slow. A session-file operation a hook skipped leaves the hook's allow or deny unchanged, so the
// row keeps its status and says how many were skipped and what that may delay (ADR 017). An entry
// proves that a hook ran, so it counts even when doctor found no configuration.
func applyFailures(res *Result, tokenFile string, now time.Time) error {
	return applyFailuresFrom(context.Background(), res, tokenFile, "", now, defaultEndMarkerScanConfig())
}

const currentEndMarkerDiagnostic = "this damaged end marker prevents this session from registering, so it has no hub binding, no mail delivery and no claims, while hooks still allow edits and commands. Stop that session's client, hooks, MCP shim and watch. Verify the configured hub and that session's history. Repair the marker with the verified ended generation (a single decimal), or archive it (move it aside), then restart the client"

// forbiddenDiagnostic explains hook.HubForbidden, which the hub answers without naming the repository.
const forbiddenDiagnostic = "forbidden means that this computer was added by a member, who has no write access to the repository of that checkout. Hooks claim nothing there until an operator gives the account rw in the console. If the console doesn't list the repository, the hub doesn't know it yet: first a session has to start there on a computer of the hub's owner or of an operator"

func applyFailuresFrom(ctx context.Context, res *Result, tokenFile, fallbackTokenFile string, now time.Time, scanConfig endMarkerScanConfig) error {
	if strings.TrimSpace(tokenFile) == "" {
		return nil
	}
	entries, failErr := readMergedLog(tokenFile, fallbackTokenFile, hook.ReadRecentFailures)
	seen, obsErr := readMergedLog(tokenFile, fallbackTokenFile, hook.ReadRecentObservations)
	entries = append(entries, seen...)
	broken := map[string][]hook.Failure{}
	degraded := map[string]int{}
	lostReceipts := map[string]int{}
	skipped := map[string]int{}
	observed := map[string]map[string]int{}
	reconcileSkipped := map[string]map[string]int{}
	proofDamage := map[string]map[string]int{}
	markerDamage := map[string]map[string]string{}
	markerClients := map[string]string{}
	otherDamage := map[string]bool{}
	for _, entry := range entries {
		name := integrate.Canonical(entry.Client)
		if name != "" && entry.Observed() {
			if kind, path, ok := observedLocalPath(entry.Error); ok && kind == hook.DamagedGenerationProof && strings.HasSuffix(path, ".ended") {
				markerClients[path] = name
			}
		}
		if name == "" || now.Sub(entry.Time) > failureWindow {
			continue
		}
		if entry.Degraded() {
			degraded[name]++
			continue
		}
		if entry.ShellReceiptLost() {
			lostReceipts[name]++
			continue
		}
		if entry.Skipped() {
			skipped[name]++
			continue
		}
		if entry.Observed() {
			// Observations give context. A separate failure entry grades a fail-open.
			if observed[name] == nil {
				observed[name] = map[string]int{}
			}
			note := entry.Error
			switch kind, count, ok := hook.ParseReconcileSkipped(note); {
			case ok:
				note = kind
				if reconcileSkipped[name] == nil {
					reconcileSkipped[name] = map[string]int{}
				}
				reconcileSkipped[name][kind] += count
			default:
				if kind, path, ok := observedLocalPath(note); ok {
					note = kind
					display := localObservationDisplay(kind, path)
					if proofDamage[name] == nil {
						proofDamage[name] = map[string]int{}
					}
					proofDamage[name][display]++
					if kind == hook.DamagedGenerationProof {
						if strings.HasSuffix(path, ".ended") {
							if markerDamage[name] == nil {
								markerDamage[name] = map[string]string{}
							}
							markerDamage[name][display] = path
						} else {
							otherDamage[name] = true
						}
					}
				}
			}
			observed[name][note]++
			continue
		}
		broken[name] = append(broken[name], entry)
	}

	observedSet := map[string]bool{}
	for _, markers := range markerDamage {
		for _, path := range markers {
			observedSet[path] = true
		}
	}
	observedPaths := make([]string, 0, len(observedSet))
	for path := range observedSet {
		observedPaths = append(observedPaths, path)
	}
	sort.Strings(observedPaths)
	scan := scanDamagedEndMarkers(ctx, tokenFile, fallbackTokenFile, observedPaths, scanConfig)
	res.markerScanNote = scan.note()
	res.Report.CurrentDamagedEndMarkers = len(scan.damaged)
	res.Report.EndMarkerScanIncomplete = scan.incomplete != ""
	localDamage := map[string]int{}
	for _, path := range scan.damaged {
		display := localObservationDisplay(hook.DamagedGenerationProof, path)
		name := markerClients[path]
		if name == "" {
			localDamage[display+" (still damaged)"]++
			continue
		}
		if proofDamage[name] == nil {
			proofDamage[name] = map[string]int{}
		}
		if proofDamage[name][display] == 0 {
			proofDamage[name][display] = 1
		}
		if markerDamage[name] == nil {
			markerDamage[name] = map[string]string{}
		}
		markerDamage[name][display] = path
	}
	res.currentMarkerDamage = len(localDamage) > 0
	res.localMarkerDamage = observedText(localDamage)

	for i := range res.Report.Clients {
		row := &res.Report.Clients[i]
		if row.readinessStatus == "" {
			row.readinessStatus, row.readinessDetail = row.Status, row.Detail
		}
		if row.currentDetail == nil {
			detail := row.Detail
			row.currentDetail = &detail
		}
		row.Detail = *row.currentDetail
		n := degraded[row.Client]
		switch {
		case len(broken[row.Client]) > 0:
			row.Status = StatusSilent
			row.Detail = joinDetail(row.Detail, "hook failed open in the last 24 h; edits may have gone unclaimed: "+brokenText(broken[row.Client]))
			if slices.ContainsFunc(broken[row.Client], func(f hook.Failure) bool { return f.Error == hook.HubForbidden }) {
				row.Detail = joinDetail(row.Detail, forbiddenDiagnostic)
			}
		case n > slowLimit:
			row.Status = StatusSlow
			row.Detail = joinDetail(row.Detail, fmt.Sprintf("%d shell reconciliations ran past their budget (%s, or %s for a hub on this machine) in 24 h, so those commands' changes went unclaimed; git status or the hub is slow here, as on a big or cold worktree, a loaded machine or a slow network", n, hook.RemoteReconcileDeadline, hook.ReconcileDeadline))
		case n > 0:
			row.Detail = joinDetail(row.Detail, fmt.Sprintf("degraded: %d shell reconciliation(s) ran past their budget in 24 h", n))
		}
		if k := lostReceipts[row.Client]; k > 0 {
			row.Detail = joinDetail(row.Detail, fmt.Sprintf("%d shell receipt(s) could not be saved or read in 24 h; shell edits may have gone unclaimed", k))
		}
		if k := skipped[row.Client]; k > 0 {
			row.Detail = joinDetail(row.Detail, fmt.Sprintf("skipped in 24 h: %d session-file operation(s), which may delay an attention note, a wake's consumption or the cleanup of session files; the hooks' allow or deny was unaffected", k))
		}
		if seen := observed[row.Client]; len(seen) > 0 {
			row.Detail = joinDetail(row.Detail, "observed in 24 h: "+observedText(seen))
			if n := reconcileSkipped[row.Client][hook.ReconcileSkippedClaimReserve]; n > 0 {
				row.Detail = joinDetail(row.Detail, fmt.Sprintf("shell reconcile skipped %d path(s) due to the %s reserve (keeping headroom up to 500 live claims for edits and explicit claims); move dependency or cache directories outside the checkout or add them to .gitignore", n, hubclient.SkipReasonClaimReserve))
			}
			if n := reconcileSkipped[row.Client][hook.ReconcileSkippedUnusablePath]; n > 0 {
				row.Detail = joinDetail(row.Detail, fmt.Sprintf("shell reconcile skipped %d status path(s) whose names cannot be compared or claimed", n))
			}
			if n := reconcileSkipped[row.Client][hook.ReconcileSkippedUnknown]; n > 0 {
				row.Detail = joinDetail(row.Detail, fmt.Sprintf("shell reconcile skipped %d path(s) for an unrecognized reason", n))
			}
			if seen[hook.RestoreFloorRefused]+seen[hook.RestoreFloorHubTooOld] > 0 {
				row.Detail = joinDetail(row.Detail, "the hook kept its generation proof and left the session unregistered. Edits may have gone unclaimed. Verify the configured hub and its restore history, or start a new client session")
			}
			if seen[hook.SessionsLockTimeout] > 0 {
				row.Detail = joinDetail(row.Detail, "the hook could not finish registration because the sessions directory lock stayed busy. If timeouts recur, try running fewer concurrent client sessions that share the directory")
			}
			if seen[hook.EndedGenerationRefused]+seen[hook.BindingGenerationRefused] > 0 || otherDamage[row.Client] {
				row.Detail = joinDetail(row.Detail, "start a new client session to obtain fresh proof. To resume this session, verify the configured hub and its session history before archiving any named file. Keep the end marker while it protects against a backup of the ended session")
			}
			if seen[hook.SessionEvidenceCleanupFailed] > 0 {
				row.Detail = joinDetail(row.Detail, "SessionEnd wrote the end marker, which still vetoes the ended session, but could not remove the named leftover proof file. Keep the .ended marker and archive or remove the named leftover file once the session is closed")
			}
			if row.Client == integrate.Claude {
				if seen["cross-load: ran in a session of cursor"] > 0 {
					row.Detail = joinDetail(row.Detail, cursorClaudeHookWarning)
				}
				if seen["cross-load: ran in a session of grok"] > 0 {
					row.Detail = joinDetail(row.Detail, grokClaudeHookWarning)
				}
				if seen[binding.ClientMismatchObservation(integrate.Claude, integrate.Cursor)] > 0 {
					row.Detail = joinDetail(row.Detail, cursorClaudeMCPWarning)
				}
			}
		}
		if markers := markerDamage[row.Client]; len(markers) > 0 {
			unknown := false
			for display, path := range markers {
				state, ok := scan.states[path]
				if !ok {
					state = "not rechecked"
					unknown = true
				}
				row.currentProofDamage = row.currentProofDamage || state == "still damaged"
				proofDamage[row.Client][display+" ("+state+")"] = proofDamage[row.Client][display]
				delete(proofDamage[row.Client], display)
			}
			switch {
			case row.currentProofDamage:
				row.Detail = joinDetail(row.Detail, currentEndMarkerDiagnostic)
			case unknown:
				row.Detail = joinDetail(row.Detail, "the current state of an observed damaged end marker is unknown because the scan is incomplete")
			default:
				row.Detail = joinDetail(row.Detail, "the damaged end marker has been repaired or archived since the observation and no longer blocks registration")
			}
		}
		if paths := proofDamage[row.Client]; len(paths) > 0 {
			row.localProofDamage = observedText(paths)
		}
		row.unusable = observed[row.Client][binding.ObservedUnusable] > 0
	}
	return errors.Join(failErr, obsErr)
}

func localObservationDisplay(kind, path string) string {
	displayPath := path
	if strings.IndexFunc(path, func(r rune) bool { return !unicode.IsPrint(r) }) >= 0 {
		displayPath = strconv.Quote(path)
	}
	return kind + " at " + displayPath
}

// unusableHint says what doctor's own evidence makes of calls that named a session without a
// usable Execution (ADR 017). The hub knows when a hook of this client from this system last
// reached it, and seen is that answer, or nil when doctor could not ask. Hooks that never ran
// call for the review in /hooks. A hook that did run on this system makes the review an unlikely
// fix, so doctor names the other causes instead: the hub restarted and the session had not
// reattached, or the client named a session its hooks did not register, which the shim cannot
// bind. The hub's evidence is per host and client, not per session, so doctor also says that a
// session whose own hooks did not run while other sessions' hooks did looks the same.
func unusableHint(row *ClientReport, seen map[string]string, now time.Time) {
	if !row.unusable {
		return
	}
	last := seen[row.Client]
	at, err := time.Parse(time.RFC3339Nano, last)
	var hint string
	switch {
	case seen == nil || last != "" && err != nil:
		hint = "doctor could not learn when a Codex hook from this system last reached the hub. It cannot tell whether the hooks need review in /hooks, or whether they run and the cause is a hub restart or calls that name a session the hooks did not register"
	case last == "" || now.Sub(at) > failureWindow:
		hint = "no Codex hook from this system reached the hub in those 24 h, so the hooks may not run: review them once in /hooks"
	default:
		hint = "a Codex hook from this system reached the hub at " + last + ", so hooks run here. Either the hub restarted and that session had not reattached, or this Codex gives its tool calls a different session id from the one it gives its hooks; in that case this version of Iris cannot bind the session the calls name. A session whose own hooks did not run while other sessions' hooks did looks the same to doctor"
	}
	row.Detail = joinDetail(row.Detail, hint)
}

// failureGroups is how many kinds of failure one doctor line names before it says how many more.
const failureGroups = 5

// brokenText names each kind of failure once: its event, stage and text, how often it
// happened, and when it last did, newest first. A crash loop that logged one failure a
// hundred times reads as one entry with its count, not a hundred.
func brokenText(entries []hook.Failure) string {
	type group struct {
		text  string
		count int
		last  time.Time
	}
	by := map[string]*group{}
	var groups []*group
	for _, e := range entries {
		text := e.Event + " " + e.Stage + ": " + e.Error
		g := by[text]
		if g == nil {
			g = &group{text: text}
			by[text] = g
			groups = append(groups, g)
		}
		g.count++
		if e.Time.After(g.last) {
			g.last = e.Time
		}
	}
	sort.SliceStable(groups, func(i, j int) bool { return groups[i].last.After(groups[j].last) })
	parts := []string{}
	for i, g := range groups {
		if i == failureGroups {
			parts = append(parts, fmt.Sprintf("and %d more", len(groups)-i))
			break
		}
		at := g.last.UTC().Format("15:04") + " UTC"
		if g.count == 1 {
			parts = append(parts, g.text+", at "+at)
			continue
		}
		parts = append(parts, fmt.Sprintf("%s ×%d, last at %s", g.text, g.count, at))
	}
	return strings.Join(parts, "; ")
}

// failureRead is how many log entries doctor reads: enough to count past slowLimit for every
// client at once, and still within the 64 KiB the log keeps.
const failureRead = 500

// sameDir reports whether two file paths reside in the same directory, either lexically or
// through filesystem links/aliases (such as symlinks or /var vs /private/var).
func sameDir(a, b string) bool {
	dirA, dirB := filepath.Clean(filepath.Dir(a)), filepath.Clean(filepath.Dir(b))
	return dirA == dirB || sameFile(dirA, dirB)
}

// readMergedLog reads recent entries beside primary and, when fallback resides in a different
// directory (as when client.json relocates token_file), beside fallback as well, merging both
// logs in chronological order and retaining the newest failureRead entries. Entries from any
// readable log are returned alongside any read error from the other log so partial diagnostics
// are never discarded. Of entries that say the same for one cause only the newest is kept.
func readMergedLog(primary, fallback string, read func(string, int) ([]hook.Failure, error)) ([]hook.Failure, error) {
	entries, primaryErr := read(primary, failureRead)
	if strings.TrimSpace(fallback) == "" || sameDir(primary, fallback) {
		return newestPerCause(entries), primaryErr
	}
	extra, fallbackErr := read(fallback, failureRead)
	entries = append(entries, extra...)
	sort.SliceStable(entries, func(i, j int) bool { return entries[i].Time.Before(entries[j].Time) })
	entries = newestPerCause(entries)
	if len(entries) > failureRead {
		entries = entries[len(entries)-failureRead:]
	}
	return entries, errors.Join(primaryErr, fallbackErr)
}

// newestPerCause keeps only the latest of the entries that have the same client, text and key. The
// hook repeats those while a cause lasts, and they are one observation (#747). It goes by their
// time, because a log is out of order after a clock was set back. Entries without a key all stay.
func newestPerCause(entries []hook.Failure) []hook.Failure {
	type cause struct{ client, text, key string }
	newest := map[cause]int{}
	for i, e := range entries {
		c := cause{e.Client, e.Error, e.Key}
		if last, seen := newest[c]; !seen || !e.Time.Before(entries[last].Time) {
			newest[c] = i
		}
	}
	kept := make([]hook.Failure, 0, len(entries))
	for i, e := range entries {
		if e.Key == "" || newest[cause{e.Client, e.Error, e.Key}] == i {
			kept = append(kept, e)
		}
	}
	return kept
}

func joinDetail(detail, note string) string {
	if detail == "" {
		return note
	}
	return detail + "; " + note
}

// published is the report as a hub from before "slow" accepts it: such a hub refuses the whole
// report, so a slow row goes as silent with its grade in the detail.
func published(r Report) Report {
	out := r
	out.Clients = make([]ClientReport, len(r.Clients))
	for i, c := range r.Clients {
		if c.Status == StatusSlow {
			c.Status = StatusSilent
			c.Detail = "slow: " + c.Detail
		}
		out.Clients[i] = c
	}
	return out
}

// storeReport sends the report as graded. A hub from before "slow" refuses the whole report,
// so it then gets slow as silent, with the grade in the detail.
func storeReport(ctx context.Context, base, token string, report Report, hc *http.Client) error {
	err := putReport(ctx, base, token, report, hc)
	if errors.Is(err, errReportRefused) && hasSlow(report) {
		err = putReport(ctx, base, token, published(report), hc)
	}
	return err
}

func hasSlow(r Report) bool {
	for _, c := range r.Clients {
		if c.Status == StatusSlow {
			return true
		}
	}
	return false
}

// errReportRefused is a hub's 400 for a report it does not accept.
var errReportRefused = errors.New("the hub refused the report")

func validHook(client string, stdout []byte, exit int) error {
	if exit != 0 {
		return fmt.Errorf("hook command exited %d", exit)
	}
	body := bytes.TrimSpace(stdout)
	if client == integrate.Kimi && len(body) == 0 {
		return nil
	}
	if !json.Valid(body) {
		return errors.New("hook output is not valid JSON")
	}
	return nil
}

func commandVersion(ctx context.Context, bin string, limit time.Duration) (string, error) {
	return integrate.CommandVersion(ctx, bin, limit)
}

func canaryPayload(client, cwd string) []byte {
	quoted, _ := json.Marshal(cwd)
	switch client {
	case integrate.Copilot:
		return []byte(fmt.Sprintf(`{"sessionId":"iris-canary","cwd":%s}`, quoted))
	case integrate.Cursor:
		return []byte(fmt.Sprintf(`{"conversation_id":"iris-canary","cwd":%s,"hook_event_name":"sessionStart"}`, quoted))
	case integrate.Antigravity:
		return []byte(fmt.Sprintf(`{"conversationId":"iris-canary","workspacePaths":[%s]}`, quoted))
	default:
		return []byte(fmt.Sprintf(`{"session_id":"iris-canary","cwd":%s,"hook_event_name":"SessionStart"}`, quoted))
	}
}

// TokenScope is the result of checking a credential against the local host.
type TokenScope string

const (
	TokenScopeBound       TokenScope = "bound"
	TokenScopeLegacy      TokenScope = "legacy"
	TokenScopeRefused     TokenScope = "refused"
	TokenScopeUnverified  TokenScope = "unverified"
	TokenScopeUnavailable TokenScope = "unavailable"
)

const tokenScopePath = "/v1/token-scope"

// hubProbe is what one run learned about the hub and the token.
type hubProbe struct {
	up, tokenOK, unchecked, unavailable bool
	hostScopeMissing                    bool
	scope                               TokenScope
	lastMismatchMS                      int64
	// databaseBytes is the hub database's size, which grows with mail (ADR 006).
	databaseBytes       int64
	detail, tokenDetail string
}

// hubRequest sends one call. An empty token sends no credential; the status
// probe uses that. A non-empty token is a bearer, and this is the only place
// doctor attaches one: the scope probe, the stored report, last-hook times
// and the case warning. The target must pass
// hubclient.ValidateURL first, the same rule as the probe (https, or http only
// for the literal hosts 127.0.0.1 and ::1, and never a URL that carries
// credentials). Anything else is refused before
// the header is set and before the client runs. The check cannot see a
// redirect a transport might apply later; Exchange refuses every redirect
// and returns an error that does not include the Location.
// It cannot catch a bearer attached anywhere else, and a refusal does not
// recall a token that has already left the machine.
func hubRequest(ctx context.Context, method, target, token string, body io.Reader, hc *http.Client) (*http.Response, error) {
	if token != "" {
		if err := hubclient.ValidateURL(target); err != nil {
			return nil, err
		}
	}
	req, err := http.NewRequestWithContext(ctx, method, target, body)
	if err != nil {
		return nil, err
	}
	if token != "" {
		req.Header.Set("Authorization", "Bearer "+token)
	}
	if body != nil {
		req.Header.Set("Content-Type", "application/json")
	}
	// The token must not follow a redirect to another scheme, host or port.
	return hubclient.Exchange(hc, req)
}

func probeHub(ctx context.Context, base, token, host string, tokenErr error, hc *http.Client) hubProbe {
	probe := hubProbe{scope: TokenScopeUnavailable}
	if err := hubclient.ValidateURL(base); err != nil {
		probe.detail = err.Error()
		return probe
	}
	root := strings.TrimRight(base, "/")
	res, err := hubRequest(ctx, http.MethodGet, root+"/v1/status", "", nil, hc)
	if errors.Is(err, hubclient.ErrRedirect) {
		probe.detail = err.Error()
		return probe
	}
	if err != nil {
		probe.detail = "hub unreachable"
		return probe
	}
	var status struct {
		DatabaseBytes int64 `json:"database_bytes"`
	}
	_ = json.NewDecoder(res.Body).Decode(&status) // an older hub does not say, which leaves 0
	_ = res.Body.Close()
	if res.StatusCode >= 500 {
		probe.detail = fmt.Sprintf("hub status %d", res.StatusCode)
		return probe
	}
	probe.up = true
	if tokenErr != nil {
		probe.unavailable, probe.tokenDetail = true, tokenErr.Error()
		return probe
	}
	// Without a valid host ID the scope is asked for with no host at all, so an invalid name never
	// leaves this machine (#597). A current hub still judges the token (401) before it refuses
	// the missing host (400), and a hub from before token scopes answers its unknown-route 404,
	// after which the legacy check runs as it did before host IDs.
	hostless := !config.ValidHostID(host)
	if hostless {
		host = ""
	}
	var hostRefused bool
	probe.scope, probe.lastMismatchMS, hostRefused = probeTokenScope(ctx, root, token, host, hc)
	switch {
	case probe.scope == TokenScopeRefused:
		probe.tokenDetail = "token was rejected. Ask the Iris owner for a token bound to this host"
	case probe.scope == TokenScopeUnverified:
		probe.tokenOK, probe.unchecked, probe.tokenDetail = probeLegacyToken(ctx, root, token, hc)
	case !hostless && (probe.scope == TokenScopeBound || probe.scope == TokenScopeLegacy):
		probe.tokenOK = true
	case hostless && hostRefused:
		probe.unchecked, probe.hostScopeMissing = true, true
		probe.tokenDetail = "this machine has no valid host ID, so the hub accepted the token but its scope was not checked"
	default:
		// Includes a hub that claims a scope for no host: no host, no scope.
		probe.scope = TokenScopeUnavailable
		probe.unchecked, probe.tokenDetail = true, "token scope check failed"
	}
	if probe.tokenOK {
		probe.databaseBytes = status.DatabaseBytes
	}
	return probe
}

// probeTokenScope asks the hub for the token's scope on host. An empty host sends no host
// parameter. hostRefused is a current hub's 400 bad_request, which is how it refuses that.
func probeTokenScope(ctx context.Context, root, token, host string, hc *http.Client) (scope TokenScope, lastMismatchMS int64, hostRefused bool) {
	target := root + tokenScopePath
	if host != "" {
		target += "?" + url.Values{"host": {host}}.Encode()
	}
	res, err := hubRequest(ctx, http.MethodGet, target, token, nil, hc)
	if err != nil {
		return TokenScopeUnavailable, 0, false
	}
	defer func() { _ = res.Body.Close() }()
	if res.StatusCode == http.StatusUnauthorized {
		return TokenScopeRefused, 0, false
	}
	const maxScopeReplyBytes = 4096
	raw, err := io.ReadAll(io.LimitReader(res.Body, maxScopeReplyBytes+1))
	if err != nil || len(raw) > maxScopeReplyBytes {
		return TokenScopeUnavailable, 0, false
	}
	var reply struct {
		Scope          TokenScope `json:"scope"`
		LastMismatchMS int64      `json:"last_mismatch_ms"`
		Error          struct {
			Code    string `json:"code"`
			Message string `json:"message"`
		} `json:"error"`
	}
	if err := json.Unmarshal(raw, &reply); err != nil {
		return TokenScopeUnavailable, 0, false
	}
	if res.StatusCode == http.StatusOK && reply.Error.Code == "" && reply.Error.Message == "" &&
		(reply.Scope == TokenScopeBound || reply.Scope == TokenScopeLegacy) {
		return reply.Scope, reply.LastMismatchMS, false
	}
	if res.StatusCode == http.StatusNotFound && reply.Scope == "" &&
		reply.Error.Code == "not_found" && reply.Error.Message == "unknown API route" {
		return TokenScopeUnverified, 0, false
	}
	return TokenScopeUnavailable, 0, res.StatusCode == http.StatusBadRequest && reply.Error.Code == "bad_request"
}

func probeLegacyToken(ctx context.Context, root, token string, hc *http.Client) (ok, unchecked bool, detail string) {
	res, err := hubRequest(ctx, http.MethodGet, root+"/v1/agents", token, nil, hc)
	if err != nil {
		return false, true, "legacy token check failed"
	}
	_, _ = io.Copy(io.Discard, res.Body)
	_ = res.Body.Close()
	switch {
	case res.StatusCode == http.StatusUnauthorized:
		return false, false, "token was rejected"
	case res.StatusCode < 200 || res.StatusCode >= 300:
		return false, true, fmt.Sprintf("legacy token check failed: hub status %d", res.StatusCode)
	}
	return true, false, ""
}

func putReport(ctx context.Context, base, token string, report Report, hc *http.Client) error {
	raw, err := json.Marshal(report)
	if err != nil {
		return err
	}
	res, err := hubRequest(ctx, http.MethodPut, strings.TrimRight(base, "/")+"/v1/ui/doctor", token, bytes.NewReader(raw), hc)
	if err != nil {
		return err
	}
	defer func() { _ = res.Body.Close() }()
	_, _ = io.Copy(io.Discard, res.Body)
	if res.StatusCode == http.StatusBadRequest {
		return fmt.Errorf("PUT /v1/ui/doctor: %s: %w", hubclient.StatusLine(res.StatusCode), errReportRefused)
	}
	// The status is rendered from its code: a received reason phrase can carry a credential.
	if res.StatusCode < 200 || res.StatusCode >= 300 {
		return fmt.Errorf("PUT /v1/ui/doctor: %s", hubclient.StatusLine(res.StatusCode))
	}
	return nil
}

func readToken(path string) (string, error) {
	if strings.TrimSpace(path) == "" {
		return "", errors.New("token file is not set")
	}
	b, err := os.ReadFile(path)
	if err != nil {
		if errors.Is(err, os.ErrNotExist) {
			return "", errors.New("token file is missing or empty")
		}
		return "", err
	}
	token := strings.TrimSpace(string(b))
	if token == "" {
		return "", errors.New("token file is missing or empty")
	}
	return token, nil
}

// defaultTokenFile is the token file that hooks, MCP and setup use on this system, so doctor reads
// the same client.json beside it.
func defaultTokenFile(l integrate.Layout) string {
	if v := l.GetenvOr("IRIS_TOKEN_FILE"); v != "" {
		return v
	}
	dir, err := l.IrisConfigDir()
	if err != nil {
		return ""
	}
	return filepath.Join(dir, "hub.token")
}

func closedStdin() io.Reader { return bytes.NewReader(nil) }

// homeRelative shortens paths under home to ~/..., so a report on the hub does not carry the
// user's home directory.
func homeRelative(l integrate.Layout, paths []string) []string {
	home, _ := l.HomeDir() // without a home, Rel below fails and the paths stay whole
	out := make([]string, len(paths))
	for i, p := range paths {
		if rel, err := filepath.Rel(home, p); err == nil && !strings.HasPrefix(rel, "..") {
			p = filepath.Join("~", rel)
		}
		out[i] = p
	}
	return out
}

// canaryNonce is a fresh random value for one canary, which only iris hook echoes back.
func canaryNonce() string {
	var b [16]byte
	_, _ = rand.Read(b[:]) // crypto/rand.Read always fills b or crashes the program.
	return hex.EncodeToString(b[:])
}

// describeVersion says what a version check found, including that it failed or timed out.
func describeVersion(version string, err error) string {
	switch {
	case errors.Is(err, context.DeadlineExceeded):
		return "version check timed out"
	case err != nil:
		return "version check failed: " + err.Error()
	}
	return "version " + hubclient.Sanitize(version)
}

// lastHooks asks the hub when each client's hooks on host last reached it: a session a hook
// registered, an automatic claim or a shell reconcile, never a heartbeat (gap review C4). A
// hub that cannot say, being older, unreachable or refusing, leaves every client unknown.
type hostWakeObservation struct {
	Clients map[string]string               `json:"clients"`
	Wake    map[string]hubclient.WakeReason `json:"wake"`
}

func lastHooks(ctx context.Context, base, token, host string, hc *http.Client) hostWakeObservation {
	res, err := hubRequest(ctx, http.MethodGet, strings.TrimRight(base, "/")+"/v1/hooks/seen?"+url.Values{"host": {host}, "platform": {runtime.GOOS}, "wake": {"1"}}.Encode(), token, nil, hc)
	if err != nil {
		return hostWakeObservation{}
	}
	defer func() { _ = res.Body.Close() }()
	var out hostWakeObservation
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&out) != nil {
		return hostWakeObservation{}
	}
	return out
}

// repositoryPolicyLines reports ADR 003's case warning and ADR 037's claim scope
// using the same guard check. Like a commit, that check can register a repository.
func repositoryPolicyLines(ctx context.Context, base, token, host, dir string, hc *http.Client, authenticated bool) (caseWarning, claimScope string) {
	if dir == "" {
		dir = "."
	}
	repo, err := gitinfo.Find(dir)
	if err != nil {
		return "", ""
	}
	if !authenticated {
		return "", claimScopeText("")
	}
	body, _ := json.Marshal(hubclient.CheckRequest{CommonDir: repo.CommonDir, Host: host, Worktree: repo.Worktree, WorktreeID: repo.WorktreeID, RemoteURL: repo.RemoteURL, OriginFolder: repo.OriginFolder, RootCommit: repo.RootCommit, Paths: []string{}})
	res, err := hubRequest(ctx, http.MethodPost, strings.TrimRight(base, "/")+"/v1/guard/check", token, bytes.NewReader(body), hc)
	if err != nil {
		return "", claimScopeText("")
	}
	defer func() { _ = res.Body.Close() }()
	var out hubclient.CheckResponse
	if res.StatusCode != http.StatusOK || json.NewDecoder(res.Body).Decode(&out) != nil {
		return "", claimScopeText("")
	}
	folds, _ := repo.ConfigValue("core", "ignorecase")
	if out.CasePolicy == "sensitive" && strings.EqualFold(folds, "true") {
		caseWarning = "this repository is case-sensitive at the hub, but this checkout folds case (core.ignorecase), so a claim on a.go does not stop an edit of A.GO here"
	}
	return caseWarning, claimScopeText(out.ClaimAutoScope)
}

func claimScopeText(scope string) string {
	switch scope {
	case "repository":
		return "repository. Automatic claims apply across every worktree and branch."
	case "worktree":
		return "worktree. Cross-worktree automatic overlaps with known checkout identities are advisory for every participant. Those edits can still collide in a shared filesystem or at rebase or merge. Explicit claims and claims without a worktree key apply repository-wide."
	default:
		return "unknown. The hub did not report claim.auto_scope for this checkout."
	}
}

// lineEndingsLine names a worktree where this git reads many tracked files as modified only
// because they hold CRLF and git stores LF, as when a Windows checkout written with
// core.autocrlf=true is used from WSL. Every git status there re-reads those files, so the
// shell reconcile runs past its budget and fails open on every command. The fix is the
// person's to choose; Iris does not change how git reads someone's checkout.
func lineEndingsLine(ctx context.Context, dir string) string {
	if dir == "" {
		dir = "."
	}
	repo, err := gitinfo.Find(dir)
	if err != nil {
		return ""
	}
	// ls-files --eol reads every tracked file, which is slow on a 9p mount (1.4 s for 537 files).
	ctx, cancel := context.WithTimeout(ctx, lineEndingsTimeout)
	defer cancel()
	crlf, text, err := gitinfo.LineEndings(ctx, repo.Worktree)
	if err != nil || crlf < crlfFloor || crlf*2 < text {
		return ""
	}
	return fmt.Sprintf("%d of %d tracked text files hold CRLF line endings that this git reads as changes (core.autocrlf is not true or input here). "+
		"Each already reads as modified, so a shell command's change to one goes unseen, and git status re-reads them all, which can keep the reconcile past its budget, where it detects nothing. "+
		"Advice, not something doctor changes: if this is a Windows checkout used from WSL, set `git config core.autocrlf true` in it, "+
		"or use it only from the git that wrote it", crlf, text)
}

// lineEndingsTimeout bounds the check; past it doctor says nothing about line endings.
const lineEndingsTimeout = 10 * time.Second

// crlfFloor keeps a few CRLF files, which an editor can write in any repository, from being
// reported as a misconfigured checkout.
const crlfFloor = 20

// observedLocalPath separates a generation-file path from an observation that names one.
// The kind is what a stored report may count. The path stays on the machine that holds the file.
// The longer refusal is listed first so it is not read as the shorter one.
func observedLocalPath(note string) (kind, path string, ok bool) {
	for _, kind := range []string{hook.RestoreFloorHubTooOld, hook.DamagedGenerationProof, hook.RestoreFloorRefused, hook.EndedGenerationRefused, hook.BindingGenerationRefused, hook.SessionEvidenceWriteFailed, hook.SessionEvidenceCleanupFailed} {
		if path, ok := strings.CutPrefix(note, kind+" at "); ok {
			return kind, path, true
		}
	}
	return "", "", false
}

// observedText lists observations with their counts, in a stable order.
func observedText(seen map[string]int) string {
	texts := make([]string, 0, len(seen))
	for text := range seen {
		texts = append(texts, text)
	}
	sort.Strings(texts)
	for i, text := range texts {
		texts[i] = fmt.Sprintf("%s (%d)", text, seen[text])
	}
	return strings.Join(texts, "; ")
}

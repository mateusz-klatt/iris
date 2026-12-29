package hook

import (
	"context"
	"crypto/rand"
	"encoding/json"
	"path"
	"path/filepath"
	"sort"

	"github.com/mateusz-klatt/iris/internal/budget"
	"github.com/mateusz-klatt/iris/internal/claimpath"
	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

const (
	shellWitnessVersion = 2
	// If staged evidence would exceed either cap, keep the receipt without it (ADR 054).
	maxWitnessBeforePaths = 1000
	maxWitnessBytes       = 32 << 10
	// A receipt without staged evidence can still name a reduced scope near the hub's
	// default 64 KiB request cap. Allow for the different JSON encoding of the scope key.
	maxShellReceiptBytes = 128 << 10
	// maxStagedChangedBytes bounds staged_changed on the wire so status + staged_changed stays
	// well under the hub's default 64 KiB MaxRequestBytes limit (ADR 054).
	maxStagedChangedBytes = 12 << 10
)

type shellWitness struct {
	V           int      `json:"v"`
	Client      Client   `json:"client"`
	SessionID   string   `json:"session_id"`
	Worktree    string   `json:"worktree"`
	WorktreeID  string   `json:"worktree_id,omitempty"`
	ExecutionID string   `json:"execution_id"`
	Generation  int      `json:"generation"`
	ScopeKey    string   `json:"scope_key"`
	CallIDHash  string   `json:"tool_call_id_hash,omitempty"`
	HeadOID     string   `json:"head_oid,omitempty"`
	BeforePaths []string `json:"before_paths,omitempty"`
}

func (w shellWitness) matchesEvent(ev Event, repo gitinfo.Repo) bool {
	if w.Client != ev.Client || w.SessionID != ev.SessionID || w.CallIDHash != shellCallIDHash(ev) {
		return false
	}
	if w.WorktreeID != "" && repo.WorktreeID != "" {
		return w.WorktreeID == repo.WorktreeID
	}
	return gitinfo.SameWorktree(w.Worktree, repo.Worktree)
}

func (w shellWitness) fits(ev Event, repo gitinfo.Repo, execID string, gen int) bool {
	// A combined request can lack an exact Execution ID for its generation. Its
	// session identity and generation still select the Execution on the hub.
	return w.matchesEvent(ev, repo) && gen > 0 && w.Generation == gen &&
		w.ExecutionID != "" && (execID == "" || w.ExecutionID == execID)
}

type stagedCheck struct {
	verified bool
	changed  []string
}

type shellWitnessMemory interface {
	clearShellWitness(ctx context.Context, client Client, session, callIDHash string)
	saveShellWitness(ctx context.Context, w shellWitness)
	takeShellWitness(ctx context.Context, client Client, session, callIDHash string) (shellWitness, bool)
}

func (m fileMemory) shellWitnessPath(client Client, session, callIDHash string) string {
	// Older hooks read shell-<session hash>. A separate namespace keeps them from
	// using a receipt while allowing the same session directory sweep to collect both.
	p := filepath.Join(m.dir, "shell-receipt-"+filepath.Base(m.name(string(client), session)))
	if callIDHash != "" {
		p += "-" + callIDHash
	}
	return p
}

func (m fileMemory) clearShellWitness(ctx context.Context, client Client, session, callIDHash string) {
	if ctx.Err() == nil && !deadlineExpired(m.monoClock(), lockDeadlineFromCtx(ctx)) {
		_ = removeSessionFile(m.shellWitnessPath(client, session, callIDHash))
	}
}

func (m fileMemory) saveShellWitness(ctx context.Context, w shellWitness) {
	if ctx.Err() != nil {
		return
	}
	raw, _ := json.Marshal(w) // only strings, integers and []string
	if len(raw) > maxWitnessBytes {
		w.HeadOID, w.BeforePaths = "", nil
		raw, _ = json.Marshal(w)
	}
	mono, deadline := m.monoClock(), lockDeadlineFromCtx(ctx)
	if len(raw) > maxShellReceiptBytes || m.directoryDeadline(mono, deadline) != nil {
		return
	}
	tmp, err := prepareSessionFileDeadline(m.dir, string(raw), m.restrict, mono, deadline)
	if err != nil {
		return
	}
	p := m.shellWitnessPath(w.Client, w.SessionID, w.CallIDHash)
	if publishSessionFile(tmp, p, deadline, false, mono, m.pause) != nil {
		_ = removeSessionFile(tmp)
	}
}

func (m fileMemory) takeShellWitness(ctx context.Context, client Client, session, callIDHash string) (shellWitness, bool) {
	if ctx.Err() != nil {
		return shellWitness{}, false
	}
	mono, deadline := m.monoClock(), lockDeadlineFromCtx(ctx)
	p := m.shellWitnessPath(client, session, callIDHash)
	if callIDHash != "" {
		// Moving the slot makes only one after hook its owner. Sharing errors on
		// Windows are a miss: no retry, and no read of a slot we did not take.
		taken := filepath.Join(m.dir, "shell-taken-"+rand.Text())
		if takeSessionFileDeadline(p, taken, deadline, mono) != nil {
			return shellWitness{}, false
		}
		defer func() { _ = removeSessionFile(taken) }()
		p = taken
	}
	// A no-ID hook reads the shared slot without consuming it. The next before
	// hook clears it; two overlapping commands can both read the latest receipt.
	// Allow the writer's trailing newline; a read filling the bound is invalid.
	raw, err := readRegularBoundedBytesDeadline(p, maxShellReceiptBytes+2, mono, deadline)
	var w shellWitness
	if err != nil || json.Unmarshal(raw, &w) != nil || w.V != shellWitnessVersion {
		return shellWitness{}, false
	}
	return w, true
}

func shellCallIDHash(ev Event) string {
	if ev.CallIDVerified && ev.ToolCallID != "" {
		return digest(ev.ToolCallID)
	}
	return ""
}

func exactExecutionID(attempt *registrationAttempt, generation int) string {
	// The generation file can advance while an optional exact-record write fails.
	// In that case the older Execution ID says nothing about the generation sent.
	if attempt.preSnap.RecordState == sessionproof.FileValid && attempt.preSnap.Record.Generation == generation {
		return attempt.preSnap.Record.ExecutionID
	}
	return ""
}

func (r Runner) clearShellWitness(ctx context.Context, ev Event) {
	if m, ok := r.memory().(shellWitnessMemory); ok {
		m.clearShellWitness(ctx, ev.Client, ev.SessionID, shellCallIDHash(ev))
	}
}

func (r Runner) recordShellWitness(ctx context.Context, ev Event, repo gitinfo.Repo, scopeKey, execID string, gen int, status map[string]string) {
	m, ok := r.memory().(shellWitnessMemory)
	if !ok || gen <= 0 || execID == "" || ctx.Err() != nil {
		return
	}
	w := shellWitness{
		V:           shellWitnessVersion,
		Client:      ev.Client,
		SessionID:   ev.SessionID,
		Worktree:    repo.Worktree,
		WorktreeID:  repo.WorktreeID,
		ExecutionID: execID,
		Generation:  gen,
		ScopeKey:    scopeKey,
		CallIDHash:  shellCallIDHash(ev),
	}
	if repo.HeadOID != "" && len(status) <= maxWitnessBeforePaths {
		w.HeadOID = repo.HeadOID
		w.BeforePaths = make([]string, 0, len(status))
		for raw := range status {
			w.BeforePaths = append(w.BeforePaths, raw)
		}
		sort.Strings(w.BeforePaths)
	}
	m.saveShellWitness(ctx, w)
}

func (r Runner) takeShellWitness(ctx context.Context, ev Event) (shellWitness, bool) {
	if m, ok := r.memory().(shellWitnessMemory); ok {
		return m.takeShellWitness(ctx, ev.Client, ev.SessionID, shellCallIDHash(ev))
	}
	return shellWitness{}, false
}

func (r Runner) diffIndexCached(ctx context.Context, root, treeish string) ([]string, error) {
	if r.DiffIndexCached != nil {
		return r.DiffIndexCached(ctx, root, treeish)
	}
	return gitinfo.DiffIndexCached(ctx, root, treeish)
}

func isStagedOnlyCode(code string) bool {
	if len(code) != 2 || code[1] != ' ' {
		return false
	}
	switch code[0] {
	case 'M', 'A', 'D', 'R', 'C':
		return true
	default:
		return false
	}
}

// verifyStagedAfter checks whether newly-appearing staged-only paths in an after snapshot
// changed in the index relative to a matching receipt's HeadOID (ADR 054). Missing evidence,
// unchanged HEAD, an error or byte-cap overflow gives the usual D12 fallback.
func (r Runner) verifyStagedAfter(ctx context.Context, repo gitinfo.Repo, status map[string]string, witness shellWitness) stagedCheck {
	if witness.HeadOID == "" || repo.HeadOID == "" || witness.HeadOID == repo.HeadOID {
		return stagedCheck{}
	}
	beforeSet := make(map[string]bool, len(witness.BeforePaths)*2)
	for _, raw := range witness.BeforePaths {
		beforeSet[raw] = true
		beforeSet[path.Clean(raw)] = true
	}
	candidates := map[string]bool{}
	for raw, code := range status {
		if !isStagedOnlyCode(code) {
			continue
		}
		clean, err := claimpath.Clean(raw, false)
		if err != nil || beforeSet[raw] || beforeSet[clean] {
			continue
		}
		candidates[clean] = true
	}
	if len(candidates) == 0 {
		return stagedCheck{}
	}
	diffPaths, err := r.diffIndexCached(ctx, repo.Worktree, witness.HeadOID)
	if err != nil {
		return stagedCheck{}
	}
	seen := map[string]bool{}
	var changed []string
	used := 0
	for _, raw := range diffPaths {
		clean, err := claimpath.Clean(raw, false)
		if err != nil || !candidates[clean] || seen[clean] {
			continue
		}
		used += budget.Encoded(clean) + len(`"",`)
		if used > maxStagedChangedBytes {
			return stagedCheck{}
		}
		seen[clean] = true
		changed = append(changed, clean)
	}
	sort.Strings(changed)
	return stagedCheck{verified: true, changed: changed}
}

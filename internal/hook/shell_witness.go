package hook

import (
	"context"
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
	// maxWitnessBeforePaths and maxWitnessBytes bound the local pre-shell witness file. When a
	// checkout's before status exceeds either cap, no witness is written so after degrades safely
	// to staged_verified=false instead of trusting a truncated before set (ADR 054).
	maxWitnessBeforePaths = 1000
	maxWitnessBytes       = 32 << 10
	// maxStagedChangedBytes bounds staged_changed on the wire so status + staged_changed stays
	// well under the hub's default 64 KiB MaxRequestBytes limit (ADR 054).
	maxStagedChangedBytes = 12 << 10
)

type shellWitness struct {
	V           int      `json:"v"`
	HeadOID     string   `json:"head_oid"`
	Worktree    string   `json:"worktree"`
	ExecutionID string   `json:"execution_id"`
	Generation  int      `json:"generation"`
	ScopeKey    string   `json:"scope_key"`
	ToolCallID  string   `json:"tool_call_id,omitempty"`
	BeforePaths []string `json:"before_paths,omitempty"`
}

type stagedCheck struct {
	verified bool
	changed  []string
}

type shellWitnessMemory interface {
	clearShellWitness(ctx context.Context, client, session string)
	saveShellWitness(ctx context.Context, client, session string, w shellWitness)
	takeShellWitness(ctx context.Context, client, session string) (shellWitness, bool)
}

func (m fileMemory) shellWitnessPath(client, session string) string {
	return filepath.Join(m.dir, "shell-"+filepath.Base(m.name(client, session)))
}

func (m fileMemory) clearShellWitness(ctx context.Context, client, session string) {
	p := m.shellWitnessPath(client, session)
	if _, err := lstatSessionFile(p); sessionPathAbsent(p, err) {
		return
	}
	unlock, err := m.lockAcquire(m.acquireOnlyWithCaller(lockDeadlineFromCtx(ctx)))
	if err != nil {
		return
	}
	defer unlock()
	_ = removeSessionFile(p)
}

func (m fileMemory) saveShellWitness(ctx context.Context, client, session string, w shellWitness) {
	raw, _ := json.Marshal(w) // ints, strings and []string always encode
	if len(raw) > maxWitnessBytes {
		return
	}
	deadline := lockDeadlineFromCtx(ctx)
	unlock, err := m.lockAcquire(m.acquireOnlyWithCaller(deadline))
	if err != nil {
		return
	}
	defer unlock()
	_ = m.replaceDeadline(m.shellWitnessPath(client, session), string(raw), deadline)
}

func (m fileMemory) takeShellWitness(ctx context.Context, client, session string) (shellWitness, bool) {
	p := m.shellWitnessPath(client, session)
	if _, err := lstatSessionFile(p); sessionPathAbsent(p, err) {
		return shellWitness{}, false
	}
	unlock, err := m.lockAcquire(m.acquireOnlyWithCaller(lockDeadlineFromCtx(ctx)))
	if err != nil {
		return shellWitness{}, false
	}
	defer unlock()
	raw, err := readSessionTextFile(p)
	_ = removeSessionFile(p)
	var w shellWitness
	if err != nil || json.Unmarshal(raw, &w) != nil || w.V != 1 {
		return shellWitness{}, false
	}
	return w, true
}

func verifiedToolCallID(ev Event) string {
	if ev.CallIDVerified {
		return ev.ToolCallID
	}
	return ""
}

func exactExecutionID(attempt *registrationAttempt) string {
	if attempt.preSnap.RecordState == sessionproof.FileValid {
		return attempt.preSnap.Record.ExecutionID
	}
	return ""
}

func (r Runner) clearShellWitness(ctx context.Context, ev Event) {
	if m, ok := r.memory().(shellWitnessMemory); ok {
		m.clearShellWitness(ctx, string(ev.Client), ev.SessionID)
	}
}

func (r Runner) recordShellWitness(ctx context.Context, ev Event, repo gitinfo.Repo, scopeKey, execID string, gen int, status map[string]string) {
	m, ok := r.memory().(shellWitnessMemory)
	if !ok || repo.HeadOID == "" || gen <= 0 || len(status) > maxWitnessBeforePaths {
		return
	}
	beforePaths := make([]string, 0, len(status))
	for raw := range status {
		beforePaths = append(beforePaths, raw)
	}
	sort.Strings(beforePaths)
	m.saveShellWitness(ctx, string(ev.Client), ev.SessionID, shellWitness{
		V:           1,
		HeadOID:     repo.HeadOID,
		Worktree:    repo.Worktree,
		ExecutionID: execID,
		Generation:  gen,
		ScopeKey:    scopeKey,
		ToolCallID:  verifiedToolCallID(ev),
		BeforePaths: beforePaths,
	})
}

func (r Runner) takeShellWitness(ctx context.Context, ev Event) (shellWitness, bool) {
	if m, ok := r.memory().(shellWitnessMemory); ok {
		return m.takeShellWitness(ctx, string(ev.Client), ev.SessionID)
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
// changed in the index relative to before.HeadOID (ADR 054). Any witness mismatch, unchanged
// HEAD, error, or byte-cap overflow returns stagedCheck{} (conservative D12 fallback).
func (r Runner) verifyStagedAfter(ctx context.Context, ev Event, repo gitinfo.Repo, scopeKey, execID string, gen int, status map[string]string, witness shellWitness, hasWitness bool) stagedCheck {
	if !hasWitness || witness.HeadOID == "" || repo.HeadOID == "" || witness.HeadOID == repo.HeadOID {
		return stagedCheck{}
	}
	if witness.Worktree != repo.Worktree || witness.ScopeKey != scopeKey || gen <= 0 || witness.Generation != gen {
		return stagedCheck{}
	}
	if execID != "" && witness.ExecutionID != "" && witness.ExecutionID != execID {
		return stagedCheck{}
	}
	callID := verifiedToolCallID(ev)
	if (witness.ToolCallID != "" || callID != "") && witness.ToolCallID != callID {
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

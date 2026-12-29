package hook

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
)

func TestShellReceiptSlotsDoNotNeedTheSessionsLock(t *testing.T) {
	m := newFileMemory(t)
	r := Runner{Memory: m}
	ctx := t.Context()
	unlock, err := m.lockAcquire(m.acquireOnlyWithCaller(time.Time{}))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(unlock)
	repo := gitinfo.Repo{Worktree: "/repo", WorktreeID: "tree", HeadOID: "head"}
	first := Event{Client: ClientClaude, SessionID: "session", ToolCallID: "../first", CallIDVerified: true}
	second := first
	second.ToolCallID = strings.Repeat("x", maxShellReceiptBytes+1)
	unknown := first
	unknown.CallIDVerified = false

	r.recordShellWitness(ctx, first, repo, "", "execution", 1, map[string]string{"first.txt": " M"})
	r.recordShellWitness(ctx, second, repo, "", "execution", 1, map[string]string{"second.txt": " M"})
	if _, ok := r.takeShellWitness(ctx, unknown); ok {
		t.Fatal("an unverified after hook found a receipt with a verified ID")
	}
	if p := m.shellWitnessPath(first.Client, first.SessionID, shellCallIDHash(first)); filepath.Dir(p) != m.dir || strings.Contains(p, first.ToolCallID) {
		t.Fatalf("receipt path included the call ID: %q", p)
	}
	for _, call := range []struct {
		ev   Event
		path string
	}{{second, "second.txt"}, {first, "first.txt"}} {
		w, ok := r.takeShellWitness(ctx, call.ev)
		if !ok || !w.fits(call.ev, repo, "execution", 1) || len(w.BeforePaths) != 1 || w.BeforePaths[0] != call.path {
			t.Fatalf("take receipt for %s = %+v, %v", call.path, w, ok)
		}
		if _, ok := r.takeShellWitness(ctx, call.ev); ok {
			t.Fatalf("receipt for %s was readable twice", call.path)
		}
	}

	r.recordShellWitness(ctx, unknown, repo, "", "execution", 1, map[string]string{"older.txt": " M"})
	r.clearShellWitness(ctx, unknown)
	if _, ok := r.takeShellWitness(ctx, unknown); ok {
		t.Fatal("new before hook left the previous session receipt")
	}
	r.recordShellWitness(ctx, unknown, repo, "", "execution", 1, map[string]string{"later.txt": " M"})
	if _, ok := r.takeShellWitness(ctx, first); ok {
		t.Fatal("an after hook with a verified ID found the unaddressed receipt")
	}
	for _, rawID := range []string{"ignored-old-id", "ignored-new-id"} {
		unknown.ToolCallID = rawID
		w, ok := r.takeShellWitness(ctx, unknown)
		if !ok || !w.fits(unknown, repo, "", 1) || len(w.BeforePaths) != 1 || w.BeforePaths[0] != "later.txt" {
			t.Fatalf("unaddressed take = %+v, %v", w, ok)
		}
	}
}

func TestShellReceiptIdentity(t *testing.T) {
	ev := Event{Client: ClientClaude, SessionID: "session", ToolCallID: "call", CallIDVerified: true}
	repo := gitinfo.Repo{Worktree: "/repo", WorktreeID: "tree"}
	w := shellWitness{
		Client: ev.Client, SessionID: ev.SessionID, CallIDHash: shellCallIDHash(ev), Worktree: repo.Worktree,
		WorktreeID: repo.WorktreeID, ExecutionID: "execution", Generation: 1,
	}
	for _, tc := range []struct {
		name   string
		change func(*shellWitness)
	}{
		{"client", func(w *shellWitness) { w.Client = ClientCodex }},
		{"session", func(w *shellWitness) { w.SessionID = "other" }},
		{"call", func(w *shellWitness) { w.CallIDHash = digest("other") }},
		{"no call", func(w *shellWitness) { w.CallIDHash = "" }},
		{"different path without an ID", func(w *shellWitness) { w.Worktree, w.WorktreeID = "/other", "" }},
		{"worktree replaced", func(w *shellWitness) { w.WorktreeID = "other" }},
		{"generation", func(w *shellWitness) { w.Generation++ }},
		{"execution", func(w *shellWitness) { w.ExecutionID = "other" }},
	} {
		t.Run(tc.name, func(t *testing.T) {
			different := w
			tc.change(&different)
			if different.fits(ev, repo, "execution", 1) {
				t.Fatalf("mismatched receipt fit: %+v", different)
			}
		})
	}
	if w.fits(ev, repo, "execution", 0) {
		t.Fatal("receipt fit a registration without a generation")
	}
	call := shellCall{witness: w, hasWitness: true}
	if phase, staged := (Runner{}).shellEvidence(t.Context(), ev, repo, "dirty:lib", "execution", 1, nil, call); phase != "before" || staged.verified {
		t.Fatalf("scope mismatch did not send a baseline without staged evidence: %q, %+v", phase, staged)
	}
	w.ExecutionID = ""
	if w.fits(ev, repo, "", 1) {
		t.Fatal("receipt without an Execution ID fit a generation-only registration")
	}
}

func TestShellReceiptWorktreeMatching(t *testing.T) {
	ev := Event{Client: ClientClaude, SessionID: "session"}
	for _, tc := range []struct {
		name             string
		before, beforeID string
		after, afterID   string
		want             bool
	}{
		{"path alias with a matching ID", "/repo", "tree", "/alias", "tree", true},
		{"same path with a different ID", "/repo", "tree", "/repo", "new", false},
		{"missing before ID", `C:\Repo`, "", "c:/repo/", "tree", true},
		{"missing after ID", `C:\Repo`, "tree", "c:/repo/", "", true},
		{"verbatim prefix changes without IDs", `\\?\C:\Repo`, "", "//?/C:/repo", "", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			w := shellWitness{
				Client: ev.Client, SessionID: ev.SessionID,
				Worktree: tc.before, WorktreeID: tc.beforeID, ExecutionID: "execution", Generation: 1,
			}
			repo := gitinfo.Repo{Worktree: tc.after, WorktreeID: tc.afterID}
			if got := w.fits(ev, repo, "execution", 1); got != tc.want {
				t.Fatalf("receipt worktree match = %v, want %v", got, tc.want)
			}
		})
	}
}

func TestShellReceiptWithoutStagedEvidence(t *testing.T) {
	r := Runner{Memory: newFileMemory(t)}
	ctx := t.Context()
	ev := Event{Client: ClientClaude, SessionID: "session"}
	tooMany := make(map[string]string, maxWitnessBeforePaths+1)
	for i := range maxWitnessBeforePaths + 1 {
		tooMany[fmt.Sprintf("f%d", i)] = " M"
	}
	tooBig := map[string]string{}
	for i := range 400 {
		tooBig[fmt.Sprintf("%s-%04d.txt", strings.Repeat("p", 90), i)] = " M"
	}
	for _, tc := range []struct {
		name   string
		head   string
		status map[string]string
	}{
		{"no HEAD", "", nil},
		{"path count", "head", tooMany},
		{"byte cap", "head", tooBig},
	} {
		t.Run(tc.name, func(t *testing.T) {
			repo := gitinfo.Repo{Worktree: "/repo", HeadOID: tc.head}
			r.recordShellWitness(ctx, ev, repo, "dirty:lib", "execution", 1, tc.status)
			w, ok := r.takeShellWitness(ctx, ev)
			if !ok || !w.fits(ev, repo, "execution", 1) || w.ScopeKey != "dirty:lib" || w.HeadOID != "" || w.BeforePaths != nil {
				t.Fatalf("incomplete staged evidence lost the receipt or was kept: %+v, %v", w, ok)
			}
			r.DiffIndexCached = func(context.Context, string, string) ([]string, error) {
				t.Fatal("ran diff-index without staged evidence")
				return nil, nil
			}
			if got := r.verifyStagedAfter(ctx, gitinfo.Repo{HeadOID: "later"}, map[string]string{"new.txt": "M "}, w); got.verified {
				t.Fatal("verified staged change without staged evidence")
			}
		})
	}
}

func TestShellReceiptFileFailures(t *testing.T) {
	m := newFileMemory(t)
	ctx := t.Context()
	ev := Event{Client: ClientClaude, SessionID: "session", ToolCallID: "call", CallIDVerified: true}
	repo := gitinfo.Repo{Worktree: "/repo", HeadOID: "head"}
	key := shellCallIDHash(ev)
	p := m.shellWitnessPath(ev.Client, ev.SessionID, key)
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}

	t.Run("corrupt and old versions in a current slot are discarded", func(t *testing.T) {
		for _, raw := range []string{"not-json", `{"v":1,"head_oid":"old"}`} {
			if err := os.WriteFile(p, []byte(raw), 0o600); err != nil {
				t.Fatal(err)
			}
			if _, ok := m.takeShellWitness(ctx, ev.Client, ev.SessionID, key); ok {
				t.Fatalf("invalid receipt returned ok: %q", raw)
			}
			if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("invalid addressed receipt was not discarded: %v", err)
			}
		}
	})

	t.Run("a cancelled context leaves the existing receipt and writes nothing", func(t *testing.T) {
		r := Runner{Memory: m}
		r.recordShellWitness(ctx, ev, repo, "", "execution", 1, nil)
		cancelled, cancel := context.WithCancel(ctx)
		cancel()
		r.clearShellWitness(cancelled, ev)
		if _, ok := r.takeShellWitness(cancelled, ev); ok {
			t.Fatal("cancelled take found a receipt")
		}
		m.saveShellWitness(cancelled, shellWitness{V: shellWitnessVersion, Client: ev.Client, SessionID: ev.SessionID})
		if _, ok := r.takeShellWitness(ctx, ev); !ok {
			t.Fatal("cancelled hooks removed the addressed receipt")
		}
		if _, ok := m.takeShellWitness(ctx, ev.Client, ev.SessionID, ""); ok {
			t.Fatal("cancelled write left an unaddressed receipt")
		}
	})

	t.Run("no successful write after preparation fails", func(t *testing.T) {
		r := Runner{Memory: m}
		r.recordShellWitness(ctx, ev, repo, "", "execution", 1, nil)
		r.clearShellWitness(ctx, ev)
		restricted := m.restrict
		m.restrict = func(path string) error {
			if path != m.dir {
				return os.ErrPermission
			}
			return restricted(path)
		}
		r.Memory = m
		r.recordShellWitness(ctx, ev, repo, "", "execution", 1, nil)
		if _, ok := r.takeShellWitness(ctx, ev); ok {
			t.Fatal("failed preparation left a receipt")
		}
		if leftovers, err := filepath.Glob(filepath.Join(m.dir, ".tmp-*")); err != nil || len(leftovers) != 0 {
			t.Fatalf("failed preparation leaked temporary files: %v, %v", leftovers, err)
		}
		m.restrict = restricted
	})

	t.Run("a session directory that cannot be created leaves no receipt", func(t *testing.T) {
		missing := m
		missing.dir = filepath.Join(m.dir, "not-a-directory")
		if err := os.WriteFile(missing.dir, nil, 0o600); err != nil {
			t.Fatal(err)
		}
		r := Runner{Memory: missing}
		r.recordShellWitness(ctx, ev, repo, "", "execution", 1, nil)
		if _, ok := r.takeShellWitness(ctx, ev); ok {
			t.Fatal("a receipt was found without a sessions directory")
		}
	})

	t.Run("oversized identity leaves no receipt", func(t *testing.T) {
		r := Runner{Memory: m}
		oversized := repo
		oversized.Worktree = strings.Repeat("x", maxShellReceiptBytes+1)
		r.recordShellWitness(ctx, ev, oversized, "", "execution", 1, nil)
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("oversized identity left a receipt: %v", err)
		}
	})

	t.Run("memory without receipt support is safe", func(t *testing.T) {
		r := Runner{Memory: plainMemory{}}
		r.clearShellWitness(ctx, ev)
		r.recordShellWitness(ctx, ev, repo, "", "execution", 1, nil)
		if _, ok := r.takeShellWitness(ctx, ev); ok {
			t.Fatal("memory without receipt support found a receipt")
		}
	})
}

func TestSessionSweepRemovesAbandonedShellReceipts(t *testing.T) {
	m := newFileMemory(t)
	ctx := t.Context()
	now := time.Now()
	m.now = func() time.Time { return now }
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}
	r := Runner{Memory: m}
	repo := gitinfo.Repo{Worktree: "/repo", HeadOID: "head"}
	ev := Event{Client: ClientClaude, SessionID: "session"}
	oldFormat := filepath.Join(m.dir, "shell-"+filepath.Base(m.name(string(ev.Client), ev.SessionID)))
	if err := os.WriteFile(oldFormat, []byte(`{"v":1,"head_oid":"old"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := r.takeShellWitness(ctx, ev); ok {
		t.Fatal("current hook treated the old witness as a receipt")
	}
	r.recordShellWitness(ctx, ev, repo, "", "execution", 1, nil)
	if w, ok := r.takeShellWitness(ctx, ev); !ok || w.HeadOID != "head" {
		t.Fatalf("current hook read the old slot: %+v, %v", w, ok)
	}
	if raw, err := os.ReadFile(oldFormat); err != nil || string(raw) != `{"v":1,"head_oid":"old"}` {
		t.Fatalf("new receipt overwrote the old slot: %q, %v", raw, err)
	}
	abandoned := ev
	abandoned.CallIDVerified, abandoned.ToolCallID = true, "cancelled-call"
	r.recordShellWitness(ctx, abandoned, repo, "", "execution", 1, nil)
	taken := filepath.Join(m.dir, "shell-taken-crashed-hook")
	if err := os.WriteFile(taken, []byte(`{"v":2}`), 0o600); err != nil {
		t.Fatal(err)
	}
	expired := []string{oldFormat, taken, m.shellWitnessPath(abandoned.Client, abandoned.SessionID, shellCallIDHash(abandoned))}
	for _, p := range expired {
		old := now.Add(-memoryAge - time.Hour)
		if err := os.Chtimes(p, old, old); err != nil {
			t.Fatal(err)
		}
	}
	if err := m.prune(); err != nil {
		t.Fatal(err)
	}
	for _, p := range expired {
		if _, err := os.Stat(p); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("sweep kept an abandoned shell file %s: %v", p, err)
		}
	}
	if _, ok := r.takeShellWitness(ctx, ev); !ok {
		t.Fatal("sweep removed a fresh receipt")
	}
}

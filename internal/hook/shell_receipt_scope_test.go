package hook

import (
	"context"
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestShellReceiptPinsScopeAcrossBreakerChanges(t *testing.T) {
	t.Run("full despite a trip", func(t *testing.T) {
		f := newScopeFixture(t)
		f.warm()
		runReceiptSnapshot(t, f, nil)
		f.reduced(time.Minute)
		f.ev.Kind = KindPostTool
		runReceiptSnapshot(t, f, map[string]string{"edited": "??"})

		wantCalls := []string{"status full", "one-call", "status full", "one-call"}
		if calls := f.hub.calls(); !slices.Equal(calls, wantCalls) {
			t.Fatalf("calls %v, want %v", calls, wantCalls)
		}
		if req := f.hub.oneCall[1]; req.Kind != "after" || req.Status["edited"] != "??" {
			t.Fatalf("full after request: %+v", req)
		}
		if b, _ := f.breaker(); b.Scope != scopeFull {
			t.Fatalf("the successful full status did not reset the breaker: %+v", b)
		}
	})
	t.Run("reduced despite recovery", func(t *testing.T) {
		f := newScopeFixture(t)
		f.warm()
		f.reduced(time.Minute)
		runReceiptSnapshot(t, f, nil)
		setFullScope(f.m, f.repo, f.now(), "")
		f.ev.Kind = KindPostTool
		runReceiptSnapshot(t, f, map[string]string{"edited": "??"})

		wantCalls := []string{"status reduced", "scoped one-call", "status reduced", "scoped one-call"}
		if calls := f.hub.calls(); !slices.Equal(calls, wantCalls) {
			t.Fatalf("calls %v, want %v", calls, wantCalls)
		}
		if req := f.hub.scopedOneCall[1]; req.Kind != "after" || req.Status["edited"] != "??" || !slices.Equal(req.Scope.Submodules, []string{"lib"}) {
			t.Fatalf("reduced after request: %+v", req)
		}
		if b, _ := f.breaker(); b.Scope != scopeFull {
			t.Fatalf("the pinned status changed the recovered breaker: %+v", b)
		}
	})
}

func TestPinnedFullTimeoutKeepsTheActiveCooldown(t *testing.T) {
	f := newScopeFixture(t)
	f.warm()
	runReceiptSnapshot(t, f, nil)
	f.reduced(time.Minute)
	before, ok := f.breaker()
	if !ok {
		t.Fatal("expected a tripped breaker")
	}
	// The receipt pins the status after the trip, while the cooldown is still active.
	f.at(f.now().Add(time.Second))
	f.ev.Kind = KindPostTool
	f.r.shellFinished = make(chan struct{})
	out, state := f.run(f.slowGit(tripBudget), tripBudget)
	waitFor(t, f.r.shellFinished, "the reconcile worker to finish")
	if stage, err := state.snapshot(); !isAllow(out) || stage != "shell status" || failureText(err) != shellOverBudget {
		t.Fatalf("output %+v, stage %q, err %v", out, stage, err)
	}
	if calls, want := f.hub.calls(), []string{"status full", "one-call", "status full"}; !slices.Equal(calls, want) {
		t.Fatalf("calls %v, want %v", calls, want)
	}
	if after, _ := f.breaker(); after != before {
		t.Fatalf("pinned full timeout changed the cooldown from %+v to %+v", before, after)
	}
}

func TestReducedReceiptWithDifferentOrUnknownSubmodules(t *testing.T) {
	for _, tc := range []struct {
		name       string
		change     func(*scopeFixture)
		afterCalls []string
		noSnapshot bool
	}{
		{
			name: "changed submodule set",
			change: func(f *scopeFixture) {
				f.r.Gitlinks = func(context.Context, string) ([]string, error) { return []string{"lib", "new"}, nil }
			},
			afterCalls: []string{"status reduced", "scoped one-call"},
		},
		{
			name: "last submodule removed",
			change: func(f *scopeFixture) {
				f.r.Gitlinks = func(context.Context, string) ([]string, error) { return nil, nil }
			},
			afterCalls: []string{"status full", "one-call"},
		},
		{
			name: "no index evidence",
			change: func(f *scopeFixture) {
				f.r.IndexID = func(string) (gitinfo.IndexID, error) { return gitinfo.IndexID{}, errors.New("unreadable index") }
			},
			afterCalls: []string{"status full", "one-call"},
		},
		{
			name: "no submodule evidence",
			change: func(f *scopeFixture) {
				f.r.Gitlinks = func(context.Context, string) ([]string, error) {
					return nil, errors.New("incomplete submodule listing")
				}
			},
			noSnapshot: true,
		},
		{
			name: "index changed during the reduced scan",
			change: func(f *scopeFixture) {
				var reads int64
				f.r.IndexID = func(string) (gitinfo.IndexID, error) {
					reads++
					return gitinfo.IndexID{File: "1:2", Size: 4, Modified: reads}, nil
				}
			},
			afterCalls: []string{"status reduced"},
			noSnapshot: true,
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			f.reduced(time.Minute)
			runReceiptSnapshot(t, f, nil)
			tc.change(f)
			f.ev.Kind = KindPostTool
			out, state := f.run(f.quickGit(map[string]string{"observed": "??"}), time.Hour)
			stage, err := state.snapshot()
			if !isAllow(out) {
				t.Fatalf("output %+v, stage %q, err %v", out, stage, err)
			}

			wantCalls := append([]string{"status reduced", "scoped one-call"}, tc.afterCalls...)
			if calls := f.hub.calls(); !slices.Equal(calls, wantCalls) {
				t.Fatalf("calls %v, want %v", calls, wantCalls)
			}
			if tc.noSnapshot {
				if stage != "shell scope" || err != hookFailure(shellScopeUnknown) {
					t.Fatalf("failed scan: stage %q, err %v", stage, err)
				}
				return
			}
			if err != nil {
				t.Fatalf("valid baseline: stage %q, err %v", stage, err)
			}
			if len(f.hub.oneCall) > 0 {
				if req := f.hub.oneCall[0]; req.Kind != "before" || req.Status["observed"] != "??" || req.StagedVerified || len(req.StagedChanged) != 0 {
					t.Fatalf("full baseline: %+v", req)
				}
			} else {
				req := f.hub.scopedOneCall[1]
				if req.Kind != "before" || req.Status["observed"] != "??" || req.StagedVerified || len(req.StagedChanged) != 0 || !slices.Equal(req.Scope.Submodules, []string{"lib", "new"}) {
					t.Fatalf("reduced baseline: %+v", req)
				}
			}
		})
	}
}

func TestFailedShellReceiptWriteLeavesAfterAsBaselineOnly(t *testing.T) {
	f := newScopeFixture(t)
	slot := f.m.shellWitnessPath(f.ev.Client, f.ev.SessionID, "")
	if err := os.Mkdir(slot, 0700); err != nil {
		t.Fatal(err)
	}
	// Clearing the slot cannot remove a non-empty directory, and renaming a file onto it fails.
	if err := os.WriteFile(filepath.Join(slot, "obstruction"), nil, 0600); err != nil {
		t.Fatal(err)
	}
	runReceiptSnapshot(t, f, nil)
	if temps, err := filepath.Glob(filepath.Join(f.m.dir, ".tmp-*")); err != nil || len(temps) != 0 {
		t.Fatalf("failed receipt publication left temporary files %v: %v", temps, err)
	}
	f.ev.Kind = KindPostTool
	runReceiptSnapshot(t, f, map[string]string{"observed": "??"})
	wantCalls := []string{"status full", "one-call", "status full", "one-call"}
	if calls := f.hub.calls(); !slices.Equal(calls, wantCalls) {
		t.Fatalf("calls %v, want %v", calls, wantCalls)
	}
	if req := f.hub.oneCall[1]; req.Kind != "before" || req.Status["observed"] != "??" || req.StagedVerified || len(req.StagedChanged) != 0 {
		t.Fatalf("full baseline: %+v", req)
	}
}

func TestReducedAfterFailsOpenWhenReceiptRegistrationFails(t *testing.T) {
	for _, tt := range []struct {
		name     string
		verified bool
	}{
		{name: "verified receipt is consumed", verified: true},
		{name: "shared receipt remains readable"},
	} {
		t.Run(tt.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.warm()
			f.reduced(time.Minute)
			f.ev.Kind = KindPostTool
			f.ev.ToolCallID, f.ev.CallIDVerified = "call", tt.verified
			// A before hook can save its receipt even if the generation write fails.
			if err := f.r.recordShellWitness(t.Context(), f.ev, f.repo, "dirty:lib", "ex", 2, nil); err != nil {
				t.Fatal(err)
			}
			slot := f.m.shellWitnessPath(f.ev.Client, f.ev.SessionID, shellCallIDHash(f.ev))
			if _, err := os.Stat(slot); err != nil {
				t.Fatalf("seed receipt: %v", err)
			}
			registrationErr := errors.New("connection refused")
			f.hub.registerErrs = []error{registrationErr}

			out, state := f.run(f.quickGit(map[string]string{"edited": "??"}), time.Hour)
			if stage, err := state.snapshot(); out.Exit != 0 || !isAllow(out) || stage != "shell session" || !errors.Is(err, registrationErr) {
				t.Fatalf("output %+v, stage %q, err %v", out, stage, err)
			}
			if calls, want := f.hub.calls(), []string{"status reduced", "register"}; !slices.Equal(calls, want) {
				t.Fatalf("calls %v, want %v", calls, want)
			}
			if req := f.hub.registers[0]; req.Generation != 0 || req.SessionID != f.ev.SessionID {
				t.Fatalf("registration did not use the unproved session: %+v", req)
			}
			if _, ok, _ := f.r.takeShellWitness(t.Context(), f.ev); ok == tt.verified {
				t.Fatalf("receipt readable after registration failed = %v, want %v", ok, !tt.verified)
			}
		})
	}
}

type namedShellCheckoutHub struct {
	*scopeHub
	worktree string
}

func (h *namedShellCheckoutHub) ReconcileSession(ctx context.Context, req hubclient.ShellSessionRequest) (hubclient.ShellResponse, error) {
	out, err := h.scopeHub.ReconcileSession(ctx, req)
	out.Session.Worktree = h.worktree
	return out, err
}

func TestShellReceiptRespectsWorktreeInHubAnswer(t *testing.T) {
	for _, tc := range []struct {
		name, worktreeID, wantKind string
		observedPath, hubPath      string
		foreign                    bool
	}{
		{name: "matching checkout without an ID", wantKind: "after"},
		{name: "foreign checkout without an ID", foreign: true, wantKind: "before"},
		{name: "unknown checkout may be an alias by ID", foreign: true, worktreeID: "1:2", wantKind: "after"},
		{name: "Windows casing and separators", observedPath: `C:\Repo`, hubPath: "c:/repo/", wantKind: "after"},
		{name: "Windows verbatim prefix stays distinct", observedPath: `\\?\C:\Repo`, hubPath: "//?/C:/Repo", wantKind: "before"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.repo.WorktreeID = tc.worktreeID
			if tc.observedPath != "" {
				f.repo.Worktree = tc.observedPath
			}
			h := &namedShellCheckoutHub{scopeHub: f.hub, worktree: f.repo.Worktree}
			if tc.foreign {
				h.worktree = t.TempDir()
			}
			if tc.hubPath != "" {
				h.worktree = tc.hubPath
			}
			f.r.Hub = h
			runReceiptSnapshot(t, f, nil)
			f.ev.Kind = KindPostTool
			runReceiptSnapshot(t, f, map[string]string{"observed": "??"})
			if len(h.oneCall) != 2 || h.oneCall[1].Kind != tc.wantKind {
				t.Fatalf("requests %+v, want post hook to use kind %q", h.oneCall, tc.wantKind)
			}
		})
	}
}

func TestOverlappingShellHooksUseTheirReceiptSlots(t *testing.T) {
	for _, tc := range []struct {
		name, replayKind string
		verified         bool
	}{
		{name: "verified calls each get one comparison", verified: true, replayKind: "before"},
		{name: "unverified calls share the reusable session slot", replayKind: "after"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newScopeFixture(t)
			f.ev.CallIDVerified = tc.verified
			for i, call := range []struct {
				event        Kind
				id, wantKind string
			}{
				{KindPreTool, "a", "before"},
				{KindPreTool, "b", "before"},
				{KindPostTool, "a", "after"},
				{KindPostTool, "b", "after"},
				{KindPostTool, "a", tc.replayKind},
				{KindPostTool, "a", tc.replayKind},
			} {
				f.ev.Kind, f.ev.ToolCallID = call.event, call.id
				runReceiptSnapshot(t, f, nil)
				if len(f.hub.oneCall) != i+1 || f.hub.oneCall[i].Kind != call.wantKind {
					t.Fatalf("%s %s: requests %+v, latest kind should be %q", call.event, call.id, f.hub.oneCall, call.wantKind)
				}
			}
		})
	}
}

func TestPostToolUseFailureUsesShellReceipt(t *testing.T) {
	f := newScopeFixture(t)
	f.ev.ToolCallID, f.ev.CallIDVerified = "failed-call", true
	runReceiptSnapshot(t, f, nil)
	f.ev.Kind = KindPostToolFailure
	f.hub.message = "A failed command changed a path."
	out, state := f.run(f.quickGit(map[string]string{"partial": "??"}), time.Hour)
	if stage, err := state.snapshot(); out.Exit != 0 || err != nil {
		t.Fatalf("output %+v, stage %q, err %v", out, stage, err)
	}
	var response hookOut
	if err := json.Unmarshal(out.Stdout, &response); err != nil {
		t.Fatal(err)
	}
	if reply := response.HookSpecificOutput; reply.HookEventName != "PostToolUseFailure" || reply.PermissionDecision != "" || reply.AdditionalContext != f.hub.message {
		t.Fatalf("failure hook output: %+v", reply)
	}
	if len(f.hub.oneCall) != 2 || f.hub.oneCall[1].Kind != "after" || f.hub.oneCall[1].Status["partial"] != "??" {
		t.Fatalf("failure hook requests: %+v", f.hub.oneCall)
	}
}

func runReceiptSnapshot(t *testing.T, f *scopeFixture, status map[string]string) {
	t.Helper()
	if status == nil {
		status = map[string]string{}
	}
	out, state := f.run(f.quickGit(status), time.Hour)
	if stage, err := state.snapshot(); !isAllow(out) || err != nil {
		t.Fatalf("%s: output %+v, stage %q, err %v", f.ev.Kind, out, stage, err)
	}
}

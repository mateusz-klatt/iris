package wake

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"path/filepath"
	"slices"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
	"github.com/mateusz-klatt/iris/internal/store"
)

func TestCodexDirectSuccessorSharesWakeGuardAcrossShimsAndRestart(t *testing.T) {
	f := newIntegrationHub(t)
	const host = "wake-integration-host"
	cwd := t.TempDir()
	reg := hubclient.SessionRequest{Client: "codex", SessionID: commandSession, Host: host, CWD: cwd, Worktree: cwd,
		RemoteURL: "https://example.com/wake-integration.git", RootCommit: "root", Source: "hook", ClientPID: 24, ClientPIDStartMS: 200}
	first, err := f.client.RegisterSession(t.Context(), reg)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := f.readDB.Exec("UPDATE Execution SET state='lost' WHERE id=?", first.ExecutionID); err != nil {
		t.Fatal(err)
	}
	req := hubclient.SucceedRequest{Client: reg.Client, Host: host, SessionID: reg.SessionID, Source: "shim",
		PriorGeneration: first.Generation, PriorExecutionID: first.ExecutionID, ClientPID: int64(reg.ClientPID), ClientPIDStartMS: reg.ClientPIDStartMS}
	// The first result is dropped. A shim must be able to replay it before it publishes local evidence.
	if _, err := f.client.Succeed(t.Context(), req); err != nil {
		t.Fatal(err)
	}
	child, err := f.client.Succeed(t.Context(), req)
	if err != nil || child.Generation != 2 {
		t.Fatalf("lost reply replay: %+v %v", child, err)
	}

	sessions := hook.NewSessions(filepath.Join(t.TempDir(), "hub.token"))
	if err := sessions.Protect(); err != nil {
		t.Fatal(err)
	}
	initial, err := sessions.InspectEvidence("codex", commandSession, time.Time{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	record, err := sessionproof.EncodeRecord(sessionproof.Record{Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim,
		Generation: child.Generation, ExecutionID: child.ExecutionID, PriorGeneration: first.Generation, PriorExecutionID: first.ExecutionID})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(initial.BasePath+".execution", record, 0600); err != nil {
		t.Fatal(err)
	}
	alive := true
	startMS := reg.ClientPIDStartMS
	newShim := func() (*binding.Resolver, binding.WakeTarget) {
		t.Helper()
		r := &binding.Resolver{
			Hub: f.client, Client: "codex", Host: host, CWD: cwd, Evidence: sessions,
			Getenv: func(string) string { return "" }, SuccessionEnabled: func(_ context.Context) bool { return true },
			ParentAlive: func() bool { return alive },
			Ancestor: func() (proc.Ancestor, error) {
				return proc.Ancestor{PID: int(reg.ClientPID), StartMS: startMS, Name: "codex"}, nil
			},
		}
		b, primary, err := r.ResolveCall(t.Context(), "", commandSession, commandSession)
		if err != nil || !primary || b.ExecutionID != child.ExecutionID || b.HookSeen {
			t.Fatalf("shim admission: %+v %t %v", b, primary, err)
		}
		target, ok := r.Primary()
		if !ok || target.Successor.Generation != child.Generation {
			t.Fatalf("successor target: %+v %t", target, ok)
		}
		return r, target
	}
	r1, target := newShim()
	r2, target2 := newShim()
	sender := f.register(t, "successor-sender", "codex", "hook")
	f.send(t, sender, target, "successor-mail")
	cmds, argv, _ := commandSetup(t, commandBinary(t), commandScenario{VersionOut: "codex-cli " + commandVersion + "\n", Out: commandAccept + "\n"})
	engineIdle(cmds)
	newWorker := func(r *binding.Resolver, target binding.WakeTarget) *engine {
		return &engine{target: target, resolver: r, source: f.source, store: newStateStore(sessions, commandSession),
			commands: cmds, clientVersion: func() string { return commandVersion }, now: time.Now}
	}
	w1, w2 := newWorker(r1, target), newWorker(r2, target2)
	var group sync.WaitGroup
	gate := make(chan struct{})
	for _, w := range []*engine{w1, w2} {
		group.Go(func() {
			<-gate
			w.step(t.Context())
		})
	}
	close(gate)
	group.Wait()

	restarted, restartedTarget := newShim()
	worker := newWorker(restarted, restartedTarget)
	if got := worker.step(t.Context()); !got.FileWait {
		t.Fatalf("restarted shim did not wait for the journal guard: %+v", got)
	}
	d := mustSnapshot(t, worker.store).Document
	if len(d.Attempts) != 1 || d.Attempts[0].Answer != "submitted" {
		t.Fatalf("shims did not share one submitted wake: %+v", d)
	}

	raw, err := os.Open(argv)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = raw.Close() }()
	read := json.NewDecoder(raw)
	queued := 0
	for {
		var got commandRecord
		if err := read.Decode(&got); errors.Is(err, io.EOF) {
			break
		} else if err != nil {
			t.Fatal(err)
		}
		if got.Args[0] == "queue" {
			queued++
			want := []string{"queue", "--thread", commandSession, "--message", d.Attempts[0].Message}
			if !slices.Equal(got.Args, want) {
				t.Fatalf("hookless wake argv = %q, want %q", got.Args, want)
			}
		}
	}
	if queued != 1 {
		t.Fatalf("native queue started %d times", queued)
	}

	assertNoStart := func(r *binding.Resolver, target binding.WakeTarget) {
		t.Helper()
		if started, err := r.StartIfPrimary(target, func() error {
			t.Error("unproved successor started a command")
			return nil
		}); started || err != nil {
			t.Fatalf("final check = %v, %v", started, err)
		}
	}
	startMS++
	assertNoStart(r1, target)
	startMS--
	alive = false
	assertNoStart(r1, target)
	alive = true

	f.call(t, "end", store.Request{ExecutionID: child.ExecutionID, Generation: int64(child.Generation)})
	assertNoStart(r1, target)
}

func TestSuccessorEngineWaitsForProofAndRetriesARejectedFinalCheck(t *testing.T) {
	e, r, source, now := newEngineTest(t)
	e.target.Successor.Generation = 2
	r.target = e.target
	source.hookErr = errors.New("proof unavailable")
	if got := e.step(t.Context()); got != engineDue(*now, 30*time.Second) ||
		e.reason != hubclient.WakeUnknown || mustSnapshot(t, e.store).Present || r.starts != 0 {
		t.Fatalf("missing proof changed the guard or prepared a wake: %+v", got)
	}
	source.hookErr = &hubclient.Error{Code: "lost", Message: "recorded proof no longer matches"}
	if got := e.step(t.Context()); got != engineDue(*now, 30*time.Second) || e.reason != hubclient.WakeWaitingForHook {
		t.Fatalf("definite proof refusal: %+v %q", got, e.reason)
	}
	source.hookErr = nil
	r.admit = func(func() error) (bool, error) { return false, nil }
	c, _, _ := commandSetup(t, commandBinary(t), commandScenario{VersionOut: "codex-cli " + commandVersion + "\n"})
	e.commands = engineIdle(c)
	if got := e.step(t.Context()); got != engineDue(*now, 30*time.Second) || e.reason != hubclient.WakeUnknown || r.starts != 0 {
		t.Fatalf("final refusal did not defer the wake: %+v %q", got, e.reason)
	}
	if doc := mustSnapshot(t, e.store).Document; nativeQuota(doc) != 0 || doc.outstanding() != nil {
		t.Fatalf("a final refusal spent a wake allowance: %+v", doc)
	}
}

func TestWakeReviewHealthyWorkerClearsDiagnostic(t *testing.T) {
	e, _, source, _ := newEngineTest(t)
	source.read.Attention.Identity = hubclient.Identity{Known: true}
	source.readErr = errors.New("hub unavailable")
	e.step(t.Context())
	if e.reason != hubclient.WakeUnknown {
		t.Fatalf("failed check reason: %q", e.reason)
	}
	source.readErr = nil
	e.step(t.Context())
	if e.reason != hubclient.WakeReady {
		t.Fatalf("healthy session reason: %q", e.reason)
	}
}

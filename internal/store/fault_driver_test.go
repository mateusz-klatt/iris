package store

import (
	"context"
	"database/sql"
	"database/sql/driver"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"modernc.org/sqlite"
)

// The wrapper leaves transactions and results with SQLite. Only driver operations
// that can really fail (execution, query and stepping a result) can be interrupted.
// It models disk/driver failures without altering production SQL or schema.
var errStorageFault = errors.New("injected storage failure")

type storageFault struct {
	mu        sync.Mutex
	at, count int
	discover  bool
	trace     []string
	// Hooks run with mu held and must not use the database.
	onBegin, onCommit, onRollback func()
}

func (f *storageFault) step(label string) error {
	f.mu.Lock()
	defer f.mu.Unlock()
	if label == "ROLLBACK" {
		if f.onRollback != nil {
			f.onRollback()
		}
		return nil
	}
	f.count++
	f.trace = append(f.trace, label)
	if label == "BEGIN IMMEDIATE" && f.onBegin != nil {
		f.onBegin()
	}
	if label == "COMMIT" && f.onCommit != nil {
		f.onCommit()
	}
	if f.count == f.at || (f.discover && label == "COMMIT") {
		return errStorageFault
	}
	return nil
}

type faultDriver struct{ fault *storageFault }

func (d faultDriver) Open(name string) (driver.Conn, error) {
	c, err := (&sqlite.Driver{}).Open(name)
	if err != nil {
		return nil, err
	}
	if _, err = c.(driver.ExecerContext).ExecContext(context.Background(), "PRAGMA foreign_keys=ON", nil); err != nil {
		_ = c.Close()
		return nil, err
	}
	return faultConn{Conn: c, fault: d.fault}, nil
}

type faultConn struct {
	driver.Conn
	fault *storageFault
}

func (c faultConn) ExecContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Result, error) {
	if err := c.fault.step(q); err != nil {
		return nil, err
	}
	return c.Conn.(driver.ExecerContext).ExecContext(ctx, q, args)
}
func (c faultConn) QueryContext(ctx context.Context, q string, args []driver.NamedValue) (driver.Rows, error) {
	if err := c.fault.step(q); err != nil {
		return nil, err
	}
	rows, err := c.Conn.(driver.QueryerContext).QueryContext(ctx, q, args)
	if err != nil {
		return nil, err
	}
	return faultRows{Rows: rows, fault: c.fault}, nil
}

type faultRows struct {
	driver.Rows
	fault *storageFault
}

func (r faultRows) Next(values []driver.Value) error {
	if err := r.fault.step("step result"); err != nil {
		return err
	}
	return r.Rows.Next(values)
}

var faultDriverNumber int

func installFaultDriver(t *testing.T, s *Store, file string) *storageFault {
	t.Helper()
	f := &storageFault{}
	name := registerFaultDriver(f)
	s.stopCheckpointer()
	s.stopCheckpoint = nil
	s.checkpointWake = nil
	if s.checkpointDB != nil {
		if err := s.checkpointDB.Close(); err != nil {
			t.Fatal(err)
		}
		s.checkpointDB = nil
	}
	if err := s.db.Close(); err != nil {
		t.Fatal(err)
	}
	if s.readDB != nil {
		if err := s.readDB.Close(); err != nil {
			t.Fatal(err)
		}
	}
	if s.authDB != nil {
		if err := s.authDB.Close(); err != nil {
			t.Fatal(err)
		}
	}
	db, err := sql.Open(name, file)
	if err != nil {
		t.Fatal(err)
	}
	db.SetMaxOpenConns(1)
	readDB, err := openSQLite(name, readOnlyDSN(file), 4, "PRAGMA query_only=ON")
	if err != nil {
		t.Fatal(err)
	}
	authDB, err := openSQLite(name, readOnlyDSN(file), 2, "PRAGMA query_only=ON")
	if err != nil {
		t.Fatal(err)
	}
	f.mu.Lock()
	f.count = 0
	f.trace = nil
	f.mu.Unlock()
	s.db = db
	s.authDB = authDB
	s.readDB = readDB
	s.driverName = name
	return f
}

func TestStorageFailuresRollBackAndRetry(t *testing.T) {
	for _, op := range []string{"sessions", "sessions-supersede", "sessions-outside-supersede", "sessions-end", "sessions-end-replay", "succeed", "succeed-replay", "hook-repair-successor", "session-resume", "session-resume-new-process", "session-adopt-key", "session-lost-place", "session-resume-learns-root", "session-remote-learns-root", "session-checkout-continuity", "session-checkout-rewrite", "session-isolated", "session-clone", "session-clone-live", "heartbeat-recovery", "session-new-slot", "session-learns-root", "touch-cached", "touch-conflict", "claim-conflict", "check-known", "policy", "bind", "bind-wake-successor", "heartbeat", "end", "end-handover", "touch", "claim", "claim-reuse", "claim-cached", "release", "claims", "claims-foreign", "messages", "vote-open", "vote-open-cached", "vote-cast", "vote-cast-cached", "votes", "votes-one", "agent_presence", "message-repo", "contact", "message-cached", "inbox", "ack", "ack-handled", "inbox-receipt", "receipt-sweep", "receipts", "read_body", "agents", "agents-all", "agents-page", "hooks_seen", "events", "events-reset", "status", "validate", "monitor_cursor", "check", "check-alias", "session-alias", "reconcile", "reconcile-release", "reconcile-session", "reconcile-scoped", "reconcile-scoped-compare", "reconcile-full-after-scoped", "reconcile-shared", "ui_overview", "ui_deliveries", "ui_threads", "ui_threads-human", "ui_threads-relevance", "ui_thread", "ui_read", "ui_messages", "ui_messages-existing-human", "ui_messages-cached", "ui_messages-merged-cached", "ui_messages-retired-cached", "ui_revoke", "ui_doctor_get", "ui_doctor_put", "ui_events", "expire", "sweep", "forget", "forget-repository", "history", "thread", "read_message_body", "merge", "merge-dry-run", "unalias", "unalias-dry-run", "touch-files", "touch-files-known", "touch-files-conflict", "touch-files-cached", "release-foreign", "reconcile-foreign", "reconcile-worktree-shell", "claim-files", "claim-files-reuse", "claim-batch", "claim-batch-reuse", "claim-batch-conflict", "claim-batch-cached", "claim-batch-worktree-fold", "sessions-outside", "sessions-outside-known", "merge-outside", "merge-outside-dry-run", "note-retirement", "claim-scope", "touch-worktree", "claim-worktree-fold", "touch-scoped-replay", "touch-files-scoped-replay", "touch-reused-scoped", "touch-files-reused-scoped", "reconcile-checkout-replaced", "monitor-legacy-rewind", "resource", "resource-first", "resource-renewed", "resource-cached", "resource-covered", "resource-conflict", "resource-remove"} {
		t.Run(op, func(t *testing.T) {
			s, clock, file := testStore(t)
			a, ar := session(t, s, 1)
			b, br := session(t, s, 2)
			repo := ar["repository_id"].(string)
			name := br["agent"].(map[string]any)["name"].(string)
			existing := call(t, s, "claim", claimRequest(a, "existing", "held", "exact"))
			mail := a
			mail.Key = "mail"
			mail.To = []string{name}
			mail.Body = "real persisted content"
			sent := call(t, s, "messages", mail)
			inbox := call(t, s, "inbox", b)["deliveries"].([]map[string]any)
			call(t, s, "ui_doctor_put", Request{CheckedAt: "2026-11-06", Clients: []map[string]any{{"status": "ok"}}})
			snap := a
			snap.Kind = "before"
			snap.Status = map[string]string{"file": " M"}
			call(t, s, "reconcile", snap)
			// b waits for a's "held", which a release frees, and for "dir", which a third
			// session still blocks, so a release both wakes a waiter and keeps one waiting.
			call(t, s, "touch", touchRequest(b, "wait-held", "held"))
			c, _ := session(t, s, 3)
			call(t, s, "touch", touchRequest(a, "dir-a", "dir/x"))
			call(t, s, "touch", touchRequest(c, "dir-c", "dir/y"))
			expectError(t, s, "claim", claimRequest(b, "wait-dir", "dir", "prefix"), "conflict")
			if op == "touch-conflict" {
				if err := s.SetRepositoryPolicy(context.Background(), repo, "sensitive", "warn"); err != nil {
					t.Fatal(err)
				}
			}
			route := op
			r := a
			var console Principal
			switch op {
			case "resource", "resource-first", "resource-renewed", "resource-cached", "resource-covered", "resource-conflict", "resource-remove":
				// A name and the record that holds them all are made in the transaction that reserves it.
				route = "claim_resource"
				r = makeResource(a, "resource", "home/heavy")
				if op == "resource-first" {
					break
				}
				reservation := call(t, s, route, r)
				switch op {
				case "resource", "resource-remove":
					call(t, s, "release", Request{ExecutionID: a.ExecutionID, Generation: a.Generation, Fence: number(reservation["fence"])})
					r = reserve(b, "resource", "home/heavy")
					console = consoleTestPrincipal(t, s, newSessionAccount(t, s, "operator", "operator"))
				case "resource-renewed":
					// The wait of b moves on with the reservation.
					expectError(t, s, route, reserve(b, "resource", "home/heavy"), "conflict")
					clock.advance(time.Minute)
					r = reserve(a, "renewed", "home/heavy")
				case "resource-covered":
					sub := call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "sub", ParentSessionID: "1", Cwd: "/repo/w1", Worktree: "/repo/w1", Source: "hook"})
					r = reserve(sessionIn(sub), "resource", "home/heavy")
				case "resource-conflict":
					r = reserve(b, "resource", "home/heavy")
				}
			case "sessions":
				r = Request{Client: "codex", Host: "new", SessionID: "new", Cwd: "/new", Worktree: "/new", RemoteURL: "https://new.example/repo.git"}
			case "succeed", "succeed-replay":
				route = "succeed"
				if _, err := s.db.Exec("UPDATE Execution SET client_pid=42,client_pid_start_ms=100,single_session=1 WHERE id=?", a.ExecutionID); err != nil {
					t.Fatal(err)
				}
				clock.advance(16 * time.Minute)
				call(t, s, "expire", Request{})
				r = Request{Client: "codex", Host: "host", SessionID: "1", Source: "shim", PriorGeneration: 1, PriorExecutionID: a.ExecutionID, ClientPID: 42, ClientPIDStartMS: 100}
				if op == "succeed-replay" {
					call(t, s, "succeed", r)
				}
			case "hook-repair-successor":
				route = "sessions"
				r, _ = wakeHookRepairFixture(t, s, clock)
				wakeEvidenceSQL(t, s, "UPDATE Execution SET single_session=1 WHERE host_id=? AND client=? AND session_id=?", r.Host, r.Client, r.SessionID)
				r.SingleSession = true
			case "session-learns-root":
				route = "sessions"
				call(t, s, "sessions", Request{Client: "codex", Host: "late", SessionID: "late", Cwd: "/late", Worktree: "/late", RemoteURL: "https://late.example/late.git"})
				r = Request{Client: "codex", Host: "late", SessionID: "late2", Cwd: "/late", Worktree: "/late", RemoteURL: "https://late.example/late.git", RootCommit: "late-root"}
			case "session-resume-learns-root", "session-remote-learns-root":
				route = "sessions"
				call(t, s, "sessions", Request{Client: "codex", Host: "late", SessionID: "late", Cwd: "/late", Worktree: "/late", RemoteURL: "https://late.example/late.git"})
				r = Request{Client: "codex", Host: "late", SessionID: "late", Cwd: "/late", Worktree: "/late", RemoteURL: "https://late.example/late.git", RootCommit: "late-root"}
				if op == "session-remote-learns-root" {
					r.Host, r.SessionID, r.Cwd, r.Worktree = "other", "other", "/other", "/other"
				}
			case "session-checkout-continuity", "session-checkout-rewrite":
				route = "sessions"
				r, _ = unknownCheckout(t, s, rewriteRemote)
				r.SessionID = "next-checkout"
				if op == "session-checkout-rewrite" {
					r.RootCommit = "current"
				}
			case "session-isolated":
				// An unknown-root worktree whose shared aliases name two histories (ADR 032).
				route = "sessions"
				call(t, s, "sessions", rewriteRegistration("host", "isolated-old", "old"))
				call(t, s, "sessions", rewriteRegistration("host", "isolated-current", "current"))
				r = rewriteRegistration("host", "isolated-new", "")
				r.Cwd, r.Worktree = "/src/iris-wt-new", "/src/iris-wt-new"
			case "session-clone", "session-clone-live":
				route = "sessions"
				call(t, s, "sessions", rewriteRegistration("host", "folder", ""))
				r = folderClone("host", "clone", "/tmp/clone", "/src/iris", "")
				if op == "session-clone-live" {
					call(t, s, "sessions", r)
				}
			case "session-new-slot":
				route = "sessions"
				r = Request{Client: "codex", Host: "host", SessionID: "new-slot", Cwd: "/repo/w1", Worktree: "/repo/w1"}
			case "session-alias":
				// Another path to w1's directory, which the first path already named.
				route = "sessions"
				call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "alias-first", Cwd: "/repo/w1", Worktree: "/repo/w1", WorktreeID: "1:2"})
				r = Request{Client: "codex", Host: "host", SessionID: "alias-second", Cwd: "/mnt/w1/sub", Worktree: "/mnt/w1", WorktreeID: "1:2"}
			case "check-alias":
				route = "check"
				r = Request{Host: "host", Worktree: "/mnt/w1", WorktreeID: "1:3", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"held"}}
			case "check-known":
				route = "check"
				r = Request{Host: "host", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"held"}}
			case "policy":
				// Use an independent namespace whose policy is not pinned by claims.
				independent := call(t, s, "sessions", Request{Client: "codex", Host: "policy", SessionID: "policy", Cwd: "/policy", RemoteURL: "https://policy.example/policy.git"})
				r.RepositoryID = independent["repository_id"].(string)
			case "claim-scope":
				route = "policy"
				r = Request{RepositoryID: repo, ClaimAutoScope: "worktree"}
			case "touch-worktree":
				// An automatic overlap of two known, different worktrees is allowed.
				// A fault while that grant is written must not publish half of it.
				route = "touch"
				call(t, s, "policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})
				holder := call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "wt-holder", Cwd: "/repo/wt-h", Worktree: "/repo/wt-h", WorktreeID: "dev:holder", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "holder", Source: "hook"})
				incoming := call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "wt-incoming", Cwd: "/repo/wt-i", Worktree: "/repo/wt-i", WorktreeID: "dev:incoming", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "incoming", Source: "hook"})
				call(t, s, "touch", touchRequest(Request{ExecutionID: holder["execution_id"].(string), Generation: holder["generation"].(int64)}, "wt-held", "overlap.go"))
				r = touchRequest(Request{ExecutionID: incoming["execution_id"].(string), Generation: incoming["generation"].(int64)}, "wt-take", "overlap.go")
			case "touch-scoped-replay", "touch-files-scoped-replay":
				setScope(t, s, repo, "worktree")
				if op == "touch-scoped-replay" {
					route = "touch"
					r = touchRequest(a, "ignored-locked", "go.sum")
				} else {
					route = "touch_files"
					r = filesTouch(a, "ignored-locked", wtGroup("/repo/w1", "dev:1", "main", "go.sum"))
				}
				call(t, s, route, r)
				call(t, s, "claim", claimRequest(b, "explicit-lock", "go.sum", "exact"))
			case "touch-reused-scoped", "touch-files-reused-scoped":
				// A reused positional ID must still report the current explicit
				// conflict, and storage failures must leave the original grant intact.
				setScope(t, s, repo, "worktree")
				if op == "touch-reused-scoped" {
					route = "touch"
					call(t, s, route, touchRequest(a, "positional", "orig.go"))
					r = touchRequest(a, "positional", "foreign.go")
				} else {
					route = "touch_files"
					side := wtGroup("/repo/w2", "dev:2", "main", "orig.go")
					call(t, s, route, filesTouch(a, "positional", side))
					side.Paths = []string{"foreign.go"}
					r = filesTouch(a, "positional", side)
				}
				call(t, s, "claim", claimRequest(b, "foreign", "foreign.go", "exact"))
			case "reconcile-checkout-replaced":
				setScope(t, s, repo, "worktree")
				a, _ = scopeSession(t, s, "", "a", "/repo/scope", "dev:current", "main")
				route = "reconcile"
				r = a
				r.Kind, r.Worktree, r.WorktreeID = "after", "/repo/scope", "dev:replacement"
			case "monitor-legacy-rewind":
				freed := freeFor(t, s, a, b, "legacy", "released.go")
				if _, err := s.db.Exec("UPDATE Event SET repository_id=NULL WHERE agent_id=(SELECT agent_id FROM Execution WHERE id=?) AND agent_seq=?", b.ExecutionID, freed); err != nil {
					t.Fatal(err)
				}
				route, r = "monitor_cursor", b
			case "claim-worktree-fold":
				// A new explicit claim revokes this Execution's automatic sibling in
				// another worktree. The revocation and its release wake commit together.
				route = "claim"
				call(t, s, "policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})
				call(t, s, "touch_files", filesTouch(a, "fold-auto", ClaimGroup{Worktree: "/repo/wt2", WorktreeID: "dev:fold", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "other", Paths: []string{"fold.go"}}))
				r = claimRequest(a, "fold-explicit", "fold.go", "exact")
			case "touch-files", "touch-files-known", "touch-files-conflict", "touch-files-cached", "release-foreign":
				// A grouped touch of a's own checkout and of a submodule (ADR 033), which a session
				// of its own registers first, holds a path in, or which is new to the hub.
				route = "touch_files"
				own := ClaimGroup{Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"files-own"}}
				sub := ClaimGroup{Worktree: "/repo/w1/fe", CommonDir: "/repo/w1/.git/modules/fe", RemoteURL: "https://example.com/team/fe.git", RootCommit: "fe-root", Paths: []string{"src/a.ts", "go.sum"}}
				if op != "touch-files" {
					fe := call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "fe", Cwd: "/fe", Worktree: "/fe", RemoteURL: sub.RemoteURL, RootCommit: sub.RootCommit, Source: "hook"})
					if op == "touch-files-conflict" {
						call(t, s, "touch", touchRequest(Request{ExecutionID: fe["execution_id"].(string), Generation: fe["generation"].(int64)}, "fe-holds", "src/a.ts"))
					}
				}
				r = filesTouch(a, "files-"+op, own, sub)
				switch op {
				case "touch-files-known":
					// a already holds its own path, which is renewed, and the submodule is named by
					// its worktree id.
					call(t, s, "touch", touchRequest(a, "own-first", "files-own"))
					r.Groups[1].WorktreeID = "dev:fe"
				case "touch-files-cached":
					r.Groups[0].WorktreeID = "dev:cached"
					call(t, s, "touch_files", r)
				case "release-foreign":
					call(t, s, "touch_files", r)
					route = "release"
					r = Request{ExecutionID: a.ExecutionID, Generation: a.Generation, All: true}
				}
			case "claim-files", "claim-files-reuse":
				// An explicit claim on a submodule's path, taken in its repository (ADR 033); the
				// second first holds the path automatically, so the claim reuses that one.
				route = "claim_files"
				sub := ClaimGroup{Worktree: "/repo/w1/fe", CommonDir: "/repo/w1/.git/modules/fe", RemoteURL: "https://example.com/team/fe.git", RootCommit: "fe-root", Prefix: "fe"}
				if op == "claim-files-reuse" {
					grouped := sub
					grouped.Paths = []string{"src/b.ts"}
					call(t, s, "touch_files", filesTouch(a, "fe-first", grouped))
				}
				r = claimRequest(a, "planned-"+op, "fe/src/b.ts", "exact")
				sub.WorktreeID = "dev:fe-claim"
				r.Checkout = &sub
			case "claim-batch", "claim-batch-reuse", "claim-batch-conflict", "claim-batch-cached", "claim-batch-worktree-fold":
				route = "claim_batch"
				sub := ClaimGroup{
					Worktree: "/repo/w1/fe", WorktreeID: "dev:fe-batch", CommonDir: "/repo/w1/.git/modules/fe",
					RemoteURL: "https://example.com/team/fe.git", RootCommit: "fe-root", Prefix: "fe",
					Claims: []ClaimSpec{{Kind: "exact", Path: "fe/src/b.ts"}},
				}
				switch op {
				case "claim-batch":
					r = batchRequest(a, "batch-new", []ClaimSpec{{Kind: "exact", Path: "batch-own.go"}}, sub)
				case "claim-batch-reuse":
					grouped := sub
					grouped.Paths = []string{"src/b.ts"}
					call(t, s, "touch_files", filesTouch(a, "fe-batch-auto", grouped))
					r = batchRequest(a, "batch-reuse", []ClaimSpec{{Kind: "exact", Path: "held"}}, sub)
				case "claim-batch-conflict":
					fe := call(t, s, "sessions", Request{Client: "codex", Host: "host", SessionID: "fe-b", Cwd: "/fe", Worktree: "/fe", RemoteURL: sub.RemoteURL, RootCommit: sub.RootCommit, Source: "hook"})
					call(t, s, "touch", touchRequest(Request{ExecutionID: fe["execution_id"].(string), Generation: fe["generation"].(int64)}, "fe-holds", "src/b.ts"))
					r = batchRequest(b, "batch-conflict", []ClaimSpec{{Kind: "exact", Path: "free-batch.go"}}, sub)
				case "claim-batch-cached":
					subAlias := sub
					subAlias.Worktree = "/alias/fe"
					subAlias.CommonDir = "/alias/.git/modules/fe"
					first := batchRequest(a, "batch-cached", []ClaimSpec{{Kind: "exact", Path: "batch-cached.go"}}, sub)
					call(t, s, "claim_batch", first)
					r = batchRequest(a, "batch-cached", []ClaimSpec{{Kind: "exact", Path: "batch-cached.go"}}, subAlias)
				case "claim-batch-worktree-fold":
					call(t, s, "policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})
					call(t, s, "touch_files", filesTouch(a, "fold-batch-auto", ClaimGroup{
						Worktree: "/repo/wt2", WorktreeID: "dev:fold-batch",
						RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Branch: "other",
						Paths: []string{"fold-batch.go"},
					}))
					r = batchRequest(a, "fold-batch-explicit", []ClaimSpec{{Kind: "exact", Path: "fold-batch.go"}})
				}
			case "reconcile-worktree-shell":
				// Another execution holds the path. Under worktree the shell asks
				// whether that execution is a relative, and a fault there must surface.
				route = "reconcile"
				call(t, s, "policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})
				call(t, s, "touch", touchRequest(b, "shell-held", "shell.go"))
				r.Kind = "after"
				r.Status = map[string]string{"shell.go": " M"}
			case "reconcile-foreign":
				// A status from another checkout, named by a worktree id, is not attributed.
				route = "reconcile"
				r.Kind = "after"
				r.Status = map[string]string{"x": " M"}
				r.Worktree, r.WorktreeID = "/repo/w1/fe", "dev:fe"
			case "touch-cached":
				route = "touch"
				r = touchRequest(a, "cached-touch", "new")
				call(t, s, "touch", r)
			case "touch-conflict":
				route = "touch"
				r = touchRequest(b, "conflicting-touch", "held")
			case "claim-conflict":
				route = "claim"
				r = claimRequest(b, "conflicting-claim", "held", "exact")
			case "end-handover":
				// An MCP's stray Execution with mail ends, handing it to its process's hook's.
				route = "end"
				same := Request{Client: "codex", Host: "host", Cwd: "/repo/w1", Worktree: "/repo/w1", ClientPID: 6, ClientPIDStartMS: 6}
				hookReq, strayReq := same, same
				hookReq.SessionID, hookReq.Source = "handover-hook", "hook"
				strayReq.SessionID, strayReq.Source = "handover-stray", "mcp"
				hook := call(t, s, "sessions", hookReq)
				stray := call(t, s, "sessions", strayReq)
				note := a
				note.Key, note.To, note.Body = "handover", []string{stray["agent"].(map[string]any)["name"].(string)}, "stray mail"
				call(t, s, "messages", note)
				// One to both mailboxes, whose stray copy is settled rather than moved.
				// And a vote with both as voters.
				vote := note
				vote.Key, vote.Options = "handover-vote", []string{"yes", "no"}
				vote.To = append(vote.To, hook["agent"].(map[string]any)["name"].(string))
				call(t, s, "vote_open", vote)
				both := a
				both.Key, both.To, both.Body = "handover-both", []string{stray["agent"].(map[string]any)["name"].(string), hook["agent"].(map[string]any)["name"].(string)}, "to both"
				call(t, s, "messages", both)
				// And one that comes back to a copy which an earlier handover settled, so it opens again.
				back := both
				back.Key, back.Body = "handover-back", "back again"
				if _, err := s.db.Exec("INSERT INTO Ack(delivery_id,execution_id,attempt,acked_ms,duplicate_of) SELECT o.id,?,1,1,d.id FROM Delivery o JOIN Delivery d ON d.message_id=o.message_id AND d.id<>o.id WHERE o.message_id=? AND o.recipient_agent_id=?",
					hook["execution_id"], call(t, s, "messages", back)["message_id"], hook["agent"].(map[string]any)["id"]); err != nil {
					t.Fatal(err)
				}
				r = Request{ExecutionID: stray["execution_id"].(string), Generation: stray["generation"].(int64), HandOver: hook["execution_id"].(string)}
			case "reconcile-session":
				// The combined form: the session registers and reconciles in one transaction.
				route = "reconcile"
				r = Request{Client: "codex", Host: "host", SessionID: "1", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook",
					Generation: a.Generation, Kind: "after", Status: map[string]string{"file": "MM", "dir/x": " M"}}
			case "session-resume":
				route = "sessions"
				r = Request{Client: "codex", Host: "host", SessionID: "1", Cwd: "/repo/w1", Worktree: "/repo/w1", Source: "hook"}
			case "session-adopt-key":
				// A resumed pre-upgrade Execution has no key. The same checkout, now
				// named by a directory id, records that key. A fault leaves it null.
				route = "sessions"
				r = Request{Client: "codex", Host: "host", SessionID: "1", Cwd: "/repo/w1", Worktree: "/repo/w1", WorktreeID: "dev:adopt", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook"}
			case "session-lost-place":
				// A lost hookless-succession child with no key returns to its old place and takes
				// the earlier worktree key (ADR 049). Any storage fault must roll back cleanly.
				route = "sessions"
				succeeded(t, s, clock)
				placed(t, s, hookAt(placeB))
				lose(clock)
				r = hookAt(placeB)
			case "session-resume-new-process":
				// The session's hook, now in another client process: the resume rewrites the
				// Execution's process identity, which a storage fault must leave as it was.
				route = "sessions"
				r = Request{Client: "codex", Host: "host", SessionID: "1", Cwd: "/repo/w1", Worktree: "/repo/w1", Source: "hook", ClientPID: 9001, ClientPIDStartMS: 9002, SingleSession: true}
			case "bind":
				r = Request{Client: "codex", Host: "host", SessionID: "1"}
			case "bind-wake-successor":
				route = "bind"
				_, r = directWakeFixture(t, s, clock)
				wakeEvidenceSQL(t, s, "UPDATE Execution SET single_session=1 WHERE id IN (?,?)", r.Execution, r.WakeSuccessor.PriorExecutionID)
			case "heartbeat":
				r.Source = "shim"
			case "heartbeat-recovery":
				route = "heartbeat"
				r.Source = "watch"
				if _, err := s.db.Exec("UPDATE Execution SET recovery_deadline=? WHERE id=?", clock.Now().UnixMilli()+60000, a.ExecutionID); err != nil {
					t.Fatal(err)
				}
			case "touch":
				r = touchRequest(a, "new-touch", "held", "new")
			case "claim":
				r = claimRequest(a, "new-claim", "new", "exact")
			case "claim-reuse":
				route = "claim"
				r = claimRequest(a, "reuse", "held", "exact")
			case "claim-cached":
				route = "claim"
				r = claimRequest(a, "existing", "held", "exact")
			case "release":
				r.All = true
			case "agents-all":
				route = "agents"
				r = Request{All: true}
			case "agents-page":
				route = "agents_page"
				r.Limit = 1
			case "claims", "agents":
				r.RepositoryID = repo
			case "claims-foreign":
				// a also holds a submodule path, which its own claims list names (#570).
				route = "claims"
				sub := ClaimGroup{Worktree: "/repo/w1/fe", CommonDir: "/repo/w1/.git/modules/fe", RemoteURL: "https://example.com/team/fe.git", RootCommit: "fe-root", Paths: []string{"src/a.ts"}}
				call(t, s, "touch_files", filesTouch(a, "foreign", sub))
				r.RepositoryID = repo
			case "messages":
				r = mail
				r.Key = "new-mail"
			case "message-repo":
				// By repository name, which resolves to the repository's contact.
				route = "messages"
				call(t, s, "contact", Request{RepositoryID: repo, Agent: name})
				r = mail
				r.Key, r.To = "repo-mail", []string{"repo:project"}
			case "contact":
				r = Request{RepositoryID: repo, Agent: name}
			case "message-cached":
				route = "messages"
				r = mail
			case "inbox":
				r = b
			case "ack":
				r = b
				r.Key = inbox[0]["id"].(string)
				r.Attempt = number(inbox[0]["attempt"])
			case "ack-handled":
				// An accepted delivery, said handled afterwards (ADR 005).
				route = "ack"
				r = b
				r.Key = inbox[0]["id"].(string)
				r.Attempt = number(inbox[0]["attempt"])
				call(t, s, "ack", r)
				r.Handled = true
			case "hooks_seen":
				r = Request{Host: "host", ShowWake: true}
			case "read_body":
				r = b
				r.Key = inbox[0]["id"].(string)
			case "history":
				r.Q = "persisted"
			case "thread":
				r.Key = sent["thread_id"].(string)
			case "read_message_body":
				r.Key = sent["message_id"].(string)
			case "vote-open", "vote-open-cached":
				route = "vote_open"
				r.Key, r.To, r.Body, r.Options, r.Choice = "vote", []string{name}, "Which one?", []string{"yes", "no"}, 1
				if op == "vote-open-cached" {
					call(t, s, route, r)
				}
			case "vote-cast", "vote-cast-cached", "votes", "votes-one":
				asked := a
				asked.Key, asked.To, asked.Body, asked.Options = "vote", []string{name}, "Which one?", []string{"yes", "no"}
				r = ballot(b, "ballot", call(t, s, "vote_open", asked)["vote_id"].(string), 1)
				route = "vote_cast"
				if op != "vote-cast" {
					call(t, s, route, r)
				}
				if op == "votes" || op == "votes-one" {
					route = "votes"
				}
				if op == "votes" {
					r.VoteID = ""
				}
			case "receipts":
				r = a
				r.Key = sent["message_id"].(string)
			case "events":
				r = b
				r.ConsumerID = "reader"
			case "events-reset":
				route = "events"
				r = b
				r.Stream = "old-stream"
				r.ConsumerID = "reader"
			case "check":
				r = Request{Host: "elsewhere", Cwd: "/other", Worktree: "/other", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Paths: []string{"held"}}
			case "reconcile":
				// dir/x is a's own automatic claim, renewed; dir/y is c's, so it is checked
				// against the family and left alone.
				r.Kind = "after"
				r.Status = map[string]string{"file": "MM", "dir/x": " M", "dir/y": " M"}
			case "reconcile-release":
				// file leaves a's status, so a's own automatic claim on it is released.
				call(t, s, "touch", touchRequest(a, "file-a", "file"))
				route = "reconcile"
				r.Kind = "after"
				r.Status = map[string]string{}
			case "reconcile-scoped":
				// A reduced snapshot replaces a's full one, row for row, and attributes nothing.
				route = "reconcile_scoped"
				r.Kind, r.Scope = "after", &ShellScope{Mode: "dirty", Submodules: []string{"lib"}}
				r.Status = map[string]string{"file": "MM"}
			case "reconcile-scoped-compare":
				// Two reduced snapshots of one scope compare: dir/x is renewed, file leaves and is
				// released, and lib, unreported, is unknown and stays.
				route = "reconcile_scoped"
				scope := &ShellScope{Mode: "dirty", Submodules: []string{"lib"}}
				before := a
				before.Kind, before.Scope, before.Status = "before", scope, map[string]string{"file": " M", "lib": " M"}
				call(t, s, "reconcile_scoped", before)
				call(t, s, "touch", touchRequest(a, "file-a", "file"))
				r.Kind, r.Scope, r.Status = "after", scope, map[string]string{"dir/x": " M"}
			case "reconcile-full-after-scoped":
				// A full snapshot replaces a reduced one, row for row.
				route = "reconcile"
				reduced := a
				reduced.Kind, reduced.Scope, reduced.Status = "before", &ShellScope{Mode: "dirty", Submodules: []string{"lib"}}, map[string]string{"file": " M"}
				call(t, s, "reconcile_scoped", reduced)
				r.Kind = "after"
				r.Status = map[string]string{"file": "MM"}
			case "reconcile-shared":
				// A second live Execution in a's worktree clears both kinds of baseline.
				route = "reconcile"
				call(t, s, "sessions", Request{Client: "claude", Host: "host", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "shared"})
				r.Kind = "after"
				r.Status = map[string]string{"file": "MM"}
			case "ui_threads":
				r = Request{RepositoryID: repo, Agent: name, Q: "persisted", Before: "9999999999999"}
			case "ui_threads-human":
				// The operator filter must still report a storage failure as retryable,
				// without settling the unread delivery or changing its search results.
				human := mail
				human.Key, human.To = "to-human", []string{"human"}
				call(t, s, "messages", human)
				route = "ui_threads"
				r = Request{RepositoryID: repo, Agent: "human", Q: "persisted", Before: "9999999999999"}
			case "ui_threads-relevance":
				route = "ui_threads"
				r = Request{RepositoryID: repo, Agent: name, Q: "persisted", Sort: "relevance"}
			case "ui_read":
				// The operator reads a thread with human mail in it.
				human := mail
				human.Key, human.To = "to-human", []string{"human"}
				sentHuman := call(t, s, "messages", human)
				r = Request{Key: sentHuman["thread_id"].(string), LastMessageID: sentHuman["message_id"].(string)}
			case "ui_thread":
				r.Key = sent["thread_id"].(string)
			case "ui_deliveries":
				// The operator's mail to a recipient, still unacked, so the list has a row to read.
				call(t, s, "ui_messages", Request{Key: "to-b", To: []string{name}, Body: "operator mail"})
				call(t, s, "end", b)
				r = Request{}
			case "ui_messages":
				r = Request{Key: "human", To: []string{name}, ReplyTo: sent["message_id"].(string), Body: "operator reply"}
			case "ui_messages-existing-human":
				route = "ui_messages"
				call(t, s, "ui_messages", Request{RepositoryID: repo, Key: "human-first", To: []string{name}, Body: "existing human mailbox"})
				r = Request{RepositoryID: repo, Key: "human-next", To: []string{name}, Body: "operator reply"}
			case "ui_messages-cached":
				route = "ui_messages"
				r = Request{Key: "saved-operator", To: []string{name}, Body: "accepted operator send"}
				call(t, s, "ui_messages", r)
			case "ui_messages-merged-cached", "ui_messages-retired-cached":
				route = "ui_messages"
				other := call(t, s, "sessions", Request{Client: "codex", Host: "operator-origin", SessionID: "operator-origin", Cwd: "/operator-origin", RemoteURL: "https://operator-origin.example/iris.git", RootCommit: "root"})
				otherID := other["repository_id"].(string)
				otherName := other["agent"].(map[string]any)["name"].(string)
				r = Request{Key: "same-operator-key", To: []string{otherName}, Body: "source operator send with a lost response"}
				if op == "ui_messages-retired-cached" {
					r.RepositoryID = otherID
				}
				call(t, s, "ui_messages", r)
				call(t, s, "ui_messages", Request{Key: r.Key, To: []string{name}, Body: "distinct destination operation under the same key"})
				call(t, s, "merge", mergeRequest(otherID, repo, false))
			case "ui_revoke":
				r.Fence = number(existing["fence"])
			case "inbox-receipt":
				// b fetched its mail asking for a receipt; this is the receipt.
				route = "inbox_receipt"
				asked := b
				asked.Receipt = true
				got := call(t, s, "inbox", asked)["deliveries"].([]map[string]any)
				r = b
				for _, d := range got {
					r.Receipts = append(r.Receipts, Receipt{ID: d["id"].(string), Attempt: d["attempt"].(int64)})
				}
			case "receipt-sweep":
				// b's fetch asked for a receipt that never came; the sweep wakes it once.
				route = "status"
				asked := b
				asked.Receipt = true
				call(t, s, "inbox", asked)
				clock.advance(61 * 1000 * 1000 * 1000) // past the 60 s receipt window, inside b's lease
				r = Request{}
			case "expire":
				route = "status"
				clock.advance(1000000000000)
			case "sweep":
				// Old enough for every rule, so each of its deletes has rows to remove.
				call(t, s, "end", c)
				// A project that ends with a handoff keeps its row for now, and one without any loses it.
				if _, err := s.db.Exec("INSERT INTO Repository(id,root_commit,empty_since_ms) VALUES('noted','noted',0),('empty','empty',0); INSERT INTO RepositoryAlias VALUES('remote:noted','noted'),('remote:empty','empty')"); err != nil {
					t.Fatal(err)
				}
				recordHandoffs(t, s, "noted", 1)
				clock.advance(31 * 24 * 3600 * 1000 * 1000 * 1000) // 31 days
			case "forget":
				// b holds no claims, so once its session ends it can go, mail and all.
				call(t, s, "end", b)
				r = Request{Agent: name}
			case "forget-repository":
				route = "forget"
				other := call(t, s, "sessions", Request{Client: "codex", Host: "gone", SessionID: "gone", Cwd: "/gone", RemoteURL: "https://gone.example/gone.git"})
				call(t, s, "end", Request{ExecutionID: other["execution_id"].(string), Generation: other["generation"].(int64)})
				r = Request{RepositoryID: other["repository_id"].(string)}
				recordHandoffs(t, s, r.RepositoryID, 1)
			case "note-retirement":
				r = Request{RepositoryID: "ended"}
				if _, err := s.db.Exec("INSERT INTO Repository(id,root_commit) VALUES('ended','root')"); err != nil {
					t.Fatal(err)
				}
				recordHandoffs(t, s, r.RepositoryID, 1)
				call(t, s, "forget", r)
			case "unalias", "unalias-dry-run":
				route = "unalias"
				r = Request{RepositoryID: repo, Aliases: []string{"local:host:/repo/w1", "local:host:/never"}, DryRun: op == "unalias-dry-run"}
			case "merge", "merge-dry-run":
				route = "merge"
				other := call(t, s, "sessions", Request{Client: "codex", Host: "split", SessionID: "split", Cwd: "/split", RemoteURL: "https://split.example/iris.git", RootCommit: "root"})
				otherID := other["repository_id"].(string)
				otherAgent := other["agent"].(map[string]any)
				// The source's mailbox collides in the destination's slot, while
				// an ancestor relation permits the overlapping live claims.
				if _, err := s.db.Exec("UPDATE Agent SET host='host',worktree='/repo/w1' WHERE id=?", otherAgent["id"]); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec("UPDATE Execution SET parent_id=? WHERE id=?", a.ExecutionID, other["execution_id"]); err != nil {
					t.Fatal(err)
				}
				otherRequest := Request{ExecutionID: other["execution_id"].(string), Generation: other["generation"].(int64)}
				call(t, s, "claim", claimRequest(otherRequest, "overlapping", "held", "exact"))
				historySend(t, s, otherRequest, name, "merge-mail", "", "merge", "source mail survives")
				call(t, s, "contact", Request{RepositoryID: otherID, Agent: otherAgent["name"].(string)})
				if _, err := s.db.Exec("INSERT INTO Waiter(execution_id,repository_id,path_key,kind,expires_ms) VALUES(?,?,'waiting','exact',?)", otherRequest.ExecutionID, otherID, clock.Now().UnixMilli()+60000); err != nil {
					t.Fatal(err)
				}
				recordHandoffs(t, s, repo, 1)
				r = mergeRequest(otherID, repo, op == "merge-dry-run")
			case "sessions-outside", "sessions-outside-known":
				// A host's context is made by its first session outside git, found by the next (ADR 034).
				route = "sessions_outside"
				if op == "sessions-outside-known" {
					call(t, s, "sessions_outside", Request{Client: "codex", Host: "home", SessionID: "first", Cwd: "/home/first", Source: "hook"})
				}
				r = Request{Client: "codex", Host: "home", SessionID: "outside", Cwd: "/home/tmp", Source: "hook"}
			case "sessions-supersede":
				route = "sessions"
				oldReq := Request{Client: "kimi", Host: "host", SessionID: "sup-old", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook", ClientPID: 777, ClientPIDStartMS: 8888, SingleSession: true}
				oldOut := call(t, s, "sessions", oldReq)
				oldActor := Request{ExecutionID: oldOut["execution_id"].(string), Generation: oldOut["generation"].(int64)}
				mid1Req := oldReq
				mid1Req.SessionID, mid1Req.ParentSessionID = "sup-mid1", "sup-old"
				mid1Out := call(t, s, "sessions", mid1Req)
				mid2Req := oldReq
				mid2Req.SessionID, mid2Req.ParentSessionID = "sup-mid2", "sup-mid1"
				mid2Out := call(t, s, "sessions", mid2Req)
				leafReq := oldReq
				leafReq.SessionID, leafReq.ParentSessionID = "sup-leaf", "sup-mid2"
				leafOut := call(t, s, "sessions", leafReq)
				leafActor := Request{ExecutionID: leafOut["execution_id"].(string), Generation: leafOut["generation"].(int64)}
				call(t, s, "end", Request{ExecutionID: mid1Out["execution_id"].(string), Generation: 1})
				call(t, s, "end", Request{ExecutionID: mid2Out["execution_id"].(string), Generation: 1})
				unrelReq := oldReq
				unrelReq.SessionID, unrelReq.ClientPID, unrelReq.ClientPIDStartMS = "unrel-root", 778, 8889
				unrelOut := call(t, s, "sessions", unrelReq)
				unrelChildReq := unrelReq
				unrelChildReq.SessionID, unrelChildReq.ParentSessionID = "unrel-child", "unrel-root"
				call(t, s, "sessions", unrelChildReq)
				call(t, s, "end", Request{ExecutionID: unrelOut["execution_id"].(string), Generation: 1})
				call(t, s, "claim", claimRequest(oldActor, "sup-claim", "sup-held", "exact"))
				call(t, s, "claim", claimRequest(leafActor, "sup-leaf-claim", "sup-leaf-held", "exact"))
				call(t, s, "touch", touchRequest(b, "wait-sup-held", "sup-held"))
				supMail := a
				supMail.Key, supMail.To, supMail.Body = "sup-mail", []string{oldOut["agent"].(map[string]any)["name"].(string), leafOut["agent"].(map[string]any)["name"].(string)}, "inflight before clear"
				call(t, s, "messages", supMail)
				call(t, s, "inbox", oldActor)
				call(t, s, "inbox", leafActor)
				r = oldReq
				r.SessionID, r.SupersedeProcess = "sup-new", true
			case "sessions-outside-supersede":
				route = "sessions_outside"
				oldOutReq := Request{Client: "kimi", Host: "home", SessionID: "out-old", Cwd: "/home/tmp", Source: "hook", ClientPID: 779, ClientPIDStartMS: 8890, SingleSession: true}
				call(t, s, "sessions_outside", oldOutReq)
				r = oldOutReq
				r.SessionID, r.SupersedeProcess = "out-new", true
			case "sessions-end", "sessions-end-replay":
				route = "sessions_end"
				endRootReq := Request{Client: "kimi", Host: "host", SessionID: "end-root", Cwd: "/repo/w1", Worktree: "/repo/w1", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "hook", ClientPID: 780, ClientPIDStartMS: 8891, SingleSession: true}
				endRootOut := call(t, s, "sessions", endRootReq)
				endRootActor := Request{ExecutionID: endRootOut["execution_id"].(string), Generation: 1}
				endChildReq := endRootReq
				endChildReq.SessionID, endChildReq.ParentSessionID = "end-child", "end-root"
				call(t, s, "sessions", endChildReq)
				call(t, s, "claim", claimRequest(endRootActor, "end-claim", "end-held", "exact"))
				call(t, s, "touch", touchRequest(b, "wait-end-held", "end-held"))
				endMail := a
				endMail.Key, endMail.To, endMail.Body = "end-mail", []string{endRootOut["agent"].(map[string]any)["name"].(string)}, "inflight before end"
				call(t, s, "messages", endMail)
				call(t, s, "inbox", endRootActor)
				r = Request{Client: "kimi", Host: "host", SessionID: "end-root", Generation: 1}
				if op == "sessions-end-replay" {
					call(t, s, "sessions_end", r)
				}
			case "merge-outside", "merge-outside-dry-run":
				// A quiet folder project with mail, a wait and a shell baseline moves into its
				// host's context, which takes none of its aliases (ADR 034, decision 9).
				route = "merge_outside"
				folder := call(t, s, "sessions", Request{Client: "codex", Host: "home", SessionID: "folder", Cwd: "/home/scripts", Worktree: "/home/scripts", Source: "mcp"})
				folderRequest := Request{ExecutionID: folder["execution_id"].(string), Generation: folder["generation"].(int64)}
				historySend(t, s, folderRequest, name, "folder-mail", "", "folder", "folder mail survives")
				call(t, s, "end", folderRequest)
				if _, err := s.db.Exec("INSERT INTO Waiter(execution_id,repository_id,path_key,kind,expires_ms) VALUES(?,?,'waiting','exact',0)", folderRequest.ExecutionID, folder["repository_id"]); err != nil {
					t.Fatal(err)
				}
				if _, err := s.db.Exec("INSERT INTO ShellSnapshot VALUES(?,'{}')", folderRequest.ExecutionID); err != nil {
					t.Fatal(err)
				}
				outside := call(t, s, "sessions_outside", Request{Client: "codex", Host: "home", SessionID: "context", Cwd: "/home/tmp", Source: "hook"})
				r = Request{FromRepository: folder["repository_id"].(string), IntoRepository: outside["repository_id"].(string), DryRun: op == "merge-outside-dry-run"}
			case "agent_presence":
				route = "agent_presence"
				label, tone := "Fleet", "chime"
				r.Label, r.Tone = &label, &tone
			}
			invoke := func() (map[string]any, error) {
				if op == "policy" {
					return nil, s.SetRepositoryPolicy(context.Background(), r.RepositoryID, "sensitive", "deny")
				}
				if op == "sweep" {
					_, err := s.Sweep(context.Background())
					return nil, err
				}
				if op == "note-retirement" {
					return nil, s.transact(t.Context(), "test_write", func(tx *transaction) error {
						if _, err := tx.exec("DELETE FROM ScopedNote WHERE repository_id=?", r.RepositoryID); err != nil {
							return err
						}
						return tx.finishNoteRetirement(r.RepositoryID)
					})
				}
				if op == "resource-remove" {
					return s.CallConsole(context.Background(), console, "ui_resource_remove", r)
				}
				return s.Call(context.Background(), route, r)
			}
			f := installFaultDriver(t, s, file)
			// Discover the real statement/step sequence, forcing COMMIT to fail so the
			// discovery itself also proves atomicity and leaves the fixture unchanged.
			f.discover = true
			// A refused claim commits the waiter it leaves, so it too reports the failed COMMIT.
			if _, err := invoke(); !errors.Is(err, errStorageFault) {
				t.Fatalf("discovery: %v", err)
			}
			trace := append([]string(nil), f.trace...)
			f.discover = false
			f.at = 0
			before := databaseState(t, s)
			for i, label := range trace {
				if label == "ROLLBACK" {
					continue
				}
				f.count = 0
				f.at = i + 1
				f.trace = nil
				_, err := invoke()
				f.at = 0
				// Domain refusals are final to clients; a storage fault must remain retryable.
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("fault %d (%s) was not reported: %v", i+1, label, err)
				}
				if after := databaseState(t, s); after != before {
					t.Fatalf("fault %d (%s) exposed partial state", i+1, label)
				}
			}
			f.at = 0
			f.count = 0
			out, err := invoke()
			if op == "hook-repair-successor" && out["hook_ancestor_generation"] != int64(1) {
				t.Fatalf("storage retry did not confirm the hook ancestor: %+v", out)
			}
			if op == "bind-wake-successor" && out["match"] != "wake_successor" {
				t.Fatalf("storage retry did not confirm the successor: %+v", out)
			}
			if op == "claim-conflict" || op == "claim-batch-conflict" || op == "resource-conflict" {
				var domain *Error
				if !errors.As(err, &domain) || domain.Code != "conflict" {
					t.Fatal("overlap was not refused on retry", err)
				}
			} else if err != nil {
				t.Fatal("retry after transient storage failure:", err)
			}
			if op == "touch-reused-scoped" || op == "touch-files-reused-scoped" {
				if out["action"] != "deny" || !strings.Contains(out["message"].(string), "foreign.go") {
					t.Fatal("retry did not report the current explicit conflict", out)
				}
			}
			if op == "session-lost-place" {
				got := storedExecution(t, s, out["execution_id"].(string))
				if got.Worktree != placeA.Worktree || got.WorktreeKey == "" {
					t.Fatalf("retry did not return the lost session to its place with key: %+v", got)
				}
			}
		})
	}
}

// Keep the wrapper's EOF behavior explicit: an empty SQLite result remains empty.
func TestFaultDriverPreservesEOF(t *testing.T) {
	s, _, file := testStore(t)
	installFaultDriver(t, s, file)
	rows, err := s.db.Query("SELECT name FROM HostToken")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = rows.Close() }()
	if rows.Next() || rows.Err() != nil {
		t.Fatal("empty result changed", rows.Err())
	}
}

func registerFaultDriver(f *storageFault) string {
	faultDriverNumber++
	name := "iris-fault-" + strings.Repeat("x", faultDriverNumber)
	sql.Register(name, faultDriver{f})
	return name
}
func TestMigrationStorageFailuresAreAtomic(t *testing.T) {
	for _, old := range []bool{false, true} {
		file := filepath.Join(t.TempDir(), "migration.db")
		raw, err := sql.Open("sqlite", file)
		if err != nil {
			t.Fatal(err)
		}
		version := 0
		if old {
			for _, q := range []string{schema, threadsSchema, `INSERT INTO Repository(id,root_commit) VALUES('remote','root'),('local','root')`, `INSERT INTO RepositoryAlias VALUES('remote:example.com/team/iris','remote'),('local:host:/work/local','local')`} {
				if _, err = raw.Exec(q); err != nil {
					t.Fatal(err)
				}
			}
			version = 2
		}
		_ = raw.Close()
		f := &storageFault{discover: true}
		name := registerFaultDriver(f)
		if s, err := openDatabase(file, nil, name); !errors.Is(err, errStorageFault) {
			if s != nil {
				_ = s.Close()
			}
			t.Fatal("migration discovery", err)
		}
		trace := append([]string(nil), f.trace...)
		f.discover = false
		for i, label := range trace {
			f.count = 0
			f.at = i + 1
			f.trace = nil
			s, err := openDatabase(file, nil, name)
			f.at = 0
			if !errors.Is(err, errStorageFault) {
				if s != nil {
					_ = s.Close()
				}
				t.Fatalf("migration fault %d %s: %v", i+1, label, err)
			}
			// Every failure releases the OS lock and rolls back schema/data changes.
			raw, err = sql.Open("sqlite", file)
			if err != nil {
				t.Fatal(err)
			}
			var got int
			if err = raw.QueryRow("PRAGMA user_version").Scan(&got); err != nil || got != version {
				t.Fatal("partial migration", got, err)
			}
			_ = raw.Close()
		}
		f.at = 0
		s, err := openDatabase(file, nil, name)
		if err != nil {
			t.Fatal("migration retry", err)
		}
		_ = s.Close()
	}
}
func TestOpenFilesystemFailuresReleaseOwnership(t *testing.T) {
	dir := t.TempDir()
	// A directory cannot be opened as the writable SQLite file.
	if s, err := Open(dir, nil); err == nil {
		_ = s.Close()
		t.Fatal("directory accepted as database")
	}
	path := filepath.Join(t.TempDir(), "blocked.db")
	if err := os.Mkdir(path+".lock", 0700); err != nil {
		t.Fatal(err)
	}
	if s, err := Open(path, nil); err == nil {
		_ = s.Close()
		t.Fatal("invalid lock file accepted")
	}
	if s, err := openDatabase(filepath.Join(t.TempDir(), "unknown.db"), nil, "unregistered-iris-driver"); err == nil {
		_ = s.Close()
		t.Fatal("unknown driver accepted")
	}

}

func TestCorruptSnapshotAndUnencodableDoctorReportAreRejected(t *testing.T) {
	s, _, _ := testStore(t)
	a, _ := session(t, s, 1)
	if _, err := s.db.Exec("INSERT INTO ShellSnapshot VALUES(?,?)", a.ExecutionID, "{"); err != nil {
		t.Fatal(err)
	}
	r := a
	r.Kind = "after"
	if _, err := s.Call(context.Background(), "reconcile", r); err == nil {
		t.Fatal("corrupt snapshot accepted")
	}
	call(t, s, "ui_doctor_put", Request{Clients: []map[string]any{{"status": "ok"}}})
	// JSON encoding failure is reachable through the Go API's arbitrary metadata.
	if _, err := s.Call(context.Background(), "ui_doctor_put", Request{Clients: []map[string]any{{"status": "ok", "invalid": make(chan int)}}}); err == nil {
		t.Fatal("unencodable doctor metadata accepted")
	}
}

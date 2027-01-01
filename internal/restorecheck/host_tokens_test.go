package restorecheck

import (
	"bytes"
	"context"
	"database/sql"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

// credentials gives the backup at path copied credentials: unbound and bound to laptop, the host
// of backup's session. It returns nothing; the rows are what a live hub had issued. Opening the
// store uses up a restore marker, so a marked copy gets its marker after this.
func credentials(t *testing.T, path string, unbound, bound bool) {
	t.Helper()
	s, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	if unbound {
		if _, err := s.AddToken(context.Background(), "fleet"); err != nil {
			t.Fatal(err)
		}
	}
	if bound {
		if _, err := s.AddHostToken(context.Background(), "laptop", "laptop"); err != nil {
			t.Fatal(err)
		}
	}
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
}

// execBackup runs SQL on a stopped backup, as a fixture would set its state.
func execBackup(t *testing.T, path, query string) {
	t.Helper()
	db, _ := sql.Open("sqlite", path)
	defer func() { _ = db.Close() }()
	if _, err := db.Exec(query); err != nil {
		t.Fatal(err)
	}
}

// The production readiness of an enforced destination is reported on the untouched snapshot,
// apart from the recovery rehearsal, which runs enforced with scratch bearers bound to each
// probe's host whatever the readiness says (ADR 040, #568).
func TestAnEnforcedDestinationIsCheckedApartFromTheRehearsal(t *testing.T) {
	for _, tc := range []struct {
		name            string
		unbound, bound  bool
		marked, saved   bool
		opts            func(t *testing.T) Options
		ready, source   string
		readinessFailed bool
	}{
		{name: "a compatibility snapshot with unbound credentials, headed for an enforced destination", unbound: true, marked: true,
			opts:  func(*testing.T) Options { return Options{RequireHostTokens: true} },
			ready: "FAIL an enforced destination (--require-host-tokens) refuses to start this copy: 1 copied credentials are active, 1 of them unbound", readinessFailed: true},
		{name: "a marked enforced snapshot with copied bound credentials", bound: true, marked: true, saved: true,
			opts:  func(*testing.T) Options { return Options{} },
			ready: "FAIL an enforced destination (the snapshot's saved policy) refuses to start this copy: 1 copied credentials are active, 0 of them unbound", readinessFailed: true},
		{name: "an unmarked snapshot whose bound credentials an enforced start would revive", bound: true,
			opts: func(t *testing.T) Options {
				marker := filepath.Join(t.TempDir(), "host-tokens")
				if err := os.WriteFile(marker, []byte("iris-host-tokens-v1:enforced\n"), 0o600); err != nil {
					t.Fatal(err)
				}
				return Options{HostTokenMarker: marker}
			},
			ready: "FAIL an enforced destination (the deployment marker) would start this copy, which has no restore marker, with 1 copied bound credentials still active", readinessFailed: true},
		{name: "a copy prepared with mark-restored --require-host-tokens", unbound: true, bound: true, marked: true,
			opts:  func(*testing.T) Options { return Options{RequireHostTokens: true} },
			ready: "ok   an enforced destination (--require-host-tokens, the snapshot's saved policy) can start this copy: no copied host credential is active"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			src := unmarkedBackup(t, true)
			credentials(t, src, tc.unbound, tc.bound)
			if tc.saved {
				execBackup(t, src, "UPDATE HostTokenPolicy SET mode='enforced'")
			}
			switch {
			case tc.name == "a copy prepared with mark-restored --require-host-tokens":
				if err := store.MarkRestoredWithHostTokens(context.Background(), src, time.Now()); err != nil {
					t.Fatal(err)
				}
			case tc.marked:
				markBackup(t, src)
			default:
				execBackup(t, src, toPreNotes)
			}
			before, _ := os.ReadFile(src)
			var out bytes.Buffer
			err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), tc.opts(t), &out)
			text := out.String()
			if tc.readinessFailed != (err != nil) || strings.Count(text, "FAIL") != map[bool]int{true: 1, false: 0}[tc.readinessFailed] {
				t.Fatalf("only the readiness may fail: %v\n%s", err, text)
			}
			// Every refusal names the command that fixes it, a marked snapshot's included (#583).
			if remedy := "Prepare the copy you restore with `iris admin mark-restored --require-host-tokens`, which revokes them."; tc.readinessFailed != strings.Contains(text, remedy) {
				t.Fatalf("remedy named %v, want %v:\n%s", !tc.readinessFailed, tc.readinessFailed, text)
			}
			production, rehearsal, ok := strings.Cut(text, "== recovery rehearsal on the scratch copy\n")
			if !ok || !strings.HasPrefix(production, "== production startup on the destination\n") || !strings.Contains(production, tc.ready) {
				t.Fatalf("readiness is not reported first and apart:\n%s", text)
			}
			for _, want := range []string{
				"ok   1 of 1 sessions active at backup time are recovering, none live",
				"ok   the owner bearer cannot register a session on the enforced hub (401 host_binding_required)",
				"ok   a scratch bearer bound to host restore-check is enrolled for the probes",
				"ok   that bearer cannot register a session for another host (401 host_mismatch)",
				"ok   a scratch bearer bound to the sampled session's host is enrolled",
				"ok   a session presenting a generation the backup does not have gets no restored authority (409 lost, highest_generation=1)",
				"ok   a terminal generation 1 refuses a generation-zero retry with floor 3",
				"ok   a monitor whose cursor is ahead of the restored history gets a reset",
				"ok   the backup is unchanged",
			} {
				if !strings.Contains(rehearsal, want) {
					t.Fatalf("no %q in the rehearsal:\n%s", want, text)
				}
			}
			if tc.marked != strings.Contains(rehearsal, "runs on a new stream") {
				t.Fatalf("the rehearsal lost the snapshot's restore-marker state:\n%s", text)
			}
			if after, _ := os.ReadFile(src); !bytes.Equal(before, after) {
				t.Fatal("the backup was changed")
			}
		})
	}
}

// A compatibility destination keeps the owner bearer for every probe and says how to name an
// enforced one; no scratch bearer is enrolled.
func TestACompatibilityDestinationSaysHowToNameAnEnforcedOne(t *testing.T) {
	src := unmarkedBackup(t, true)
	credentials(t, src, true, true)
	markBackup(t, src)
	var out bytes.Buffer
	if err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), Options{HostTokenMarker: filepath.Join(t.TempDir(), "no-marker")}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	text := out.String()
	if !strings.Contains(text, "the destination runs in compatibility mode, where the 2 active copied credentials keep working. If it enforces host-bound credentials, pass --require-host-tokens or --host-token-marker") || strings.Contains(text, "scratch bearer") {
		t.Fatal(text)
	}
}

// A person can remove their own computer at any time. A backup from before that brings its token back
// on a hub in compatibility mode. A hub that enforces host tokens doesn't start with it at all.
func TestACopyWithPeoplesOwnComputersWarnsOfThem(t *testing.T) {
	src := unmarkedBackup(t, true)
	credentials(t, src, true, true)
	markBackup(t, src)
	const warning = "warn 1 of those credentials belong to computers that people added themselves (ADR 051). One that was removed after the backup works again."
	run := func(opts Options) string {
		var out bytes.Buffer
		if err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), opts, &out); (err != nil) != opts.RequireHostTokens {
			t.Fatalf("%v\n%s", err, out.String())
		}
		return out.String()
	}
	if text := run(Options{}); strings.Contains(text, "people added themselves") {
		t.Fatalf("the owner's own tokens are taken for a person's:\n%s", text)
	}
	execBackup(t, src, "INSERT INTO ConsoleAccount(id,username,login_key,password_hash,role,disabled,created_ms) VALUES('ca_1','Anna','anna','unused','member',0,1)")
	execBackup(t, src, "UPDATE HostToken SET owner_account_id='ca_1',label='Laptop' WHERE name='laptop'")
	if text := run(Options{}); !strings.Contains(text, "where the 2 active copied credentials keep working") || !strings.Contains(text, warning) {
		t.Fatal(text)
	}
	if text := run(Options{RequireHostTokens: true}); strings.Contains(text, "people added themselves") {
		t.Fatalf("an enforced hub refuses the copy, so nothing works again:\n%s", text)
	}
}

// Only a session whose host ID can be enrolled is sampled for restored authority. When none can,
// the check says so instead of probing with a credential an enforced hub would never issue.
func TestTheSampleIsASessionWhoseHostCanBeEnrolled(t *testing.T) {
	src := backup(t, true)
	execBackup(t, src, "UPDATE Execution SET host_id='Operator' WHERE state='active'")
	var out bytes.Buffer
	if err := Run(context.Background(), src, filepath.Join(t.TempDir(), "scratch"), Options{RequireHostTokens: true}, &out); err != nil {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if !strings.Contains(out.String(), "no session active at backup time has a host ID that can be enrolled for a host-bound credential (ADR 040), so restored authority is not tested") {
		t.Fatal(out.String())
	}
}

// Before migration 034 a snapshot saved no policy and bound no credential, so every active one
// counts as unbound; a snapshot without the credential table has none.
func TestSnapshotPolicyReadsOlderSchemas(t *testing.T) {
	src := backup(t, false)
	credentials(t, src, true, true)
	execBackup(t, src, "DROP TABLE HostTokenPolicy")
	db, _ := sql.Open("sqlite", src)
	rows, err := db.Query("SELECT name FROM sqlite_master WHERE type='index' AND tbl_name='HostToken' AND sql IS NOT NULL")
	if err != nil {
		t.Fatal(err)
	}
	var indexes []string
	for rows.Next() {
		var name string
		_ = rows.Scan(&name)
		indexes = append(indexes, name)
	}
	_ = rows.Close()
	_ = db.Close()
	for _, index := range indexes {
		execBackup(t, src, "DROP INDEX "+index)
	}
	execBackup(t, src, "ALTER TABLE HostToken DROP COLUMN host_id")
	if p, err := snapshotPolicy(src); err != nil || p != (policy{active: 2, unbound: 2}) {
		t.Fatalf("pre-034: %+v %v", p, err)
	}
	execBackup(t, src, "DROP TABLE HostToken")
	if p, err := snapshotPolicy(src); err != nil || p != (policy{}) {
		t.Fatalf("no credential table: %+v %v", p, err)
	}
}

// A snapshot whose credentials cannot be read, or whose policy cannot be prepared for an
// enforced rehearsal, is an error before any hub starts.
func TestUnreadableCredentialsOrPolicyStopTheCheck(t *testing.T) {
	src := backup(t, false)
	execBackup(t, src, "DROP TABLE HostTokenPolicy")
	var out bytes.Buffer
	if err := Run(context.Background(), src, filepath.Join(t.TempDir(), "s"), Options{RequireHostTokens: true}, &out); err == nil || !strings.Contains(err.Error(), "prepare the copy for an enforced hub") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	// A destination marker that is not exactly the marker never relaxes the floor; it stops the
	// check before scratch is touched.
	bad := filepath.Join(t.TempDir(), "host-tokens")
	if err := os.WriteFile(bad, []byte("enforced\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	untouched := filepath.Join(t.TempDir(), "untouched")
	if err := Run(context.Background(), src, untouched, Options{HostTokenMarker: bad}, &out); err == nil || !strings.Contains(err.Error(), "read the destination's host token marker") {
		t.Fatalf("%v\n%s", err, out.String())
	}
	if _, err := os.Stat(untouched); !os.IsNotExist(err) {
		t.Fatalf("scratch was created before the marker was read: %v", err)
	}
	other := backup(t, false)
	execBackup(t, other, "ALTER TABLE HostToken RENAME COLUMN revoked_ms TO gone_ms")
	if err := Run(context.Background(), other, filepath.Join(t.TempDir(), "s"), Options{}, &out); err == nil || !strings.Contains(err.Error(), "read the copy's credentials") {
		t.Fatalf("%v\n%s", err, out.String())
	}
}

package main

import (
	"context"
	"database/sql"
	"io"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

// serveOnce runs the hub on dir's database and token with args. The hub starts and stops at once.
func serveOnce(t *testing.T, dir string, args ...string) (logs string, err error) {
	t.Helper()
	for _, name := range []string{"HOME", "USERPROFILE", "AppData", "XDG_CONFIG_HOME"} {
		t.Setenv(name, dir)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	original := serveContext
	serveContext = func() (context.Context, context.CancelFunc) { return ctx, cancel }
	defer func() { serveContext = original }()
	args = append([]string{"serve", "--listen", "127.0.0.1:0", "--db", filepath.Join(dir, "hub.db"), "--token-file", filepath.Join(dir, "hub.token")}, args...)
	_, logs = capture(t, func() { err = run(args) })
	return logs, err
}

func noteSQL(t *testing.T, dir, statement string) {
	t.Helper()
	db, err := sql.Open("sqlite", filepath.Join(dir, "hub.db"))
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err = db.Exec(statement); err != nil {
		t.Fatal(err)
	}
}

// A limit that is out of range or has no effect is refused before the hub makes its database and token.
func TestServeRefusesNoteLimitsBeforeItCreatesAnything(t *testing.T) {
	for _, tc := range []struct {
		name, want string
		args       []string
	}{
		{"no days", "from 1 to 30", []string{"--notes", "--notes-days", "0"}},
		{"too many days", "from 1 to 30", []string{"--notes", "--notes-days", "31"}},
		{"days in words", "from 1 to 30", []string{"--notes", "--notes-days", "week"}},
		{"no versions", "from 1 to 100", []string{"--notes", "--notes-versions", "0"}},
		{"too many versions", "from 1 to 100", []string{"--notes", "--notes-versions", "101"}},
		{"days without notes", "--notes-days needs --notes", []string{"--notes-days", "30"}},
		{"versions without notes", "--notes-versions needs --notes", []string{"--notes-versions", "1"}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := serveOnce(t, dir, tc.args...); err == nil || !strings.Contains(err.Error(), tc.want) {
				t.Errorf("serve %v returned %v, want %q", tc.args, err, tc.want)
			}
			if made, err := os.ReadDir(dir); err != nil || len(made) != 0 {
				t.Errorf("serve %v left %v, %v", tc.args, made, err)
			}
		})
	}
}

// The hub stores the limits. A start without a switch for one of them keeps it, and a start without
// --notes changes nothing.
func TestServeStoresTheLimitsThatItsSwitchesAskFor(t *testing.T) {
	dir := t.TempDir()
	for _, start := range []struct {
		args []string
		want store.NoteLimits
	}{
		{nil, store.NoteLimits{Days: 30, Versions: 100}},
		{[]string{"--notes", "--notes-days", "1", "--notes-versions", "100"}, store.NoteLimits{Days: 1, Versions: 100}},
		{[]string{"--notes", "--notes-versions", "1"}, store.NoteLimits{Days: 1, Versions: 1}},
		{[]string{"--notes", "--notes-days", "30"}, store.NoteLimits{Days: 30, Versions: 1}},
		{[]string{"--notes"}, store.NoteLimits{Days: 30, Versions: 1}},
		{nil, store.NoteLimits{Days: 30, Versions: 1}},
	} {
		logs, err := serveOnce(t, dir, start.args...)
		if err != nil || strings.Contains(logs, "Iris: notes keep") {
			t.Fatalf("serve %v returned %v\n%s", start.args, err, logs)
		}
		s, err := store.Open(filepath.Join(dir, "hub.db"), nil)
		if err != nil {
			t.Fatal(err)
		}
		kept, err := s.EnableNotes(t.Context(), store.NoteLimits{})
		if closed := s.Close(); err != nil || closed != nil || kept != start.want {
			t.Fatalf("after serve %v the hub keeps %+v, %v, %v, want %+v", start.args, kept, err, closed, start.want)
		}
	}
}

// A limit can have to wait for the cleanup of the last change or for the recovery after a restore. The
// hub says what it keeps meanwhile and starts all the same.
func TestServeStartsWhileALimitHasToWait(t *testing.T) {
	for _, tc := range []struct{ name, state, keeps string }{
		{"a cleanup", "count_pending=1", "7 days and 50 versions"},
		{"a recovery", "recovery_pending=1", "30 days and 50 versions"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			if _, err := serveOnce(t, dir); err != nil {
				t.Fatal(err)
			}
			noteSQL(t, dir, "UPDATE NotePolicy SET recent_limit=50,count_generation=count_generation+1,"+tc.state)
			logs, err := serveOnce(t, dir, "--notes", "--notes-days", "7", "--notes-versions", "20")
			if err != nil || !strings.Contains(logs, "Iris: notes keep "+tc.keeps+" for now. ") || !strings.Contains(logs, "Iris listening on ") {
				t.Fatalf("serve returned %v\n%s", err, logs)
			}
		})
	}
}

// A hub that was asked for notes and can't keep them doesn't start as if it did.
func TestServeStopsWhenItCannotTurnNotesOn(t *testing.T) {
	dir := t.TempDir()
	if _, err := serveOnce(t, dir); err != nil {
		t.Fatal(err)
	}
	noteSQL(t, dir, "CREATE TRIGGER fixed BEFORE UPDATE OF age_days ON NotePolicy BEGIN SELECT RAISE(ABORT,'fixed'); END")
	logs, err := serveOnce(t, dir, "--notes", "--notes-days", "7")
	if err == nil || !strings.Contains(err.Error(), "turn on notes: ") || strings.Contains(logs, "Iris listening on ") {
		t.Fatalf("serve returned %v\n%s", err, logs)
	}
}

// One state in the store says whether notes are on, and only --notes sets it.
func TestOnlyTheSwitchTurnsNotesOn(t *testing.T) {
	for _, on := range []bool{false, true} {
		s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
		if err != nil {
			t.Fatal(err)
		}
		if err := (&noteFlags{on: on}).enable(t.Context(), s, io.Discard); err != nil || s.NotesEnabled() != on {
			t.Errorf("--notes=%t: notes are on: %t, %v", on, s.NotesEnabled(), err)
		}
		if err := s.Close(); err != nil {
			t.Error(err)
		}
	}
}

package store

import (
	"context"
	"errors"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

// A process exit skips both Store.Close and the deferred rollback. On restart
// with an earlier clock, only the last committed day can decide what expired.
func TestNoteRetentionAfterProcessExit(t *testing.T) {
	// The second version starts exactly at the cutoff that maintenance will install.
	boundary := time.Date(2026, time.December, 8, 0, 0, 0, 0, time.UTC)
	const (
		beforeCommit = 91
		afterCommit  = 92
	)
	if phase := os.Getenv("IRIS_NOTE_CRASH_PHASE"); phase != "" {
		if phase != "before" && phase != "after" {
			t.Fatalf("unknown crash phase %q", phase)
		}
		// The child must create its own directory. Never open an existing database.
		dir := os.Getenv("IRIS_NOTE_CRASH_DIR")
		if err := os.Mkdir(dir, 0o700); err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "hub.db")
		if err := os.WriteFile(file, templateDB, 0o600); err != nil {
			t.Fatal(err)
		}
		clock := &fakeClock{wall: boundary.Add(-time.Hour)}
		s, err := Open(file, clock)
		if err != nil {
			t.Fatal(err)
		}
		checkNoteLimits(t, s, NoteLimits{Days: 1}, NoteLimits{Days: 1, Versions: 100})
		account := newSessionAccount(t, s, "reader", "operator")
		ctx := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, account))
		page := callNote(t, s, ctx, "preferences/list", NoteRequest{})
		first := callNote(t, s, ctx, "preferences/record", NoteRequest{
			Name: "language", Text: "en", Stream: s.stream, CreationGeneration: page["creation_generation"].(string),
		})
		clock.advance(time.Hour)
		if err := s.advanceNotesAutomatically(t.Context()); err != nil {
			t.Fatal(err)
		}
		callNote(t, s, ctx, "preferences/record", NoteRequest{
			Stream: s.stream, NoteID: first["note_id"].(string), ExpectedHead: 1, Text: "pl",
		})
		checkNoteCrashHistory(t, s, ctx, boundary, false)

		clock.advance(24 * time.Hour)
		ctx = WithAuthorization(t.Context(), consoleTestPrincipal(t, s, account))
		refuseNote(t, s, ctx, "preferences/read", NoteRequest{Name: "language"}, "temporarily_unavailable")
		if phase == "before" {
			// Run the writer step of advanceNotesAutomatically, but exit while
			// the new day and cutoff are still visible only inside the transaction.
			err := s.transact(t.Context(), "notes_advance_day", func(tx *transaction) error {
				moved, err := tx.advanceNoteDay(nil)
				if err != nil || !moved {
					t.Fatalf("advance before exit: %v, %v", moved, err)
				}
				p, err := tx.notePolicy()
				if err != nil || p.cutoffMS != boundary.UnixMilli() || p.dayMS != boundary.UnixMilli()+noteDayMS {
					t.Fatalf("staged day %d and cutoff %d, %v", p.dayMS, p.cutoffMS, err)
				}
				os.Exit(beforeCommit)
				return nil
			})
			t.Fatalf("did not exit in the transaction: %v", err)
		}
		if err := s.advanceNotesAutomatically(t.Context()); err != nil {
			t.Fatal(err)
		}
		checkNoteCrashHistory(t, s, ctx, boundary, true)
		os.Exit(afterCommit)
	}

	exe, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	for _, tc := range []struct {
		phase    string
		exitCode int
	}{{"before", beforeCommit}, {"after", afterCommit}} {
		t.Run(tc.phase, func(t *testing.T) {
			dir := filepath.Join(t.TempDir(), "retention")
			ctx, cancel := context.WithTimeout(t.Context(), time.Minute)
			defer cancel()
			cmd := exec.CommandContext(ctx, exe, "-test.run=^TestNoteRetentionAfterProcessExit$")
			cmd.Env = append(os.Environ(), "IRIS_NOTE_CRASH_DIR="+dir, "IRIS_NOTE_CRASH_PHASE="+tc.phase)
			output, err := cmd.CombinedOutput()
			var exit *exec.ExitError
			if !errors.As(err, &exit) || exit.ExitCode() != tc.exitCode {
				t.Fatalf("wanted exit %d: %v\n%s", tc.exitCode, err, output)
			}

			// Put the clock back 22 hours in both cases. Read before and after
			// the next maintenance pass so that neither can undo an expiry.
			s, err := Open(filepath.Join(dir, "hub.db"), &fakeClock{wall: boundary.Add(2 * time.Hour)})
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = s.Close() }()
			checkNoteLimits(t, s, NoteLimits{}, NoteLimits{Days: 1, Versions: 100})
			account, err := s.LookupConsoleAccount(t.Context(), "reader")
			if err != nil {
				t.Fatal(err)
			}
			reader := WithAuthorization(t.Context(), consoleTestPrincipal(t, s, account))
			checkNoteCrashHistory(t, s, reader, boundary, tc.exitCode == afterCommit)
			if err := s.advanceNotesAutomatically(t.Context()); err != nil {
				t.Fatal(err)
			}
			checkNoteCrashHistory(t, s, reader, boundary, tc.exitCode == afterCommit)
		})
	}
}

func checkNoteCrashHistory(t *testing.T, s *Store, ctx context.Context, boundary time.Time, expired bool) {
	t.Helper()
	at := boundary.UnixMilli()
	floor := at - noteDayMS
	if expired {
		floor = at
	}
	if p := maintenancePolicy(t, s); p.cutoffMS != floor || p.dayMS != floor+noteDayMS {
		t.Fatalf("committed day %d and cutoff %d, want %d and %d", p.dayMS, p.cutoffMS, floor+noteDayMS, floor)
	}
	for _, q := range [][2]int64{{at - 1, at - 1}, {at - 1, at}, {at, at - 1}, {at, at}} {
		r := NoteRequest{Name: "language", ValidAt: noteTime(q[0]), RecordedAt: noteTime(q[1])}
		old := min(q[0], q[1]) < at
		if expired && old {
			e := refuseNote(t, s, ctx, "preferences/read", r, "history_expired")
			if e.Details.(map[string]any)["earliest"] != noteTime(at) {
				t.Fatalf("wrong boundary for %v: %+v", q, e)
			}
			continue
		}
		got := callNote(t, s, ctx, "preferences/read", r)
		want := "pl"
		if old {
			want = "en"
		}
		if got["earliest"] != noteTime(floor) || got["head_sequence"] != int64(2) || got["state"] != "fact" || got["untrusted_data"].(map[string]any)["text"] != want {
			t.Fatalf("at %v want %q at floor %s, got %+v", q, want, noteTime(floor), got)
		}
	}
}

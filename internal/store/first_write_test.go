package store

import (
	"encoding/binary"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
)

// journalHeader is the start of a rollback journal for a database that had pages pages.
func journalHeader(pages uint32) string {
	header := make([]byte, 512)
	copy(header, "\xd9\xd5\x05\xf9\x20\xa1\x63\xd7")
	binary.BigEndian.PutUint32(header[16:], pages)
	binary.BigEndian.PutUint32(header[20:], 512)
	binary.BigEndian.PutUint32(header[24:], 4096)
	return string(header)
}

// unsyncedJournalHeader is the same before SQLite knows that the journal is on the disk.
func unsyncedJournalHeader(pages uint32) string {
	return strings.Repeat("\x00", 8) + journalHeader(pages)[8:]
}

// A hub that is stopped during the first write of its new database leaves this. It could never start
// again, and iris setup couldn't repair it.
func TestANewDatabaseWhoseFirstWriteBrokeOffOpens(t *testing.T) {
	made := filepath.Join(t.TempDir(), "made.db")
	db, err := openSQLite("sqlite", sqlitefile.URI(made), 1)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := db.Exec("PRAGMA journal_mode=WAL"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	page, err := os.ReadFile(made)
	if err != nil || len(page) != 4096 {
		t.Fatalf("the first write made %d bytes: %v", len(page), err)
	}
	for name, c := range map[string]struct {
		database, journal string
		emptyWAL          bool
	}{
		"journal not synced": {database: "", journal: unsyncedJournalHeader(0)},
		"journal synced":     {database: "", journal: journalHeader(0)},
		"partial first page": {database: "SQLite format 3\x00" + strings.Repeat("\xff", 512), journal: journalHeader(0)},
		"first page written": {database: string(page), journal: journalHeader(0)},
		"empty wal created":  {database: string(page), journal: journalHeader(0), emptyWAL: true},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.db")
			writeFiles(t, path, c.database, c.journal)
			if c.emptyWAL {
				if err := os.WriteFile(path+"-wal", nil, 0600); err != nil {
					t.Fatal(err)
				}
			}
			s, err := Open(path, nil)
			if err != nil {
				t.Fatal(err)
			}
			if err := s.Close(); err != nil {
				t.Fatal(err)
			}
			if info, err := os.Lstat(path + "-journal"); !errors.Is(err, os.ErrNotExist) && (err != nil || info.Size() != 0) {
				t.Fatalf("the journal is still there: %v, %v", info, err)
			}
		})
	}
}

func TestAnyOtherRollbackJournalStillRefusesTheDatabase(t *testing.T) {
	for name, c := range map[string]struct{ database, journal string }{
		"a database that had pages":  {"", journalHeader(3)},
		"a database with content":    {strings.Repeat("\x00", 4097), journalHeader(0)},
		"unsynced, had pages":        {"", unsyncedJournalHeader(3)},
		"unsynced, one page":         {string(make([]byte, 4096)), unsyncedJournalHeader(0)},
		"unknown start":              {"", "x" + journalHeader(0)[1:]},
		"not a journal":              {"", strings.Repeat("\x00", 512)},
		"a journal without a header": {"", journalHeader(0)[:27]},
	} {
		t.Run(name, func(t *testing.T) {
			path := filepath.Join(t.TempDir(), "hub.db")
			writeFiles(t, path, c.database, c.journal)
			if s, err := Open(path, nil); err == nil {
				_ = s.Close()
				t.Fatal("the database opened")
			} else if !strings.Contains(err.Error(), "nonempty rollback journal") {
				t.Fatal(err)
			}
			for file, want := range map[string]string{path: c.database, path + "-journal": c.journal} {
				if raw, err := os.ReadFile(file); err != nil || string(raw) != want {
					t.Errorf("the refused start changed %s: %v", filepath.Base(file), err)
				}
			}
		})
	}
}

func writeFiles(t *testing.T, path, database, journal string) {
	t.Helper()
	if err := errors.Join(os.WriteFile(path, []byte(database), 0600), os.WriteFile(path+"-journal", []byte(journal), 0600)); err != nil {
		t.Fatal(err)
	}
}

// Until its first checkpoint a database has one page, and all its content is in the write-ahead log.
func TestAReturnedFirstJournalDoesNotEmptyAYoungDatabase(t *testing.T) {
	path, copied := filepath.Join(t.TempDir(), "hub.db"), filepath.Join(t.TempDir(), "hub.db")
	db, err := openSQLite("sqlite", sqlitefile.URI(path), 1, "PRAGMA journal_mode=WAL")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("CREATE TABLE Young(id INTEGER); INSERT INTO Young VALUES(1),(2),(3)"); err != nil {
		t.Fatal(err)
	}
	content := map[string]string{"-journal": journalHeader(0)}
	for _, suffix := range []string{"", "-wal"} {
		raw, err := os.ReadFile(path + suffix)
		if err != nil || len(raw) == 0 {
			t.Fatalf("read %q: %d bytes, %v", suffix, len(raw), err)
		}
		content[suffix] = string(raw)
	}
	if len(content[""]) != 4096 {
		t.Fatalf("the young database has %d bytes", len(content[""]))
	}
	for suffix, raw := range content {
		if err := os.WriteFile(copied+suffix, []byte(raw), 0600); err != nil {
			t.Fatal(err)
		}
	}
	if s, err := Open(copied, nil); err == nil {
		_ = s.Close()
		t.Fatal("the database opened")
	} else if !strings.Contains(err.Error(), "nonempty rollback journal") {
		t.Fatal(err)
	}
	for suffix, want := range content {
		if raw, err := os.ReadFile(copied + suffix); err != nil || string(raw) != want {
			t.Errorf("the refused start changed %q: %v", suffix, err)
		}
	}
}

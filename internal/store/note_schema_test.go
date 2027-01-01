package store

import (
	"database/sql"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

// A 2.0 database already has parents and a stable stream. Neither the upgrade
// nor adding new parents may reset an existing scope's creation generation.
func TestNoteScopeUpgrade(t *testing.T) {
	file := filepath.Join(t.TempDir(), "upgrade.db")
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	schemaThrough54(t, db)
	if _, err := db.Exec(`INSERT INTO Meta VALUES(1,'original',5);
 INSERT INTO Repository(id,root_commit) VALUES('r','root');
 INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','ann','ann','unused',1)`); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	copyPath := filepath.Join(t.TempDir(), "copy.db")
	copyFile(t, file, copyPath)
	day := time.Date(2027, 1, 1, 0, 0, 0, 0, time.UTC)
	c := &fakeClock{wall: day.Add(23 * time.Hour).In(time.FixedZone("east", 7200))}
	s, err := Open(file, c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	if s.stream != "original" || s.Restored() || count(t, s, `SELECT COUNT(*) FROM NotePolicy p JOIN NoteStream n USING(id)
 WHERE stream_id='original' AND committed_day_ms=? AND age_cutoff_ms=? AND age_days=30 AND recent_limit=100 AND recovery_pending=0`,
		day.UnixMilli(), day.AddDate(0, 0, -30).UnixMilli()) != 1 {
		t.Fatal("upgrade changed the stream or initialized policy outside its UTC day")
	}
	before := noteScopeState(t, s.db)
	if before.isolated || before.private || !before.read || !before.update || before.review || before.repoGen == "" || before.accountGen == "" || before.repoGen == before.accountGen {
		t.Fatalf("bad initial state %+v", before)
	}
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r2','root')`,
		`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a2','bob','bob','unused',1)`)
	if count(t, s, `SELECT count(DISTINCT generation) FROM RepositoryNoteScope WHERE repository_id IN ('r','r2')`) != 2 ||
		count(t, s, `SELECT count(DISTINCT generation) FROM AccountNoteScope WHERE account_id IN ('a','a2')`) != 2 {
		t.Fatal("new parents did not get independent scope generations")
	}
	if after := noteScopeState(t, restart(t, s, file, c).db); after != before {
		t.Fatalf("scope changed during a normal restart: %+v -> %+v", before, after)
	}

	// Offline preparation migrates before the first start. It must bind the
	// original stream first, leaving the marker for actual startup.
	if err := MarkRestoredWithHostTokens(t.Context(), copyPath, c.Now()); err != nil {
		t.Fatal(err)
	}
	prepared := readFileState(t, copyPath)
	if prepared.stream != "original" || prepared.version != latestVersion || prepared.markers != 1 {
		t.Fatalf("unexpected preparation %+v", prepared)
	}
	copied, err := OpenWithHostTokens(copyPath, c, copyPath+".enforced", true)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = copied.Close() }()
	if after := noteScopeState(t, copied.db); !copied.Restored() || after.stream == prepared.stream || !after.isolated || !after.private || !after.paused || !after.review {
		t.Fatalf("prepared restore skipped isolation: %+v", after)
	}
}

type noteState struct {
	stream, repoGen, accountGen                     string
	isolated, private, read, update, review, paused bool
	day, cutoff                                     int64
}

func noteScopeState(t *testing.T, db *sql.DB) noteState {
	t.Helper()
	var x noteState
	if err := db.QueryRow(`SELECT n.stream_id,r.generation,a.generation,r.isolated,a.isolated,
 r.mcp_read,r.mcp_update,r.sharing_review,p.recovery_pending,p.committed_day_ms,p.age_cutoff_ms
 FROM NoteStream n JOIN Meta m USING(id,stream_id) JOIN NotePolicy p USING(id),
 RepositoryNoteScope r, AccountNoteScope a WHERE r.repository_id='r' AND a.account_id='a'`).Scan(
		&x.stream, &x.repoGen, &x.accountGen, &x.isolated, &x.private, &x.read, &x.update, &x.review, &x.paused, &x.day, &x.cutoff); err != nil {
		t.Fatal(err)
	}
	return x
}

func TestNoteIsolationPreservesContentAndPendingWork(t *testing.T) {
	for _, reason := range []string{"marked", "missing", "stale", "missing epoch", "future epoch", "invalid epoch", "intervening boot", "older hub restored"} {
		t.Run(reason, func(t *testing.T) {
			s, c, file := testStore(t)
			execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root')`,
				`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','ann','ann','unused',1)`,
				`INSERT INTO ScopedNote(id,repository_id,account_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 VALUES('task','r',NULL,'handoff','same',2,20,7),('pref',NULL,'a','preference','same',1,10,7)`,
				`INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id)
 VALUES('task',1,10,10,'project','person','a'),('task',2,20,20,NULL,'person','a'),('pref',1,10,10,'personal','person','a')`,
				`UPDATE RepositoryNoteScope SET pending='retire' WHERE repository_id='r'`,
				`UPDATE AccountNoteScope SET pending='purge' WHERE account_id='a'`,
				`UPDATE NotePolicy SET count_generation=3,count_pending=1,recent_limit=12`)
			before := noteScopeState(t, s.db)
			if before.paused || before.isolated || before.private {
				t.Fatalf("fresh store started in recovery: %+v", before)
			}
			switch reason {
			case "marked":
				execAll(t, s, `INSERT INTO RestoreMarker VALUES(1,100)`)
			case "missing":
				execAll(t, s, `DELETE FROM NoteStream`)
			case "stale":
				execAll(t, s, `UPDATE NoteStream SET stream_id='previous'`)
			case "missing epoch":
				execAll(t, s, `DELETE FROM FeatureEpoch WHERE feature='notes'`)
			case "future epoch":
				execAll(t, s, `UPDATE FeatureEpoch SET boot_epoch=boot_epoch+1 WHERE feature='notes'`)
			case "invalid epoch":
				execAll(t, s, `UPDATE FeatureEpoch SET boot_epoch=-1 WHERE feature='notes'`)
			case "intervening boot":
				execAll(t, s, `UPDATE Meta SET boot_epoch=boot_epoch+1`)
			case "older hub restored":
				execAll(t, s, `UPDATE Meta SET boot_epoch=boot_epoch+1`, `UPDATE NoteStream SET stream_id='previous'`)
			}
			c.advance(48 * time.Hour)
			s = restart(t, s, file, c)
			after := noteScopeState(t, s.db)
			isolate := reason != "intervening boot"
			if s.Restored() != (reason == "marked") || (after.stream != before.stream) != s.Restored() ||
				after.paused != isolate || after.isolated != isolate || after.private != isolate || after.read || after.update || !after.review ||
				after.repoGen == before.repoGen || after.accountGen == before.accountGen || after.day != before.day || after.cutoff != before.cutoff {
				t.Fatalf("wrong clock, sharing or recovery state: %+v -> %+v", before, after)
			}
			if count(t, s, `SELECT COUNT(*) FROM NoteRevision WHERE (note_id='task' AND (body='project' OR (sequence=2 AND body IS NULL))) OR (note_id='pref' AND body='personal')`) != 3 ||
				count(t, s, `SELECT COUNT(*) FROM ScopedNote WHERE floor_ms=7`) != 2 ||
				count(t, s, `SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id='r' AND pending='retire'`) != 1 ||
				count(t, s, `SELECT COUNT(*) FROM AccountNoteScope WHERE account_id='a' AND pending='purge'`) != 1 ||
				count(t, s, `SELECT COUNT(*) FROM NotePolicy WHERE count_generation=3 AND count_pending=1 AND recent_limit=12`) != 1 {
				t.Fatal("recovery discarded work or note history")
			}
			if again := noteScopeState(t, restart(t, s, file, c).db); again != after {
				t.Fatalf("restart changed isolated state: %+v -> %+v", after, again)
			}
		})
	}
}

func TestNoteInterveningBootPreservesIsolation(t *testing.T) {
	s, c, file := testStore(t)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root')`,
		`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','ann','ann','unused',1)`,
		`INSERT INTO RestoreMarker VALUES(1,100)`)
	s = restart(t, s, file, c)
	before := noteScopeState(t, s.db)
	execAll(t, s, `UPDATE Meta SET boot_epoch=boot_epoch+1`)
	after := noteScopeState(t, restart(t, s, file, c).db)
	if !after.paused || !after.isolated || !after.private || after.read || after.update || !after.review ||
		after.stream != before.stream || after.repoGen == before.repoGen || after.accountGen == before.accountGen {
		t.Fatalf("older hub changed the recovery requirements: %+v -> %+v", before, after)
	}
}

func TestNoteCountTighteningSurvivesRestore(t *testing.T) {
	s, c, file := testStore(t)
	execAll(t, s,
		"UPDATE NotePolicy SET recent_limit=2,count_generation=1",
		"UPDATE NotePolicy SET recent_limit=100",
		"UPDATE NotePolicy SET recent_limit=1,count_generation=2",
		"UPDATE NotePolicy SET recent_limit=100",
		"UPDATE NotePolicy SET recent_limit=2,count_generation=3,count_pending=1",
		"INSERT INTO RestoreMarker VALUES(1,100)")
	s = restart(t, s, file, c)
	if !s.Restored() || count(t, s, "SELECT count(*) FROM NotePolicy WHERE recovery_pending AND count_pending AND count_generation=3") != 1 {
		t.Fatal("restore lost the pending count change")
	}
	for _, update := range []string{"recent_limit=1", "count_generation=2"} {
		if _, err := s.db.Exec("UPDATE NotePolicy SET " + update); err == nil || !strings.Contains(err.Error(), "invalid note count generation") {
			t.Fatalf("accepted a stale generation for %s or returned the wrong error: %v", update, err)
		}
	}
	if count(t, s, "SELECT count(*) FROM NoteCountLimit") != 2 ||
		count(t, s, "SELECT count(*) FROM NoteCountLimit WHERE recent_limit=2 AND count_generation=3") != 1 ||
		count(t, s, "SELECT count(*) FROM NoteCountLimit WHERE recent_limit=1 AND count_generation=2") != 1 {
		t.Fatal("restore must keep the latest tightening for each distinct limit")
	}
}

func TestNoteRebindFailureIsAtomic(t *testing.T) {
	s, c, file := testStore(t)
	execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root')`,
		`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','ann','ann','unused',1)`,
		`INSERT INTO ScopedNote(id,repository_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 VALUES('nt_1','r','handoff','release',3,20,7)`,
		`INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id)
 VALUES('nt_1',3,20,20,'checkpoint','person','a')`,
		`UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id='r'`,
		`CREATE TRIGGER fail_binding BEFORE INSERT ON NoteStream BEGIN SELECT RAISE(ABORT,'binding failed'); END`)
	checkContent := func(db *sql.DB) {
		t.Helper()
		var ok bool
		if err := db.QueryRow(`SELECT EXISTS(SELECT 1 FROM ScopedNote n JOIN NoteRevision v ON n.id=v.note_id
 JOIN RepositoryNoteScope r USING(repository_id) WHERE n.id='nt_1' AND n.floor_ms=7 AND n.head_sequence=3
 AND v.sequence=3 AND v.body='checkpoint' AND r.pending='purge')
 AND EXISTS(SELECT 1 FROM FeatureEpoch f JOIN Meta m USING(boot_epoch) WHERE f.feature='notes')`).Scan(&ok); err != nil || !ok {
			t.Fatalf("recovery lost content, pending work or boot binding: %v", err)
		}
	}
	before := noteScopeState(t, s.db)
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	mark(t, file)
	stopped := readFileState(t, file)
	if opened, err := Open(file, c); err == nil {
		_ = opened.Close()
		t.Fatal("startup succeeded without rebinding")
	} else if !strings.Contains(err.Error(), "binding failed") {
		t.Fatal(err)
	}
	if after := readFileState(t, file); after != stopped {
		t.Fatalf("failure consumed marker or changed stream: %+v -> %+v", stopped, after)
	}
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	if state := noteScopeState(t, db); state != before {
		t.Fatalf("partial recovery committed: %+v -> %+v", before, state)
	}
	checkContent(db)
	if _, err := db.Exec("DROP TRIGGER fail_binding"); err != nil {
		t.Fatal(err)
	}
	if err := db.Close(); err != nil {
		t.Fatal(err)
	}
	retry, err := Open(file, c)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = retry.Close() }()
	checkContent(retry.db)
	after := noteScopeState(t, retry.db)
	if after.stream == before.stream || !retry.Restored() || !after.isolated || !after.private ||
		after.repoGen == before.repoGen || after.accountGen == before.accountGen || count(t, retry, "SELECT count(*) FROM RestoreMarker") != 0 {
		t.Fatal("retry failed to recover the original marker")
	}
}

func TestMissingNotePolicyStopsStartup(t *testing.T) {
	s, c, file := testStore(t)
	execAll(t, s, "DELETE FROM NotePolicy")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	if opened, err := Open(file, c); err == nil {
		_ = opened.Close()
		t.Fatal("startup silently reset the durable retention policy")
	}
}

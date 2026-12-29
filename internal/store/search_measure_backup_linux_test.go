//go:build linux

package store

import (
	"context"
	"database/sql"
	"errors"
	"io"
	"os"
	"time"

	"github.com/mateusz-klatt/iris/internal/sqlitefile"
	"golang.org/x/sys/unix"
)

// SQLite never opens the input, even read-only. Validate the restore marker
// in the private copy before letting Store.Open perform its usual writes.
func cloneSearchBackup(ctx context.Context, path string) error {
	src := os.NewFile(4, "offline")
	if src == nil {
		return errors.New("missing input")
	}
	defer func() { _ = src.Close() }()
	st, err := src.Stat()
	if err != nil {
		return err
	}
	var disk unix.Statfs_t
	if err = unix.Statfs(os.TempDir(), &disk); err != nil {
		return err
	}
	if disk.Bavail*uint64(disk.Bsize) < uint64(st.Size())*4+(128<<20) {
		return errors.New("insufficient scratch space")
	}
	dst, err := os.OpenFile(path, os.O_CREATE|os.O_EXCL|os.O_WRONLY, 0600)
	if err != nil {
		return err
	}
	n, err := io.Copy(dst, io.LimitReader(src, st.Size()+1))
	if closeErr := dst.Close(); err != nil || closeErr != nil || n != st.Size() {
		return errors.New("incomplete backup copy")
	}
	db, err := sql.Open("sqlite", sqlitefile.URI(path)+"?mode=ro&immutable=1")
	if err != nil {
		return err
	}
	defer func() { _ = db.Close() }()
	var valid bool
	if err = db.QueryRowContext(ctx, `SELECT EXISTS(SELECT 1 FROM RestoreMarker WHERE id=1) AND
 (SELECT user_version FROM pragma_user_version) IN (51,52)`).Scan(&valid); err != nil {
		return err
	}
	if !valid {
		return errors.New("not an offline Iris backup")
	}
	return nil
}

// Remove two messages from the *private clone*, one near the start and
// one in the middle. Skip votes. Older deliveries may already be acked.
func measureGaps(ctx context.Context, s *Store) error {
	return s.transact(ctx, "test_write", func(t *transaction) error {
		for _, offset := range []string{"0", "(SELECT count(*)/2 FROM Message)"} {
			var id string
			if err := t.row(`SELECT id FROM Message WHERE rowid>=
    (SELECT rowid FROM Message ORDER BY rowid LIMIT 1 OFFSET ` + offset + `)
    AND NOT EXISTS(SELECT 1 FROM Vote WHERE message_id=Message.id)
    ORDER BY rowid LIMIT 1`).Scan(&id); err != nil {
				return err
			}
			if err := measureUnindex(t, id); err != nil {
				return err
			}
			for _, q := range []string{
				"DELETE FROM Ack WHERE delivery_id IN (SELECT id FROM Delivery WHERE message_id=?)",
				"DELETE FROM Delivery WHERE message_id=?",
				"DELETE FROM PersonDelivery WHERE message_id=?",
				"DELETE FROM Message WHERE id=?",
			} {
				if _, err := t.exec(q, id); err != nil {
					return err
				}
			}
		}
		return nil
	})
}

func measureIndexHealth(ctx context.Context, db *sql.DB) error {
	var status string
	if err := db.QueryRowContext(ctx, "PRAGMA integrity_check").Scan(&status); err != nil {
		return err
	}
	if status != "ok" {
		return errors.New("integrity check failed")
	}
	// Only the shared index has *all* external rows. Rank 1 would incorrectly
	// demand every message in every repository's partial index.
	if _, err := db.ExecContext(ctx, "INSERT INTO MessageSearch(MessageSearch,rank) VALUES('integrity-check',1)"); err != nil {
		return err
	}
	for _, n := range []int{1, 2, 3, 4} {
		table := measureFTS(n)
		if _, err := db.ExecContext(ctx, "INSERT INTO "+table+"("+table+") VALUES('integrity-check')"); err != nil {
			return err
		}
	}
	return nil
}

func measureVacuum(ctx context.Context, s *Store, path, dest string) (map[string]int64, error) {
	r := map[string]int64{}
	if err := measureIndexHealth(ctx, s.db); err != nil {
		return r, err
	}
	r["before_checks"] = 6
	start := time.Now()
	if _, err := s.db.ExecContext(ctx, "VACUUM INTO ?", dest); err != nil {
		return r, err
	}
	r["vacuum_ms"] = time.Since(start).Milliseconds()
	db, err := openSQLite(s.driverName, sqlitefile.URI(dest), 1, "PRAGMA temp_store=MEMORY")
	if err != nil {
		return r, err
	}
	defer func() { _ = db.Close() }()
	// Attach the main scratch database to the copy to compare the mapping
	// in SQL. This never attaches the operator's backup.
	if _, err = db.ExecContext(ctx, "ATTACH DATABASE ? AS original", sqlitefile.URI(path)+"?mode=ro"); err != nil {
		return r, err
	}
	var before, after, shifted int64
	if err = db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM original.Message),
 (SELECT count(*) FROM main.Message),count(*) FROM original.Message AS a
 LEFT JOIN main.Message AS b ON a.id=b.id WHERE a.rowid IS NOT b.rowid`).Scan(&before, &after, &shifted); err != nil {
		return r, err
	}
	r["before"], r["after"], r["changed_rowids"] = before, after, shifted
	if _, err = db.ExecContext(ctx, "DETACH DATABASE original"); err != nil {
		return r, err
	}
	// A sentinel inserted by the four-repository write series must match
	// the same content row in all five indexes.
	const term = "measurefanoutb00000001"
	var wrong int64
	for _, table := range []string{"MessageSearch", measureFTS(1), measureFTS(2), measureFTS(3), measureFTS(4)} {
		var matches, correct int
		if err = db.QueryRowContext(ctx, `SELECT count(*),count(m.id) FROM `+table+` AS f
    LEFT JOIN Message m ON m.rowid=f.rowid AND m.id=? WHERE `+table+` MATCH ?`, term, term).Scan(&matches, &correct); err != nil {
			return r, err
		}
		if matches != 1 || correct != 1 {
			wrong++
		}
	}
	r["wrong_matches"] = wrong
	if err = measureIndexHealth(ctx, db); err != nil {
		return r, err
	}
	r["after_checks"] = 6
	if before != after || shifted != 0 || wrong != 0 {
		return r, errors.New("backup did not preserve posting identity")
	}
	return r, nil
}

func searchBackupChecks(ctx context.Context, s *Store, path string) (any, error) {
	out := map[string]any{}
	for _, phase := range []string{"baseline", "gaps"} {
		if phase == "gaps" {
			if err := measureGaps(ctx, s); err != nil {
				return out, err
			}
		}
		dest := path + ".vacuum"
		result, err := measureVacuum(ctx, s, path, dest)
		out[phase] = result
		if err != nil {
			return out, err
		}
		if err = os.Remove(dest); err != nil {
			return out, err
		}
	}
	return out, nil
}

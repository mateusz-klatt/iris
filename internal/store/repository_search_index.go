package store

import (
	"context"
	"database/sql"
	"errors"
	"strconv"
)

// The synthetic matrix in #676 measured the writer hold for batches of 250.
const repositorySearchBatchSize = 250

// SQLite does not bind identifiers, so only the internal numeric catalog ID
// forms a table or view name. Repository names do not become SQL.
func repositorySearchNames(id int64) (table, view string) {
	suffix := strconv.FormatInt(id, 10)
	return "repository_search_" + suffix, "repository_search_content_" + suffix
}

// buildRepositorySearchBatch builds at most one batch on the existing writer.
// The console still uses its existing search. This builder does not start a
// worker or route requests to an index.
func (s *Store) buildRepositorySearchBatch(ctx context.Context, repo string) (bool, error) {
	var ready bool
	err := s.transact(ctx, func(t *transaction) error {
		var id int64
		err := t.row(`SELECT id,ready FROM RepositorySearchIndex WHERE repository_id=?`, repo).Scan(&id, &ready)
		if errors.Is(err, sql.ErrNoRows) {
			var hasMail bool
			if err = t.row(`SELECT EXISTS(SELECT 1 FROM MessageScope WHERE repository_id=?)`, repo).Scan(&hasMail); err != nil {
				return err
			}
			if !hasMail {
				ready = true
				return nil
			}
			if err = t.enableRepositorySearch(); err != nil {
				return err
			}
			if id, err = t.createRepositorySearchIndex(repo); err != nil {
				return err
			}
		} else if err != nil {
			return err
		} else if err = t.enableRepositorySearch(); err != nil {
			return err
		}
		if ready {
			return nil
		}
		ready, err = t.fillRepositorySearchBatch(repo, id)
		return err
	})
	return ready && err == nil, err
}

func (t *transaction) enableRepositorySearch() error {
	if t.s.repositorySearchActive {
		return nil
	}
	// This phase can initialize a fresh catalog. A catalog maintained in
	// another boot must go through the later rebuild lifecycle first.
	var epoch int64
	err := t.row(`UPDATE FeatureEpoch SET boot_epoch=(SELECT boot_epoch FROM Meta WHERE id=1)
 WHERE feature='repository_search' AND (boot_epoch=(SELECT boot_epoch FROM Meta WHERE id=1)
 OR (NOT EXISTS(SELECT 1 FROM RepositorySearchIndex)
 AND NOT EXISTS(SELECT 1 FROM RepositorySearchDrop) AND NOT EXISTS(SELECT 1 FROM RepositorySearchChange)))
 RETURNING boot_epoch`).Scan(&epoch)
	if errors.Is(err, sql.ErrNoRows) {
		return fail("unavailable", "repository search needs to rebuild")
	}
	t.repositorySearchEnabled = err == nil
	return err
}

func (t *transaction) createRepositorySearchIndex(repo string) (int64, error) {
	var id int64
	if err := t.row(`INSERT INTO RepositorySearchIndex(repository_id) VALUES(?) RETURNING id`, repo).Scan(&id); err != nil {
		return 0, err
	}
	table, view := repositorySearchNames(id)
	if _, err := t.execQuiet(`CREATE VIEW ` + view + ` AS
 SELECT sc.arrival_seq,m.subject,m.body FROM MessageScope sc
 CROSS JOIN Message m ON m.id=sc.message_id
 WHERE sc.repository_id=(SELECT repository_id FROM RepositorySearchIndex WHERE id=` + strconv.FormatInt(id, 10) + `)`); err != nil {
		return 0, err
	}
	if _, err := t.execQuiet(`CREATE VIRTUAL TABLE ` + table + ` USING fts5(subject,body,content='` + view + `',content_rowid='arrival_seq')`); err != nil {
		return 0, err
	}
	return id, nil
}

// Both statements use the same pending window. Writing postings doesn't
// change membership or the indexed markers until the second statement.
const repositorySearchPendingSQL = `SELECT arrival_seq FROM MessageScope
 WHERE repository_id=? AND search_indexed=0 ORDER BY arrival_seq LIMIT ?`

func (t *transaction) fillRepositorySearchBatch(repo string, id int64) (bool, error) {
	table, _ := repositorySearchNames(id)
	if _, err := t.execQuiet(`INSERT INTO `+table+`(rowid,subject,body)
 SELECT pending.arrival_seq,m.subject,m.body FROM (`+repositorySearchPendingSQL+`) pending
 CROSS JOIN MessageArrival arrival ON arrival.seq=pending.arrival_seq
 CROSS JOIN Message m ON m.id=arrival.message_id`, repo, repositorySearchBatchSize); err != nil {
		return false, err
	}
	if _, err := t.execQuiet(`UPDATE MessageScope SET search_indexed=1 WHERE repository_id=?
 AND arrival_seq IN (`+repositorySearchPendingSQL+`)`, repo, repo, repositorySearchBatchSize); err != nil {
		return false, err
	}
	var ready bool
	err := t.row(`UPDATE RepositorySearchIndex SET ready=NOT EXISTS(
 SELECT 1 FROM MessageScope WHERE repository_id=? AND search_indexed=0)
 WHERE id=? RETURNING ready`, repo, id).Scan(&ready)
	return ready, err
}

// flushRepositorySearch applies the delta inside the transaction that changed
// membership or text. The triggers saved the previous terms before a cascade
// could remove them. Deletions precede re-insertion and no delta is published.
func (t *transaction) flushRepositorySearch() error {
	rows, err := t.rows(`SELECT index_id,1 FROM RepositorySearchDrop
 UNION ALL SELECT DISTINCT index_id,0 FROM RepositorySearchChange
 WHERE index_id NOT IN (SELECT index_id FROM RepositorySearchDrop)`)
	if err != nil {
		return err
	}
	type changedIndex struct {
		id   int64
		drop bool
	}
	var changes []changedIndex
	for rows.Next() {
		var change changedIndex
		rows.Scan(&change.id, &change.drop)
		changes = append(changes, change)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(changes) == 0 {
		return err
	}
	for _, change := range changes {
		if change.drop {
			err = t.dropRepositorySearchIndex(change.id)
		} else {
			err = t.updateRepositorySearchIndex(change.id)
		}
		if err != nil {
			return err
		}
	}
	_, err = t.execQuiet(`DELETE FROM RepositorySearchChange; DELETE FROM RepositorySearchDrop`)
	return err
}

func (t *transaction) dropRepositorySearchIndex(id int64) error {
	table, view := repositorySearchNames(id)
	_, err := t.execQuiet(`DROP TABLE IF EXISTS ` + table + `; DROP VIEW IF EXISTS ` + view)
	return err
}

// A repository merge drops the source catalog by cascade and marks the merged
// destination for a fresh build. The writer drops the retired FTS objects before
// publishing either operation.
func (t *transaction) invalidateRepositorySearchIndex(repo string) error {
	if _, err := t.execQuiet(`DELETE FROM RepositorySearchIndex WHERE repository_id=?`, repo); err != nil {
		return err
	}
	_, err := t.execQuiet(`UPDATE MessageScope SET search_indexed=0 WHERE repository_id=? AND search_indexed=1`, repo)
	return err
}

func (t *transaction) updateRepositorySearchIndex(id int64) error {
	table, view := repositorySearchNames(id)
	if _, err := t.execQuiet(`INSERT INTO `+table+`(`+table+`,rowid,subject,body)
 SELECT 'delete',arrival_seq,old_subject,old_body FROM RepositorySearchChange
 WHERE index_id=? AND old_subject IS NOT NULL`, id); err != nil {
		return err
	}
	if _, err := t.execQuiet(`INSERT INTO `+table+`(rowid,subject,body)
 SELECT m.arrival_seq,m.subject,m.body FROM RepositorySearchChange c
 CROSS JOIN `+view+` m ON m.arrival_seq=c.arrival_seq WHERE c.index_id=?`, id); err != nil {
		return err
	}
	_, err := t.execQuiet(`UPDATE MessageScope SET search_indexed=1
 WHERE repository_id=(SELECT repository_id FROM RepositorySearchIndex WHERE id=?)
 AND arrival_seq IN (SELECT arrival_seq FROM RepositorySearchChange WHERE index_id=?)`, id, id)
	return err
}

package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"io"
	"time"
)

// reconcileRepositorySearch verifies whether existing per-repository search
// indexes can be trusted on this start (ADR 048). An upgrade (epoch -1), an
// intervening hub that did not maintain repository_search (FeatureEpoch !=
// Meta.boot_epoch), or a marked restore (ADR 006: VACUUM INTO does not promise
// unchanged implicit rowids) drops every catalog and queued FTS table/view,
// clears the catalog and delta queues, and resets MessageScope.search_indexed
// so the background builder rebuilds them in bounded batches. A clean restart
// keeps existing ready and building indexes intact.
func (t *transaction) reconcileRepositorySearch(restored bool) error {
	var current bool
	if err := t.row("SELECT EXISTS(SELECT 1 FROM FeatureEpoch fe JOIN Meta m ON m.id=1 WHERE fe.feature='repository_search' AND fe.boot_epoch=m.boot_epoch)").Scan(&current); err != nil {
		return err
	}
	if !restored && current {
		return nil
	}
	return t.resetRepositorySearchCatalog()
}

func (t *transaction) resetRepositorySearchCatalog() error {
	rows, err := t.rows(`SELECT id FROM RepositorySearchIndex UNION SELECT index_id FROM RepositorySearchDrop`)
	if err != nil {
		return err
	}
	var ids []int64
	for rows.Next() {
		var id int64
		rows.Scan(&id)
		ids = append(ids, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, id := range ids {
		if err := t.dropRepositorySearchIndex(id); err != nil {
			return err
		}
	}
	if _, err := t.execQuiet(`DELETE FROM RepositorySearchIndex; DELETE FROM RepositorySearchChange; DELETE FROM RepositorySearchDrop`); err != nil {
		return err
	}
	_, err = t.execQuiet(`UPDATE MessageScope SET search_indexed=0 WHERE search_indexed=1`)
	return err
}

func (t *transaction) saveRepositorySearchEpoch() error {
	if _, err := t.execQuiet("INSERT INTO FeatureEpoch(feature,boot_epoch) SELECT 'repository_search',boot_epoch FROM Meta WHERE id=1 ON CONFLICT(feature) DO UPDATE SET boot_epoch=excluded.boot_epoch"); err != nil {
		return err
	}
	t.repositorySearchEnabled = true
	return nil
}

// nextPendingRepositorySearch returns one repository whose search index is
// still building or has unindexed scoped messages, or "" when every repository
// with mail is ready. Two bounded LIMIT 1 probes avoid sorting or deduplicating
// the full backlog and run on the snapshot pool without taking the writer lock.
func (s *Store) nextPendingRepositorySearch(ctx context.Context) (string, error) {
	var repo string
	err := s.readTransact(ctx, func(t *transaction) error {
		err := t.row(`SELECT repository_id FROM RepositorySearchIndex WHERE ready=0 ORDER BY id LIMIT 1`).Scan(&repo)
		if !errors.Is(err, sql.ErrNoRows) {
			return err
		}
		err = t.row(`SELECT repository_id FROM MessageScope WHERE search_indexed=0 LIMIT 1`).Scan(&repo)
		if errors.Is(err, sql.ErrNoRows) {
			return nil
		}
		return err
	})
	return repo, err
}

// BuildRepositorySearch drains every pending repository search batch until all
// repositories with mail have ready indexes or ctx ends.
func (s *Store) BuildRepositorySearch(ctx context.Context) error {
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		repo, err := s.nextPendingRepositorySearch(ctx)
		if err != nil || repo == "" {
			return err
		}
		if _, err := s.buildRepositorySearchBatch(ctx, repo); err != nil {
			return err
		}
	}
}

// RunRepositorySearchBuilder builds pending repository search indexes in
// bounded batches until ctx ends, waking whenever foreground writes change
// mail or repository membership. Changes is captured before probing so a commit
// between an empty probe and waiting cannot be missed. Failed batches log and
// back off by retryWait so a persistent storage fault cannot spin the writer;
// shutdown cancellation exits silently.
func (s *Store) RunRepositorySearchBuilder(ctx context.Context, retryWait time.Duration, log io.Writer) {
	for {
		if ctx.Err() != nil {
			return
		}
		changed := s.Changes()
		repo, err := s.nextPendingRepositorySearch(ctx)
		if err == nil && repo != "" {
			_, err = s.buildRepositorySearchBatch(ctx, repo)
			if err == nil {
				continue
			}
		}
		if err != nil {
			if ctx.Err() != nil {
				return
			}
			_, _ = fmt.Fprintf(log, "iris: repository search builder failed: %v\n", err)
			timer := time.NewTimer(retryWait)
			select {
			case <-ctx.Done():
				timer.Stop()
				return
			case <-timer.C:
			}
			continue
		}
		// The end of ctx leaves the loop at its top.
		select {
		case <-ctx.Done():
		case <-changed:
		}
	}
}

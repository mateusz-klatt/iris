//go:build linux

package store

import (
	"context"
	"errors"
	"fmt"
	"os"
	"time"
)

// The fixture can run before migration 052 is on main. In that case this
// model maintains only the envelope operations exercised by the experiment.
// It never changes user_version. On a migrated store use the real triggers.
const measureEnvelope = `
CREATE TABLE MessageScope(
 message_id TEXT NOT NULL REFERENCES Message(id) ON DELETE CASCADE,
 repository_id TEXT NOT NULL REFERENCES Repository(id) ON DELETE CASCADE,
 thread_id TEXT,created_ms INTEGER NOT NULL,
 PRIMARY KEY(message_id,repository_id)) WITHOUT ROWID;
CREATE INDEX message_scope_time ON MessageScope(repository_id,created_ms,message_id);
CREATE INDEX message_scope_thread ON MessageScope(repository_id,thread_id,created_ms);
CREATE VIEW MeasureEnvelope AS
 SELECT m.id AS mid,m.repository_id AS repo,m.thread_id AS thread,m.created_ms AS stamp
 FROM Message m WHERE m.repository_id IS NOT NULL
 UNION ALL
 SELECT d.message_id,a.repository_id,m.thread_id,m.created_ms
 FROM Delivery d JOIN Agent a ON a.id=d.recipient_agent_id JOIN Message m ON m.id=d.message_id;
INSERT OR IGNORE INTO MessageScope SELECT * FROM MeasureEnvelope;
CREATE TRIGGER measure_new_message AFTER INSERT ON Message WHEN NEW.repository_id IS NOT NULL BEGIN
 INSERT INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 VALUES(NEW.id,NEW.repository_id,NEW.thread_id,NEW.created_ms);
END;
CREATE TRIGGER measure_new_delivery AFTER INSERT ON Delivery BEGIN
 INSERT OR IGNORE INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,a.repository_id,m.thread_id,m.created_ms FROM Message m,Agent a
 WHERE m.id=NEW.message_id AND a.id=NEW.recipient_agent_id;
END;
CREATE TRIGGER measure_move_delivery AFTER UPDATE OF recipient_agent_id ON Delivery BEGIN
 DELETE FROM MessageScope WHERE message_id=OLD.message_id AND repository_id IN
 (SELECT repository_id FROM Agent WHERE id=OLD.recipient_agent_id)
 AND NOT EXISTS(SELECT 1 FROM MeasureEnvelope WHERE mid=OLD.message_id AND repo=MessageScope.repository_id);
 INSERT OR IGNORE INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,a.repository_id,m.thread_id,m.created_ms FROM Message m,Agent a
 WHERE m.id=NEW.message_id AND a.id=NEW.recipient_agent_id;
END;
CREATE TRIGGER measure_delete_delivery AFTER DELETE ON Delivery BEGIN
 DELETE FROM MessageScope WHERE message_id=OLD.message_id AND repository_id IN
 (SELECT repository_id FROM Agent WHERE id=OLD.recipient_agent_id)
 AND NOT EXISTS(SELECT 1 FROM MeasureEnvelope WHERE mid=OLD.message_id AND repo=MessageScope.repository_id);
END;
CREATE TRIGGER measure_move_origin AFTER UPDATE OF repository_id ON Message BEGIN
 DELETE FROM MessageScope WHERE message_id=OLD.id AND repository_id=OLD.repository_id
 AND NOT EXISTS(SELECT 1 FROM MeasureEnvelope WHERE mid=OLD.id AND repo=OLD.repository_id);
 INSERT OR IGNORE INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT * FROM MeasureEnvelope WHERE mid=NEW.id;
END;
CREATE TRIGGER measure_move_agent AFTER UPDATE OF repository_id ON Agent BEGIN
 DELETE FROM MessageScope WHERE repository_id=OLD.repository_id AND message_id IN
 (SELECT message_id FROM Delivery WHERE recipient_agent_id=NEW.id)
 AND NOT EXISTS(SELECT 1 FROM MeasureEnvelope WHERE mid=MessageScope.message_id AND repo=OLD.repository_id);
 INSERT OR IGNORE INTO MessageScope(message_id,repository_id,thread_id,created_ms)
 SELECT m.id,NEW.repository_id,m.thread_id,m.created_ms FROM Message m JOIN Delivery d ON m.id=d.message_id
 WHERE d.recipient_agent_id=NEW.id;
END;`

// Deterministic mail. The full set of 53,000 messages contains 116,000
// deliveries in total when counted as two per message plus 10,000 copies.
const measureSeedMail = `
CREATE TEMP TABLE Sample(i INTEGER PRIMARY KEY,repo INTEGER,other INTEGER);
INSERT INTO Sample WITH RECURSIVE seq(i) AS (SELECT 0 UNION ALL SELECT i+1 FROM seq WHERE i+1<?1)
 SELECT i,1+i%?2,1+(i+(((i/?2)*37+(i%?2)*17)%100<?3))%?2 FROM seq;
INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id)
 SELECT 'm'||i,'measure-e'||repo,'Build '||i,
 replace(printf('%031d',0),'0','Review the build output and rerun the integration test. ')||i,
 1780000000000+i,'measure-r'||repo,'m'||(i-i%8) FROM Sample;
INSERT INTO Delivery(id,message_id,recipient_agent_id,attention)
 SELECT 'd'||i,'m'||i,'measure-a'||repo,1 FROM Sample
 UNION ALL SELECT 'x'||i,'m'||i,'measure-b'||other,1 FROM Sample
 UNION ALL SELECT 'y'||i,'m'||i,'measure-c'||repo,1 FROM Sample WHERE i<(?1*10/53);
DROP TABLE Sample;`

func searchFixture(ctx context.Context, s *Store, c searchMeasureConfig) (any, error) {
	var files, repos, deliveries, pageSize, pages int64
	if err := s.db.QueryRowContext(ctx, `SELECT (SELECT count(*) FROM Message),
 (SELECT count(*) FROM Repository),(SELECT count(*) FROM Delivery),page_size,page_count
 FROM pragma_page_size,pragma_page_count`).Scan(&files, &repos, &deliveries, &pageSize, &pages); err != nil {
		return nil, err
	}
	out := map[string]any{"messages": files, "repos": repos, "deliveries": deliveries, "bytes": pageSize * pages}
	err := s.transact(ctx, "test_write", func(t *transaction) error {
		if _, err := t.exec(`CREATE TABLE MeasureRepo(n INTEGER PRIMARY KEY,repo TEXT UNIQUE NOT NULL)`); err != nil {
			return err
		}
		for i := 1; i <= c.Repos; i++ {
			repo := fmt.Sprintf("measure-r%d", i)
			if _, err := t.exec("INSERT INTO MeasureRepo VALUES(?,?)", i, repo); err != nil {
				return err
			}
			if _, err := t.exec("INSERT INTO Repository(id,root_commit,name) VALUES(?,?,?)", repo, repo, repo); err != nil {
				return err
			}
			for k, p := range []string{"a", "b", "c"} {
				agent := fmt.Sprintf("measure-%s%d", p, i)
				if _, err := t.exec(`INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot)
       VALUES(?,?,?,'measure','codex','/demo',?)`, agent, agent, repo, k+1); err != nil {
					return err
				}
			}
			ex := fmt.Sprintf("measure-e%d", i)
			if _, err := t.exec(`INSERT INTO Execution(id,agent_id,repository_id,host_id,client,session_id,generation,worktree,branch,boot_epoch,deadline_tick_ms,state,client_pid,client_pid_start_ms,single_session)
     VALUES(?,?,?,'measure','codex',?,1,'/demo','main',1,0,'lost',0,0,0)`, ex, fmt.Sprintf("measure-a%d", i), repo, ex); err != nil {
				return err
			}
		}
		if c.Mode != "backup" {
			count := 53000
			if c.Mode == "smoke" {
				count = 530
			}
			if _, err := t.exec(measureSeedMail, count, c.Repos, c.Cross); err != nil {
				return err
			}
		}
		var existing bool
		if err := t.row("SELECT EXISTS(SELECT 1 FROM sqlite_schema WHERE name='MessageScope')").Scan(&existing); err != nil {
			return err
		}
		if !existing {
			if _, err := t.exec(measureEnvelope); err != nil {
				return err
			}
		}
		_, err := t.exec(`ALTER TABLE MessageScope ADD COLUMN indexed INTEGER NOT NULL DEFAULT 0;
  INSERT OR IGNORE INTO MeasureRepo(repo) SELECT DISTINCT repository_id FROM MessageScope ORDER BY repository_id`)
		return err
	})
	return out, err
}

func searchSize(ctx context.Context, s *Store, path string) (any, error) {
	r := map[string]int64{}
	if st, err := os.Stat(path + "-wal"); err == nil {
		r["wal_bytes_before_checkpoint"] = st.Size()
	} else if !errors.Is(err, os.ErrNotExist) {
		return nil, err
	}
	var busy, logFrames, done int
	if err := s.db.QueryRowContext(ctx, "PRAGMA wal_checkpoint(TRUNCATE)").Scan(&busy, &logFrames, &done); err != nil {
		return nil, err
	}
	if busy != 0 {
		return nil, errors.New("checkpoint was busy")
	}
	var bytes, free, messages, scope, n, deliveries int64
	err := s.db.QueryRowContext(ctx, `SELECT page_size*page_count,page_size*freelist_count,
 (SELECT count(*) FROM Message),(SELECT count(*) FROM MessageScope),
 (SELECT count(*) FROM MeasureRepo),(SELECT count(*) FROM Delivery)
 FROM pragma_page_size,pragma_page_count,pragma_freelist_count`).Scan(&bytes, &free, &messages, &scope, &n, &deliveries)
	if err != nil {
		return nil, err
	}
	r["bytes"], r["free_bytes"], r["messages"], r["scopes"], r["repositories"], r["deliveries"] = bytes, free, messages, scope, n, deliveries
	rows, err := s.db.QueryContext(ctx, `SELECT CASE
 WHEN name='Message' THEN 'message_bytes'
 WHEN name GLOB 'MessageSearch_*' THEN 'shared_fts_bytes'
 WHEN name='MessageScope' OR name GLOB 'message_scope_*' THEN 'scope_bytes'
 WHEN name GLOB 'MeasureFTS[0-9]*_*' THEN 'scoped_fts_bytes'
 ELSE 'other_bytes' END,sum(pgsize) FROM dbstat GROUP BY 1`)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var k string
		var v int64
		if err = rows.Scan(&k, &v); err != nil {
			return nil, err
		}
		r[k] = v
	}
	return r, rows.Err()
}

func measureSearchStartup(ctx context.Context, s *Store, elapsed time.Duration) (any, error) {
	start := time.Now()
	catalog, err := measureCatalog(ctx, s)
	if err != nil {
		return nil, err
	}
	if len(catalog) == 0 {
		return nil, errors.New("no catalogs")
	}
	catalogTime := time.Since(start)
	start = time.Now()
	var hits int
	table := measureFTS(1)
	err = s.db.QueryRowContext(ctx, `SELECT count(*) FROM (SELECT m.id FROM `+table+` AS f
 JOIN Message m ON m.rowid=f.rowid JOIN MessageScope ms ON ms.message_id=m.id
 WHERE `+table+` MATCH 'build' AND ms.repository_id='measure-r1' AND ms.indexed=1
 ORDER BY m.created_ms DESC,m.id DESC LIMIT 20)`).Scan(&hits)
	if err != nil {
		return nil, err
	}
	if hits == 0 {
		return nil, errors.New("scoped query empty")
	}
	return map[string]any{"catalogs": len(catalog), "open_ms": elapsed.Milliseconds(), "catalog_us": catalogTime.Microseconds(), "first_query_us": time.Since(start).Microseconds(), "results": hits}, nil
}

func optimizeSearchIndexes(ctx context.Context, s *Store) error {
	ids, err := measureCatalog(ctx, s)
	if err != nil {
		return err
	}
	for _, n := range ids {
		table := measureFTS(n)
		if _, err = s.db.ExecContext(ctx, "INSERT INTO "+table+"("+table+") VALUES('optimize')"); err != nil {
			return err
		}
	}
	return nil
}

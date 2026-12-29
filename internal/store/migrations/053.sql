ALTER TABLE MessageScope ADD COLUMN search_indexed INTEGER NOT NULL DEFAULT 0 CHECK(search_indexed IN (0,1));

-- ADR 048 decision 5. The hub creates the content view and FTS index for each
-- catalog entry as it builds that repository. Reused repository names get new IDs.
CREATE TABLE IF NOT EXISTS RepositorySearchIndex (
 id INTEGER PRIMARY KEY AUTOINCREMENT,
 repository_id TEXT NOT NULL UNIQUE REFERENCES Repository(id) ON DELETE CASCADE,
 ready INTEGER NOT NULL DEFAULT 0 CHECK(ready IN (0,1))
);
CREATE INDEX IF NOT EXISTS message_scope_search_pending
 ON MessageScope(repository_id,arrival_seq) WHERE search_indexed=0;

-- Keep the first text from the index. NULL text means only an insertion is due.
-- A change survives removal of its message, scope and catalog within the
-- writer transaction. Meta can contain only id=1, so its deferred foreign key
-- refuses commit until every change has been applied or discarded.
CREATE TABLE IF NOT EXISTS RepositorySearchChange (
 index_id INTEGER NOT NULL,
 arrival_seq INTEGER NOT NULL,
 old_subject TEXT,
 old_body TEXT,
 drain_guard INTEGER NOT NULL DEFAULT 0 CHECK(drain_guard=0) REFERENCES Meta(id) DEFERRABLE INITIALLY DEFERRED,
 PRIMARY KEY(index_id,arrival_seq)
) WITHOUT ROWID;
CREATE TABLE IF NOT EXISTS RepositorySearchDrop (index_id INTEGER PRIMARY KEY);

-- Index maintenance stays off until a hub explicitly takes this feature epoch.
INSERT INTO FeatureEpoch(feature,boot_epoch) VALUES('repository_search',-1)
 ON CONFLICT(feature) DO NOTHING;

CREATE TRIGGER IF NOT EXISTS repository_search_scope_insert AFTER INSERT ON MessageScope
 WHEN (SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search')
    = (SELECT boot_epoch FROM Meta WHERE id=1) BEGIN
 INSERT INTO RepositorySearchChange(index_id,arrival_seq)
 SELECT i.id,NEW.arrival_seq FROM RepositorySearchIndex i WHERE i.repository_id=NEW.repository_id
 ON CONFLICT(index_id,arrival_seq) DO NOTHING;
END;

CREATE TRIGGER IF NOT EXISTS repository_search_scope_delete BEFORE DELETE ON MessageScope
 WHEN OLD.search_indexed=1 AND (SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search')
    = (SELECT boot_epoch FROM Meta WHERE id=1) BEGIN
 INSERT INTO RepositorySearchChange(index_id,arrival_seq,old_subject,old_body)
 SELECT i.id,OLD.arrival_seq,m.subject,m.body FROM RepositorySearchIndex i
 JOIN Message m ON m.id=OLD.message_id WHERE i.repository_id=OLD.repository_id
 ON CONFLICT(index_id,arrival_seq) DO NOTHING;
END;

-- A foreign-key cascade can remove a scope after its Message has gone.
-- Capture the old text before the parent delete while it is still available.
CREATE TRIGGER IF NOT EXISTS repository_search_message_delete BEFORE DELETE ON Message
 WHEN (SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search')
    = (SELECT boot_epoch FROM Meta WHERE id=1) BEGIN
 INSERT INTO RepositorySearchChange(index_id,arrival_seq,old_subject,old_body)
 SELECT i.id,s.arrival_seq,OLD.subject,OLD.body FROM MessageScope s
 JOIN RepositorySearchIndex i ON i.repository_id=s.repository_id
 WHERE s.message_id=OLD.id AND s.search_indexed=1
 ON CONFLICT(index_id,arrival_seq) DO NOTHING;
END;

CREATE TRIGGER IF NOT EXISTS repository_search_message_update BEFORE UPDATE OF subject,body ON Message
 WHEN (OLD.subject IS NOT NEW.subject OR OLD.body IS NOT NEW.body)
  AND (SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search')
    = (SELECT boot_epoch FROM Meta WHERE id=1) BEGIN
 INSERT INTO RepositorySearchChange(index_id,arrival_seq,old_subject,old_body)
 SELECT i.id,s.arrival_seq,OLD.subject,OLD.body FROM MessageScope s
 JOIN RepositorySearchIndex i ON i.repository_id=s.repository_id
 WHERE s.message_id=OLD.id AND s.search_indexed=1
 ON CONFLICT(index_id,arrival_seq) DO NOTHING;
END;

-- Even an older hub can delete a repository. Keep its index ID for the next
-- hub that can drop the now-orphaned FTS table and content view.
CREATE TRIGGER IF NOT EXISTS repository_search_index_delete AFTER DELETE ON RepositorySearchIndex BEGIN
 INSERT INTO RepositorySearchDrop(index_id) VALUES(OLD.id)
 ON CONFLICT(index_id) DO NOTHING;
END;

PRAGMA user_version=53;

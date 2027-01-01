-- ADR 057. Bind the note scopes independently of Meta. An older hub can
-- consume RestoreMarker and rotate Meta without knowing about these rows.
CREATE TABLE IF NOT EXISTS NoteStream (
 id INTEGER PRIMARY KEY CHECK(id=1),
 stream_id TEXT NOT NULL CHECK(length(stream_id)>0)
) STRICT;

CREATE TABLE IF NOT EXISTS NotePolicy (
 id INTEGER PRIMARY KEY CHECK(id=1),
 committed_day_ms INTEGER NOT NULL CHECK(committed_day_ms%86400000=0),
 age_cutoff_ms INTEGER NOT NULL CHECK(age_cutoff_ms<=committed_day_ms),
 age_days INTEGER NOT NULL DEFAULT 30 CHECK(age_days BETWEEN 1 AND 30),
 recent_limit INTEGER NOT NULL DEFAULT 100 CHECK(recent_limit BETWEEN 1 AND 100),
 count_generation INTEGER NOT NULL DEFAULT 0 CHECK(count_generation>=0),
 count_pending INTEGER NOT NULL DEFAULT 0 CHECK(count_pending IN (0,1)),
 recovery_pending INTEGER NOT NULL DEFAULT 0 CHECK(recovery_pending IN (0,1))
) STRICT;

-- The generation is an opaque concurrency token, never a permission.
-- Empty scopes survive deletion of their last note. Inserting a parent,
-- including from an older binary, creates its first generation atomically.
CREATE TABLE IF NOT EXISTS RepositoryNoteScope (
 repository_id TEXT PRIMARY KEY REFERENCES Repository(id) ON DELETE CASCADE,
 generation TEXT NOT NULL DEFAULT (lower(hex(randomblob(16)))),
 isolated INTEGER NOT NULL DEFAULT 0 CHECK(isolated IN (0,1)),
 pending TEXT NOT NULL DEFAULT '' CHECK(pending IN ('','purge','retire')),
 mcp_read INTEGER NOT NULL DEFAULT 1 CHECK(mcp_read IN (0,1)),
 mcp_update INTEGER NOT NULL DEFAULT 1 CHECK(mcp_update IN (0,1)),
 sharing_review INTEGER NOT NULL DEFAULT 0 CHECK(sharing_review IN (0,1)),
 CHECK(mcp_update<=mcp_read),
 CHECK(sharing_review=0 OR mcp_read=0),
 CHECK(isolated=0 OR sharing_review=1)
) STRICT;
CREATE TABLE IF NOT EXISTS AccountNoteScope (
 account_id TEXT PRIMARY KEY REFERENCES ConsoleAccount(id) ON DELETE CASCADE,
 generation TEXT NOT NULL DEFAULT (lower(hex(randomblob(16)))),
 isolated INTEGER NOT NULL DEFAULT 0 CHECK(isolated IN (0,1)),
 pending TEXT NOT NULL DEFAULT '' CHECK(pending IN ('','purge','retire'))
) STRICT;
CREATE INDEX IF NOT EXISTS note_repository_pending ON RepositoryNoteScope(repository_id) WHERE pending<>'';
CREATE INDEX IF NOT EXISTS note_account_pending ON AccountNoteScope(account_id) WHERE pending<>'';
INSERT OR IGNORE INTO RepositoryNoteScope(repository_id) SELECT id FROM Repository;
INSERT OR IGNORE INTO AccountNoteScope(account_id) SELECT id FROM ConsoleAccount;
CREATE TRIGGER IF NOT EXISTS note_repository_insert AFTER INSERT ON Repository BEGIN
 INSERT INTO RepositoryNoteScope(repository_id) VALUES(NEW.id);
END;
CREATE TRIGGER IF NOT EXISTS note_account_insert AFTER INSERT ON ConsoleAccount BEGIN
 INSERT INTO AccountNoteScope(account_id) VALUES(NEW.id);
END;

-- Parent removal must drain the scope first. Deleting one note removes only
-- its own revisions. Neither scope shares keys, quota or visibility with the other.
CREATE TABLE IF NOT EXISTS ScopedNote (
 id TEXT PRIMARY KEY,
 repository_id TEXT REFERENCES RepositoryNoteScope(repository_id) ON DELETE RESTRICT,
 account_id TEXT REFERENCES AccountNoteScope(account_id) ON DELETE RESTRICT,
 kind TEXT NOT NULL CHECK(kind IN ('handoff','preference')),
 name TEXT NOT NULL CHECK(length(name) BETWEEN 1 AND 64 AND instr(name,char(0))=0
                          AND name NOT GLOB '*[^a-z0-9._-]*'),
 head_sequence INTEGER NOT NULL CHECK(head_sequence>0),
 last_recorded_ms INTEGER NOT NULL,
 floor_ms INTEGER NOT NULL,
 next_cleanup_ms INTEGER,
 count_generation INTEGER NOT NULL DEFAULT 0 CHECK(count_generation>=0),
 CHECK((kind='handoff' AND repository_id IS NOT NULL AND account_id IS NULL)
    OR (kind='preference' AND account_id IS NOT NULL AND repository_id IS NULL))
) STRICT;
CREATE UNIQUE INDEX IF NOT EXISTS note_repository_key ON ScopedNote(repository_id,kind,name)
 WHERE repository_id IS NOT NULL;
CREATE UNIQUE INDEX IF NOT EXISTS note_account_key ON ScopedNote(account_id,kind,name)
 WHERE account_id IS NOT NULL;
CREATE INDEX IF NOT EXISTS note_cleanup ON ScopedNote(next_cleanup_ms,id) WHERE next_cleanup_ms IS NOT NULL;
CREATE INDEX IF NOT EXISTS note_generation ON ScopedNote(count_generation,id);
CREATE TRIGGER IF NOT EXISTS note_identity_immutable
 BEFORE UPDATE OF id,repository_id,account_id,kind,name ON ScopedNote BEGIN
 SELECT RAISE(ABORT,'note identity is immutable');
END;

-- NULL text denotes a withdrawal. The author and source are snapshots, so
-- pruning sessions or revoking a grant cannot rewrite the attribution.
-- Use a rowid table so ordinary 1 KiB bodies fit on a 4 KiB leaf page
-- without spilling to one overflow page per revision.
CREATE TABLE IF NOT EXISTS NoteRevision (
 note_id TEXT NOT NULL REFERENCES ScopedNote(id) ON DELETE CASCADE,
 sequence INTEGER NOT NULL CHECK(sequence>0),
 recorded_ms INTEGER NOT NULL,
 valid_from_ms INTEGER NOT NULL CHECK(valid_from_ms<=recorded_ms),
 valid_until_ms INTEGER CHECK(valid_from_ms<valid_until_ms AND valid_until_ms<=recorded_ms),
 body TEXT CHECK(length(CAST(body AS BLOB)) BETWEEN 1 AND 4096),
 author_kind TEXT NOT NULL CHECK(author_kind IN ('person','agent','assistant')),
 author_id TEXT NOT NULL,
 author_display TEXT NOT NULL DEFAULT '',
 agent_id TEXT,
 execution_id TEXT,
 client TEXT,
 connector_name TEXT,
 source_commit TEXT CHECK(length(source_commit) IN (40,64) AND instr(source_commit,char(0))=0
                          AND source_commit NOT GLOB '*[^0-9a-f]*'),
 PRIMARY KEY(note_id,sequence)
) STRICT;
CREATE TRIGGER IF NOT EXISTS note_revision_immutable BEFORE UPDATE ON NoteRevision BEGIN
 SELECT RAISE(ABORT,'note revision is immutable');
END;

-- Whole-scope removal records all IDs when it becomes pending. A restart
-- during the physical drain cannot change the deletion time or actor.
CREATE TABLE IF NOT EXISTS NoteDeletion (
 note_id TEXT PRIMARY KEY,
 actor_id TEXT NOT NULL,
 deleted_ms INTEGER NOT NULL,
 action TEXT NOT NULL CHECK(action IN ('delete','purge','retire'))
) STRICT;
CREATE INDEX IF NOT EXISTS note_deletion_age ON NoteDeletion(deleted_ms);
PRAGMA user_version=55;

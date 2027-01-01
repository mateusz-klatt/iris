package store

import "fmt"

// Who ended a repository, in the audit of its notes, when no account did (ADR 057). An account's ID
// starts with its own prefix, so it is neither of these.
const (
	noteActorSystem = "system"
	noteActorOwner  = "owner"
)

// isProject is a query's condition that column names a repository that somebody can still use. The
// record of the shared resources isn't one. A repository that has ended isn't one either, although its
// row stays until its handoffs are deleted (ADR 057). A column with the name repository_id needs its
// table's name in front of it.
func isProject(column string) string {
	return notResources(column) + " AND NOT EXISTS (SELECT 1 FROM RepositoryNoteScope p WHERE p.repository_id=" + column + " AND p.pending='retire')"
}

// settledNotes says that no handoff of the repository r waits for the recovery after a restore, and that
// none is being deleted. Until then the sweep leaves the repository alone. A restore closes every
// repository, also on a hub without handoffs, so one that has none must not wait (ADR 057).
const settledNotes = `NOT EXISTS (SELECT 1 FROM RepositoryNoteScope s WHERE s.repository_id=r.id
 AND (s.pending<>'' OR s.isolated=1 AND EXISTS (SELECT 1 FROM ScopedNote WHERE repository_id=s.repository_id)))`

// unusedRepository says that nothing but its settings, aliases, console grants and handoffs names the
// repository r any more.
const unusedRepository = `r.id IN (SELECT id FROM RetentionEmptyRepository)
 AND NOT EXISTS (SELECT 1 FROM Agent WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Execution WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Claim WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM Waiter WHERE repository_id=r.id)`

// removeRepositories ends repositories for everybody and returns how many that were. Their console
// grants and aliases go at once. So a session that registers from the same folder starts a new
// repository, and nothing of the old one comes along.
//
// Deleting all handoffs of a repository in one transaction could hold the writer for a tenth of a second.
// So a repository with handoffs keeps its row and these for now, and isProject hides them. The note
// maintenance deletes one handoff per transaction and then calls finishNoteRetirement.
func (t *transaction) removeRepositories(repositories set, actor string) (int64, error) {
	nowMS, err := t.noteDeletionTime()
	if err != nil {
		return 0, err
	}
	if err := t.revokeRepositoryConsoleAccess(repositories); err != nil {
		return 0, err
	}
	var ended int64
	for _, step := range []struct {
		query string
		args  []any
		ends  bool
	}{
		{"DELETE FROM RepositoryAlias WHERE repository_id IN (%s)", nil, false},
		// Written now, so a restart before the last deletion changes neither the time nor the actor.
		// Handoffs of a purge that hasn't finished have their entry already.
		{`INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action) SELECT id,?,?,'retire' FROM ScopedNote
 WHERE repository_id IN (%s) ON CONFLICT(note_id) DO NOTHING`, []any{actor, nowMS}, false},
		// Nobody can use the repository from now on, so its settings mean nothing. With the defaults in their
		// place, finishNoteRetirement sees whether somebody has changed one since.
		{"UPDATE Repository SET case_policy='folded',conflict_action='deny',auto_claim_scope='repository' WHERE id IN (%s)", nil, false},
		{`UPDATE RepositoryNoteScope SET pending='retire',mcp_read=0,mcp_update=0,sharing_review=1 WHERE repository_id IN (%s) AND pending<>'retire'
 AND EXISTS (SELECT 1 FROM ScopedNote WHERE repository_id=RepositoryNoteScope.repository_id)`, nil, true},
		{`DELETE FROM Repository WHERE id IN (%s)
 AND NOT EXISTS (SELECT 1 FROM ScopedNote WHERE repository_id=Repository.id)`, nil, true},
	} {
		res, err := t.exec(fmt.Sprintf(step.query, repositories.q), join(step.args, repositories.args)...)
		if err != nil {
			return 0, err
		}
		if step.ends {
			n, _ := res.RowsAffected() // modernc's sqlite always reports it
			ended += n
		}
	}
	return ended, nil
}

// finishNoteRetirement deletes the row of a repository that has ended, once its last handoff is gone. The
// note maintenance calls it in the transaction that deletes that handoff. Any other repository stays.
//
// A hub older than the handoffs doesn't know that the repository has ended. If one has run since then and
// somebody used the repository there, for example for mail, or gave it an alias, an account or a setting, its
// row stays. Nobody can use it, and forget removes it. A failure here would keep the last handoff and hold up
// every later cleanup.
func (t *transaction) finishNoteRetirement(repositoryID string) error {
	_, err := t.exec(`DELETE FROM Repository AS r WHERE r.id=?
 AND EXISTS (SELECT 1 FROM RepositoryNoteScope WHERE repository_id=r.id AND pending='retire')
 AND NOT EXISTS (SELECT 1 FROM ScopedNote WHERE repository_id=r.id)
 AND NOT EXISTS (SELECT 1 FROM RepositoryAlias WHERE repository_id=r.id)
 AND `+notSetUp+` AND `+unusedRepository, repositoryID)
	return err
}

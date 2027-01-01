package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"strings"
	"time"
)

// StoppedNoteScope names the isolated scopes an operator wishes to reopen.
type StoppedNoteScope struct {
	All                     bool
	RepositoryID, AccountID string
	Discard                 bool
}

type StoppedNoteScopeReview struct {
	Kind, ID, Decision string
	Notes              int
}

type StoppedNoteRight struct{ Kind, ID, Access, Name string }

type StoppedNoteReview struct {
	Stream          string
	Days, Versions  int
	PriorLimits     *NoteLimits
	RecoveryPending bool
	Reviewed        string
	Applied         bool
	Scopes          []StoppedNoteScopeReview
	Rights          []StoppedNoteRight
}

type stoppedNoteScopeRow struct {
	Kind, ID, Generation, Pending  string
	Isolated, Read, Update, Review bool
	Notes                          int
}

// ReconcileStoppedNotes installs reviewed limits once for a pending restore.
// A blank review value previews the operation using a read-only snapshot.
func ReconcileStoppedNotes(ctx context.Context, filename string, limits NoteLimits, reviewed string) (StoppedNoteReview, error) {
	if limits.Days < 1 || limits.Days > 30 || limits.Versions < 1 || limits.Versions > 100 {
		return StoppedNoteReview{}, fail("bad_request", "notes recovery requires 1–30 days and 1–100 versions")
	}
	return stoppedNotesReview(ctx, filename, "reconcile", limits, StoppedNoteScope{All: true}, reviewed)
}

// ReopenStoppedNotes clears isolation only for empty scopes, or one named
// scope whose operator explicitly reviewed discarding its notes.
func ReopenStoppedNotes(ctx context.Context, filename string, scope StoppedNoteScope, reviewed string) (StoppedNoteReview, error) {
	if scope.All && (scope.RepositoryID != "" || scope.AccountID != "" || scope.Discard) ||
		!scope.All && (scope.RepositoryID == "") == (scope.AccountID == "") {
		return StoppedNoteReview{}, fail("bad_request", "select one notes scope or all empty scopes; discard requires one named scope")
	}
	return stoppedNotesReview(ctx, filename, "reopen", NoteLimits{}, scope, reviewed)
}

func stoppedNotesReview(ctx context.Context, filename, command string, limits NoteLimits, scope StoppedNoteScope, reviewed string) (StoppedNoteReview, error) {
	if reviewed != "" {
		if _, err := hex.DecodeString(reviewed); len(reviewed) != 64 || err != nil || reviewed != strings.ToLower(reviewed) {
			return StoppedNoteReview{}, fail("bad_request", "reviewed value must have 64 lowercase hexadecimal digits")
		}
	}
	var report StoppedNoteReview
	err := withStoppedNotes(ctx, filename, reviewed != "", func(t *transaction, target stoppedNoteTarget) error {
		var err error
		report, err = t.reviewStoppedNotes(target, command, limits, scope, reviewed)
		return err
	})
	if err != nil {
		return StoppedNoteReview{}, err
	}
	return report, nil
}

func (t *transaction) reviewStoppedNotes(target stoppedNoteTarget, command string, limits NoteLimits, scope StoppedNoteScope, reviewed string) (StoppedNoteReview, error) {
	policy, err := t.notePolicy()
	if err != nil {
		return StoppedNoteReview{}, err
	}
	reconcile := command == "reconcile"
	if reconcile != policy.recoveryPending {
		if reconcile {
			return StoppedNoteReview{}, fail("conflict", "note policy recovery is no longer pending")
		}
		return StoppedNoteReview{}, fail("conflict", "reconcile the pending note policy recovery before reopening scopes")
	}
	scopes, err := t.stoppedNoteScopes(scope)
	if err != nil {
		return StoppedNoteReview{}, err
	}
	report := StoppedNoteReview{Stream: target.stream, Days: policy.Days, Versions: policy.Versions, RecoveryPending: policy.recoveryPending}
	var opening []stoppedNoteScopeRow
	var access stoppedNoteAccessReview
	if reconcile {
		report.PriorLimits = &policy.NoteLimits
		report.Days, report.Versions = limits.Days, limits.Versions
		for _, row := range scopes {
			if row.Isolated {
				report.Scopes = append(report.Scopes, StoppedNoteScopeReview{row.Kind, row.ID, "keep_isolated", row.Notes})
			}
		}
	} else {
		opening, err = report.planStoppedNoteReopen(scopes, scope)
		if err != nil {
			return StoppedNoteReview{}, err
		}
		var repositories, accounts []string
		for _, row := range opening {
			if row.Kind == "repository" {
				repositories = append(repositories, row.ID)
				report.Rights = append(report.Rights, StoppedNoteRight{Kind: "repository sharing", ID: row.ID, Access: "disabled pending separate review"})
			} else {
				accounts = append(accounts, row.ID)
			}
		}
		access, err = t.stoppedNoteAccess(repositories, accounts)
		if err != nil {
			return StoppedNoteReview{}, err
		}
		report.Rights = append(report.Rights, access.Rights...)
	}
	report.Reviewed, err = t.stoppedNoteReviewDigest(target, command, scope, policy, report, scopes, access.Fingerprint)
	if err != nil {
		return StoppedNoteReview{}, err
	}
	if reviewed == "" {
		return report, nil
	}
	if reviewed != report.Reviewed {
		return StoppedNoteReview{}, fail("conflict", "reviewed notes state changed; request a new preview")
	}
	if reconcile {
		err = t.applyStoppedNoteLimits(policy, limits)
		report.RecoveryPending = false
	} else {
		err = t.applyStoppedNoteReopen(opening, scope.Discard, policy.dayMS)
	}
	if err != nil {
		return StoppedNoteReview{}, err
	}
	report.Applied = true
	return report, nil
}

var stoppedNoteScopeSQL = `WITH scopes AS (
 SELECT 'repository' AS kind,r.repository_id AS id,r.generation,r.pending,r.isolated,r.mcp_read,r.mcp_update,r.sharing_review,
 (SELECT count(*) FROM ScopedNote WHERE repository_id=r.repository_id) AS notes
 FROM RepositoryNoteScope r WHERE ` + notResources("r.repository_id") + `
 UNION ALL
 SELECT 'account',a.account_id,a.generation,a.pending,a.isolated,0,0,0,
 (SELECT count(*) FROM ScopedNote WHERE account_id=a.account_id) FROM AccountNoteScope a)
 SELECT * FROM scopes WHERE ?1='' OR kind=?1 AND id=?2 ORDER BY kind,id`

func (t *transaction) stoppedNoteScopes(scope StoppedNoteScope) ([]stoppedNoteScopeRow, error) {
	var kind, key string
	if scope.RepositoryID != "" {
		kind, key = "repository", scope.RepositoryID
	} else if scope.AccountID != "" {
		kind, key = "account", scope.AccountID
	}
	rows, err := t.rows(stoppedNoteScopeSQL, kind, key)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var scopes []stoppedNoteScopeRow
	for rows.Next() {
		var row stoppedNoteScopeRow
		rows.Scan(&row.Kind, &row.ID, &row.Generation, &row.Pending, &row.Isolated, &row.Read, &row.Update, &row.Review, &row.Notes)
		scopes = append(scopes, row)
	}
	return scopes, rows.Err()
}

func (report *StoppedNoteReview) planStoppedNoteReopen(scopes []stoppedNoteScopeRow, scope StoppedNoteScope) ([]stoppedNoteScopeRow, error) {
	if !scope.All && (len(scopes) == 0 || !scopes[0].Isolated) {
		return nil, fail("conflict", "the named notes scope is unknown or not isolated")
	}
	var opening []stoppedNoteScopeRow
	for _, row := range scopes {
		if !row.Isolated {
			continue
		}
		decision := "reopen_empty"
		switch {
		case row.Pending != "":
			if !scope.All {
				return nil, fail("conflict", "the notes scope has pending cleanup")
			}
			decision = "skip_pending"
		case row.Notes > 0 && !scope.Discard:
			if !scope.All {
				return nil, fail("conflict", "the scope holds notes; review an explicit discard to empty it")
			}
			decision = "skip_notes"
		default:
			if scope.Discard {
				decision = "discard_and_reopen"
			}
			opening = append(opening, row)
		}
		report.Scopes = append(report.Scopes, StoppedNoteScopeReview{row.Kind, row.ID, decision, row.Notes})
	}
	return opening, nil
}

func (t *transaction) stoppedNoteReviewDigest(target stoppedNoteTarget, command string, scope StoppedNoteScope, policy notePolicy, report StoppedNoteReview, scopes []stoppedNoteScopeRow, access string) (string, error) {
	sum := sha256.New()
	enc := json.NewEncoder(sum)
	// The hash writer cannot fail, and the inputs here are primitive values and fixed structs.
	_ = enc.Encode([]any{"iris-notes-review-1", command, target.path, target.stream, target.bootEpoch, scope,
		policy.NoteLimits, policy.dayMS, policy.cutoffMS, policy.countGeneration, policy.countPending, policy.recoveryPending,
		report.Days, report.Versions, report.RecoveryPending, report.Scopes, access})
	rows, err := t.rows(`SELECT recent_limit,count_generation FROM NoteCountLimit ORDER BY recent_limit`)
	if err != nil {
		return "", err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var limit, generation int64
		rows.Scan(&limit, &generation)
		_ = enc.Encode([2]int64{limit, generation})
	}
	if err := rows.Err(); err != nil {
		return "", err
	}
	for _, row := range scopes {
		_ = enc.Encode(row)
		if row.Notes != 0 {
			if err := t.hashStoppedNoteHeads(enc, row); err != nil {
				return "", err
			}
		}
	}
	return hex.EncodeToString(sum.Sum(nil)), nil
}

func (t *transaction) hashStoppedNoteHeads(enc *json.Encoder, row stoppedNoteScopeRow) error {
	_, owner := row.columns()
	rows, err := t.rows(`SELECT id,kind,name,head_sequence,last_recorded_ms,floor_ms,count_generation FROM ScopedNote WHERE `+owner+`=? ORDER BY id`, row.ID)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, kind, name string
		var head, recorded, floor, generation int64
		rows.Scan(&id, &kind, &name, &head, &recorded, &floor, &generation)
		_ = enc.Encode([]any{id, kind, name, head, recorded, floor, generation})
	}
	return rows.Err()
}

func (t *transaction) applyStoppedNoteLimits(policy notePolicy, limits NoteLimits) error {
	cutoff := max(policy.cutoffMS, policy.dayMS-int64(limits.Days)*noteDayMS)
	if limits.Versions < policy.Versions {
		policy.countGeneration++
	}
	// The copied sweep no longer blocks policy changes merely because old
	// generations remain in isolation. Their limits stay in NoteCountLimit.
	work, err := t.nextNoteCompaction(policy.cleanupWindow(), true)
	if err != nil {
		return err
	}
	policy.countPending = work.head.id != ""
	result, err := t.execQuiet(`UPDATE NotePolicy SET age_days=?,recent_limit=?,age_cutoff_ms=?,count_generation=?,count_pending=?,recovery_pending=0
 WHERE id=1 AND recovery_pending=1`, limits.Days, limits.Versions, cutoff, policy.countGeneration, policy.countPending)
	if err != nil {
		return err
	}
	if rows, _ := result.RowsAffected(); rows != 1 {
		return fail("conflict", "reviewed notes policy changed before reconciliation")
	}
	return nil
}

func (row stoppedNoteScopeRow) columns() (scope, owner string) {
	if row.Kind == "repository" {
		return "RepositoryNoteScope", "repository_id"
	}
	return "AccountNoteScope", "account_id"
}

func (t *transaction) applyStoppedNoteReopen(opening []stoppedNoteScopeRow, discard bool, dayMS int64) error {
	if len(opening) == 0 {
		return fail("conflict", "no isolated notes scope is eligible to reopen")
	}
	for _, row := range opening {
		table, owner := row.columns()
		if discard {
			if _, err := t.execQuiet(`INSERT INTO NoteDeletion(note_id,actor_id,deleted_ms,action) SELECT id,?,?,'purge'
 FROM ScopedNote WHERE `+owner+`=?`, noteActorOwner, max(time.Now().UnixMilli(), dayMS), row.ID); err != nil {
				return err
			}
			if _, err := t.execQuiet(`DELETE FROM ScopedNote WHERE `+owner+`=?`, row.ID); err != nil {
				return err
			}
		}
		update := `UPDATE ` + table + ` SET isolated=0,generation=?`
		if row.Kind == "repository" {
			update += `,mcp_read=0,mcp_update=0,sharing_review=1`
		}
		result, err := t.execQuiet(update+` WHERE `+owner+`=? AND generation=? AND isolated=1 AND pending=''
 AND NOT EXISTS(SELECT 1 FROM ScopedNote WHERE `+owner+`=?)`, id(""), row.ID, row.Generation, row.ID)
		if err != nil {
			return err
		}
		if rows, _ := result.RowsAffected(); rows != 1 {
			return fail("conflict", "reviewed notes scope changed before reopening")
		}
	}
	return nil
}

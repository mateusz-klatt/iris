package store

import (
	"cmp"
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"maps"
	"slices"
	"strings"
	"time"
)

// Keep compound search queries comfortably below SQLite's SELECT-term limit.
const repositorySearchQueryChunk = 16

func (s *Store) setRepositorySearchReads(on bool) {
	s.repositorySearchReads.Store(on)
}

func (t *transaction) useRepositorySearchReads() bool {
	return t.s.repositorySearchReads.Load() && t.console != nil && t.console.Role != "operator"
}

type repositorySearchTarget struct {
	id   int64
	repo string
}

func compareRepositorySearchTargets(a, b repositorySearchTarget) int {
	return cmp.Compare(a.id, b.id)
}

// checkMemberRepositorySearchReady verifies in the current read snapshot that
// every non-empty granted repository has a ready per-repository search index
// for the hub's current boot epoch. Empty granted repositories need no FTS table.
func (t *transaction) checkMemberRepositorySearchReady(repo string) error {
	q := `SELECT EXISTS(
 SELECT 1 FROM ConsoleRepositoryAccess grants
 LEFT JOIN RepositorySearchIndex rsi ON rsi.repository_id=grants.repository_id
 WHERE grants.account_id=? AND grants.mode IN ('ro','rw')
 AND (?='' OR grants.repository_id=?)
 AND EXISTS(SELECT 1 FROM MessageScope ms WHERE ms.repository_id=grants.repository_id)
 AND (COALESCE(rsi.ready,0)!=1 OR NOT EXISTS(SELECT 1 FROM FeatureEpoch fe JOIN Meta m ON m.id=1 WHERE fe.feature='repository_search' AND fe.boot_epoch=m.boot_epoch))
)`
	var unready bool
	if err := t.row(q, t.console.ID, repo, repo).Scan(&unready); err != nil {
		return err
	}
	if unready {
		return fail("unavailable", "repository search index is being built")
	}
	return nil
}

// nextMemberRepositorySearchChunk keysets through the account's own grants by
// (account_id, repository_id) in bounded 16-catalog batches so searches never
// materialize or allocate per-grant state across large grant lists.
func (t *transaction) nextMemberRepositorySearchChunk(repo, afterRepo string) ([]repositorySearchTarget, error) {
	q := `SELECT rsi.id,grants.repository_id
 FROM ConsoleRepositoryAccess grants
 JOIN RepositorySearchIndex rsi ON rsi.repository_id=grants.repository_id
 WHERE grants.account_id=? AND grants.mode IN ('ro','rw')
 AND (?='' OR grants.repository_id=?)
 AND grants.repository_id>? AND rsi.ready=1
 AND EXISTS(SELECT 1 FROM MessageScope ms WHERE ms.repository_id=grants.repository_id)
 ORDER BY grants.repository_id LIMIT ?`
	rows, err := t.rows(q, t.console.ID, repo, repo, afterRepo, repositorySearchQueryChunk)
	if err != nil {
		return nil, err
	}
	var chunk []repositorySearchTarget
	for rows.Next() {
		var target repositorySearchTarget
		rows.Scan(&target.id, &target.repo)
		chunk = append(chunk, target)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	return chunk, nil
}

type repositoryMessageCandidate struct {
	id         string
	created    int64
	target     repositorySearchTarget
	arrivalSeq int64
}

func compareRepositoryMessageCandidates(a, b repositoryMessageCandidate) int {
	return cmp.Or(cmp.Compare(b.created, a.created), cmp.Compare(b.id, a.id), cmp.Compare(a.target.id, b.target.id))
}

func (t *transaction) repositoryMessageSearch(r Request, match string, cursor historyCursor, limit int) (map[string]any, error) {
	if match == "" {
		return nil, fail("bad_request", "invalid message search")
	}
	if err := t.checkMemberRepositorySearchReady(r.RepositoryID); err != nil {
		return nil, err
	}

	extraWhere := ""
	var extraArgs []any
	if r.Agent != "" {
		participant, participantArgs := t.consoleThreadParticipant(r.RepositoryID, r.Agent)
		extraWhere += " AND " + participant
		extraArgs = append(extraArgs, participantArgs...)
	}
	if r.Before != "" {
		extraWhere += " AND (m.created_ms<? OR (m.created_ms=? AND m.message_id<?))"
		extraArgs = append(extraArgs, cursor.At, cursor.At, cursor.ID)
	}

	var candidates []repositoryMessageCandidate
	for afterRepo := ""; ; {
		chunk, err := t.nextMemberRepositorySearchChunk(r.RepositoryID, afterRepo)
		if err != nil {
			return nil, err
		}
		if len(chunk) == 0 {
			break
		}
		afterRepo = chunk[len(chunk)-1].repo
		branches := make([]string, 0, len(chunk))
		var args []any
		for idx, target := range chunk {
			table, _ := repositorySearchNames(target.id)
			branches = append(branches, `SELECT message_id,created_ms,?,arrival_seq FROM (
 SELECT m.message_id,m.created_ms,m.arrival_seq
 FROM `+table+`
 CROSS JOIN MessageScope m ON m.repository_id=? AND m.arrival_seq=`+table+`.rowid AND m.search_indexed=1
 WHERE `+table+` MATCH ?`+extraWhere+`
 ORDER BY m.created_ms DESC,m.message_id DESC LIMIT ?)`)
			args = append(args, idx, target.repo, match)
			args = append(args, extraArgs...)
			args = append(args, limit+1)
		}
		rows, err := t.rows(strings.Join(branches, " UNION ALL "), args...)
		if err != nil {
			return nil, matchError(err)
		}
		for rows.Next() {
			var id string
			var created, arrivalSeq int64
			var idx int
			rows.Scan(&id, &created, &idx, &arrivalSeq)
			candidates = append(candidates, repositoryMessageCandidate{
				id: id, created: created, target: chunk[idx], arrivalSeq: arrivalSeq,
			})
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, matchError(err)
		}
		slices.SortFunc(candidates, compareRepositoryMessageCandidates)
		candidates = slices.CompactFunc(candidates, func(a, b repositoryMessageCandidate) bool {
			return a.id == b.id
		})
		if len(candidates) > limit+1 {
			candidates = candidates[:limit+1]
		}
	}

	if len(candidates) == 0 {
		return map[string]any{"results": []map[string]any{}}, nil
	}

	hasNext := len(candidates) > limit
	winners := candidates
	if hasNext {
		winners = candidates[:limit]
	}

	seqsByTarget := make(map[repositorySearchTarget][]int64, min(len(winners), repositorySearchQueryChunk))
	for _, w := range winners {
		seqsByTarget[w.target] = append(seqsByTarget[w.target], w.arrivalSeq)
	}

	byID := make(map[string]map[string]any, len(winners))
	for _, target := range slices.SortedFunc(maps.Keys(seqsByTarget), compareRepositorySearchTargets) {
		table, _ := repositorySearchNames(target.id)
		rawSeqs, _ := json.Marshal(seqsByTarget[target])
		q := `SELECT m.id,m.thread_id,m.subject,snippet(` + table + `,-1,'','','…',16),m.created_ms,` + mailAgentLabel + `,
 COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')
 FROM ` + table + `
 CROSS JOIN MessageScope ms ON ms.repository_id=? AND ms.arrival_seq=` + table + `.rowid AND ms.search_indexed=1
 CROSS JOIN Message m ON m.id=ms.message_id
 JOIN Execution e ON e.id=m.sender_execution_id
 JOIN Agent a ON a.id=e.agent_id
 WHERE ` + table + ` MATCH ? AND +` + table + `.rowid IN (SELECT value FROM json_each(?))`
		rows, err := t.rows(q, target.repo, match, string(rawSeqs))
		if err != nil {
			return nil, matchError(err)
		}
		for rows.Next() {
			var message, thread, subject, snippet, sender, accountID, username, displayName, correspondence, connector string
			var created int64
			rows.Scan(&message, &thread, &subject, &snippet, &created, &sender, &accountID, &username, &displayName, &correspondence, &connector)
			hit := map[string]any{
				"message_id": message,
				"thread_id":  thread,
				"subject":    subject,
				"snippet":    trimSearchSnippet(snippet),
				"sender":     sender,
				"created_at": time.UnixMilli(created).UTC().Format(time.RFC3339Nano),
			}
			messageAttribution(accountID, username, displayName, correspondence, connector, hit)
			byID[message] = hit
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, matchError(err)
		}
	}

	results := make([]map[string]any, 0, len(winners))
	for _, w := range winners {
		results = append(results, byID[w.id])
		cursor.At, cursor.ID = w.created, w.id
	}
	page := map[string]any{"results": results}
	if hasNext {
		raw, _ := json.Marshal(cursor)
		page["next"] = base64.RawURLEncoding.EncodeToString(raw)
	}
	return page, t.markPeople(byID)
}

type threadsNewestRow struct {
	id    string
	count int64
	at    int64
}

func compareThreadsNewestRows(a, b threadsNewestRow) int {
	return cmp.Or(cmp.Compare(b.at, a.at), cmp.Compare(b.id, a.id))
}

func (t *transaction) threadsNewestQuery(r Request, matchClause string, matchArgs []any, limit int) (string, []any) {
	source, sourceArgs := t.scopedMessageFrom("m", r.RepositoryID)
	return t.threadsNewestQueryWithSource("", nil, source, sourceArgs, r, matchClause, matchArgs, limit)
}

func (t *transaction) threadsNewestQueryWithSource(prefix string, prefixArgs []any, source string, sourceArgs []any, r Request, matchClause string, matchArgs []any, limit int) (string, []any) {
	q := prefix + `SELECT m.thread_id,COUNT(*),MAX(m.created_ms) FROM ` + source + ` WHERE 1=1` + matchClause
	args := append(append(append([]any{}, prefixArgs...), sourceArgs...), matchArgs...)
	if r.Agent != "" {
		participant, participantArgs := t.consoleThreadParticipant(r.RepositoryID, r.Agent)
		q += " AND " + participant
		args = append(args, participantArgs...)
	}
	if r.ToYou {
		q += threadsToYouSQL
		args = append(args, t.console.ID, r.RepositoryID, r.RepositoryID)
	}
	if r.Unread {
		unread, unreadArgs := t.threadsUnreadSQL(r)
		q += unread
		args = append(args, unreadArgs...)
	}
	q += " GROUP BY m.thread_id"
	if r.Before != "" {
		// A thread cursor continues after that thread in the list's own order: by its last
		// message visible in this view, then by thread id, so threads that share the
		// cursor's millisecond are neither skipped nor repeated (gap review A15). A cursor
		// that names no thread is a millisecond timestamp, as before.
		cursorSource, cursorArgs := t.scopedMessageFrom("mc", r.RepositoryID, r.Before)
		cursor := " FROM " + cursorSource + " WHERE mc.thread_id=?"
		at := "COALESCE((SELECT MAX(mc.created_ms)" + cursor + "),CAST(? AS INTEGER))"
		q += " HAVING MAX(m.created_ms)<" + at + " OR (MAX(m.created_ms)=" + at + " AND m.thread_id<? AND EXISTS(SELECT 1" + cursor + "))"
		for range 2 {
			args = append(append(args, cursorArgs...), r.Before, r.Before)
		}
		args = append(args, r.Before)
		args = append(append(args, cursorArgs...), r.Before)
	}
	// One more than the page is read, to tell whether another page follows.
	q += " ORDER BY MAX(m.created_ms) DESC,m.thread_id DESC LIMIT ?"
	args = append(args, limit+1)
	return q, args
}

func (t *transaction) readThreadsNewestRows(q string, args []any) ([]threadsNewestRow, error) {
	rows, err := t.rows(q, args...)
	if err != nil {
		return nil, matchError(err)
	}
	var out []threadsNewestRow
	for rows.Next() {
		var row threadsNewestRow
		rows.Scan(&row.id, &row.count, &row.at)
		out = append(out, row)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, matchError(err)
	}
	return out, nil
}

func formatThreadsNewestPage(rows []threadsNewestRow, limit int) ([]map[string]any, string) {
	nextCursor := ""
	if len(rows) > limit {
		rows = rows[:limit]
		nextCursor = rows[limit-1].id
	}
	out := make([]map[string]any, 0, len(rows))
	for _, row := range rows {
		out = append(out, map[string]any{
			"id":      row.id,
			"count":   row.count,
			"last_at": timestamp(sql.NullInt64{Int64: row.at, Valid: true}),
			"unread":  int64(0),
		})
	}
	return out, nextCursor
}

func (t *transaction) repositorySearchThreads(r Request, match string, limit int) ([]map[string]any, string, error) {
	if err := t.checkMemberRepositorySearchReady(r.RepositoryID); err != nil {
		return nil, "", err
	}
	source := `(SELECT DISTINCT msg_scope.message_id
 FROM hit_threads
 CROSS JOIN ConsoleRepositoryAccess grants ON grants.account_id=? AND grants.mode IN ('ro','rw') AND (?='' OR grants.repository_id=?)
 CROSS JOIN MessageScope msg_scope ON msg_scope.repository_id=grants.repository_id AND msg_scope.thread_id=hit_threads.thread_id) picked_scope
 CROSS JOIN Message m ON m.id=picked_scope.message_id`
	sourceArgs := []any{t.console.ID, r.RepositoryID, r.RepositoryID}

	var merged []threadsNewestRow
	for afterRepo := ""; ; {
		chunk, err := t.nextMemberRepositorySearchChunk(r.RepositoryID, afterRepo)
		if err != nil {
			return nil, "", err
		}
		if len(chunk) == 0 {
			break
		}
		afterRepo = chunk[len(chunk)-1].repo
		branches := make([]string, 0, len(chunk))
		var ftsArgs []any
		for _, target := range chunk {
			table, _ := repositorySearchNames(target.id)
			branches = append(branches, `SELECT ms.thread_id FROM `+table+` CROSS JOIN MessageScope ms ON ms.repository_id=? AND ms.arrival_seq=`+table+`.rowid AND ms.search_indexed=1 WHERE `+table+` MATCH ?`)
			ftsArgs = append(ftsArgs, target.repo, match)
		}
		prefix := "WITH hit_threads(thread_id) AS MATERIALIZED (" + strings.Join(branches, " UNION ") + ") "
		q, args := t.threadsNewestQueryWithSource(prefix, ftsArgs, source, sourceArgs, r, "", nil, limit)
		chunkRows, err := t.readThreadsNewestRows(q, args)
		if err != nil {
			return nil, "", err
		}
		merged = append(merged, chunkRows...)
		slices.SortFunc(merged, compareThreadsNewestRows)
		merged = slices.CompactFunc(merged, func(a, b threadsNewestRow) bool {
			return a.id == b.id
		})
		if len(merged) > limit+1 {
			merged = merged[:limit+1]
		}
	}
	out, nextCursor := formatThreadsNewestPage(merged, limit)
	return out, nextCursor, nil
}

type repositoryThreadHit struct {
	target     repositorySearchTarget
	arrivalSeq int64
	created    int64
	id         string
}

func (h repositoryThreadHit) before(other repositoryThreadHit) bool {
	return cmp.Or(cmp.Compare(other.created, h.created), cmp.Compare(other.id, h.id), cmp.Compare(h.target.id, other.target.id)) < 0
}

func (t *transaction) repositoryThreadMatches(threads map[string]map[string]any, match, repo string) error {
	ids, _ := json.Marshal(slices.Collect(maps.Keys(threads)))
	best := make(map[string]repositoryThreadHit, len(threads))
	for afterRepo := ""; ; {
		chunk, err := t.nextMemberRepositorySearchChunk(repo, afterRepo)
		if err != nil {
			return err
		}
		if len(chunk) == 0 {
			break
		}
		afterRepo = chunk[len(chunk)-1].repo
		branches := make([]string, 0, len(chunk))
		var args []any
		for idx, target := range chunk {
			table, _ := repositorySearchNames(target.id)
			branches = append(branches, `SELECT ms.thread_id,?,ms.arrival_seq,ms.created_ms,ms.message_id
 FROM `+table+`
 CROSS JOIN MessageScope ms ON ms.repository_id=? AND ms.arrival_seq=`+table+`.rowid AND ms.search_indexed=1
 WHERE `+table+` MATCH ? AND ms.thread_id IN (SELECT value FROM json_each(?))`)
			args = append(args, idx, target.repo, match, string(ids))
		}
		rows, err := t.rows(strings.Join(branches, " UNION ALL "), args...)
		if err != nil {
			return matchError(err)
		}
		for rows.Next() {
			var threadID string
			var idx int
			var arrivalSeq, created int64
			var id string
			rows.Scan(&threadID, &idx, &arrivalSeq, &created, &id)
			hit := repositoryThreadHit{target: chunk[idx], arrivalSeq: arrivalSeq, created: created, id: id}
			if known, found := best[threadID]; !found || hit.before(known) {
				best[threadID] = hit
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return matchError(err)
		}
	}

	seqsByTarget := make(map[repositorySearchTarget][]int64, len(best))
	for _, hit := range best {
		seqsByTarget[hit.target] = append(seqsByTarget[hit.target], hit.arrivalSeq)
	}
	for _, target := range slices.SortedFunc(maps.Keys(seqsByTarget), compareRepositorySearchTargets) {
		table, _ := repositorySearchNames(target.id)
		rawSeqs, _ := json.Marshal(seqsByTarget[target])
		q := `SELECT ms.thread_id,ms.id,` + mailAgentLabel + `,ms.created_ms,snippet(` + table + `,-1,'','','…',16),COALESCE(ms.sender_account_id,''),COALESCE(ms.sender_username,''),COALESCE(ms.sender_display_name,''),COALESCE(ms.sender_correspondence_locale,''),COALESCE(ms.sender_connector,'')
 FROM ` + table + `
 CROSS JOIN MessageScope scope ON scope.repository_id=? AND scope.arrival_seq=` + table + `.rowid AND scope.search_indexed=1
 CROSS JOIN Message ms ON ms.id=scope.message_id
 JOIN Execution e ON e.id=ms.sender_execution_id
 JOIN Agent a ON a.id=e.agent_id
 WHERE ` + table + ` MATCH ? AND +` + table + `.rowid IN (SELECT value FROM json_each(?))`
		rows, err := t.rows(q, target.repo, match, string(rawSeqs))
		if err != nil {
			return matchError(err)
		}
		for rows.Next() {
			var threadID, messageID, sender, snippet, accountID, username, displayName, correspondence, connector string
			var created int64
			rows.Scan(&threadID, &messageID, &sender, &created, &snippet, &accountID, &username, &displayName, &correspondence, &connector)
			hit := map[string]any{
				"message_id": messageID,
				"sender":     sender,
				"created_at": timestamp(sql.NullInt64{Int64: created, Valid: true}),
				"snippet":    trimSearchSnippet(snippet),
			}
			messageAttribution(accountID, username, displayName, correspondence, connector, hit)
			threads[threadID]["match"] = hit
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return matchError(err)
		}
	}
	return nil
}

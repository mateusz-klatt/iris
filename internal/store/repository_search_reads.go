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

// memberRepositorySearchTargets resolves the per-repository search indexes in
// the same read snapshot as the caller's grants and MessageScope check. An
// empty granted repository needs no FTS table; any non-empty granted
// repository without a current, ready index fails the search with unavailable.
func (t *transaction) memberRepositorySearchTargets(repo string) ([]repositorySearchTarget, error) {
	q := `SELECT grants.repository_id,COALESCE(rsi.id,0),
 COALESCE(rsi.ready,0)=1 AND (SELECT boot_epoch FROM FeatureEpoch WHERE feature='repository_search')=(SELECT boot_epoch FROM Meta WHERE id=1),
 EXISTS(SELECT 1 FROM MessageScope ms WHERE ms.repository_id=grants.repository_id)
 FROM ConsoleRepositoryAccess grants
 LEFT JOIN RepositorySearchIndex rsi ON rsi.repository_id=grants.repository_id
 WHERE grants.account_id=? AND grants.mode IN ('ro','rw')`
	args := []any{t.console.ID}
	if repo != "" {
		q += " AND grants.repository_id=?"
		args = append(args, repo)
	}
	q += " ORDER BY rsi.id,grants.repository_id"
	rows, err := t.rows(q, args...)
	if err != nil {
		return nil, err
	}
	var targets []repositorySearchTarget
	var unready bool
	for rows.Next() {
		var repoID string
		var id int64
		var ready, hasMail bool
		rows.Scan(&repoID, &id, &ready, &hasMail)
		if !hasMail {
			continue
		}
		if !ready {
			unready = true
			break
		}
		targets = append(targets, repositorySearchTarget{id: id, repo: repoID})
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	if unready {
		return nil, fail("unavailable", "repository search index is being built")
	}
	return targets, nil
}

type repositoryMessageCandidate struct {
	id         string
	created    int64
	targetIdx  int
	arrivalSeq int64
}

func compareRepositoryMessageCandidates(a, b repositoryMessageCandidate) int {
	return cmp.Or(cmp.Compare(b.created, a.created), cmp.Compare(b.id, a.id))
}

func (t *transaction) repositoryMessageSearch(r Request, match string, cursor historyCursor, limit int) (map[string]any, error) {
	if match == "" {
		return nil, fail("bad_request", "invalid message search")
	}
	targets, err := t.memberRepositorySearchTargets(r.RepositoryID)
	if err != nil {
		return nil, err
	}
	if len(targets) == 0 {
		return map[string]any{"results": []map[string]any{}}, nil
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
	seen := make(map[string]struct{}, limit+1)
	for start := 0; start < len(targets); start += repositorySearchQueryChunk {
		end := min(start+repositorySearchQueryChunk, len(targets))
		branches := make([]string, 0, end-start)
		var args []any
		for idx := start; idx < end; idx++ {
			target := targets[idx]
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
			var c repositoryMessageCandidate
			rows.Scan(&c.id, &c.created, &c.targetIdx, &c.arrivalSeq)
			if _, dup := seen[c.id]; !dup {
				seen[c.id] = struct{}{}
				candidates = append(candidates, c)
			}
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, matchError(err)
		}
		slices.SortFunc(candidates, compareRepositoryMessageCandidates)
		if len(candidates) > limit+1 {
			for _, dropped := range candidates[limit+1:] {
				delete(seen, dropped.id)
			}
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

	seqsByTarget := make([][]int64, len(targets))
	for _, w := range winners {
		seqsByTarget[w.targetIdx] = append(seqsByTarget[w.targetIdx], w.arrivalSeq)
	}

	byID := make(map[string]map[string]any, len(winners))
	for idx, seqs := range seqsByTarget {
		if len(seqs) == 0 {
			continue
		}
		target := targets[idx]
		table, _ := repositorySearchNames(target.id)
		rawSeqs, _ := json.Marshal(seqs)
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
	source, args := t.scopedMessageFrom("m", r.RepositoryID)
	q := `SELECT m.thread_id,COUNT(*),MAX(m.created_ms) FROM ` + source + ` WHERE 1=1` + matchClause
	args = append(args, matchArgs...)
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

func (t *transaction) repositorySearchThreads(r Request, match string, targets []repositorySearchTarget, limit int) ([]map[string]any, string, error) {
	if len(targets) == 0 {
		return []map[string]any{}, "", nil
	}
	var merged []threadsNewestRow
	seen := make(map[string]struct{}, limit+1)
	for start := 0; start < len(targets); start += repositorySearchQueryChunk {
		end := min(start+repositorySearchQueryChunk, len(targets))
		branches := make([]string, 0, end-start)
		var matchArgs []any
		for _, target := range targets[start:end] {
			table, _ := repositorySearchNames(target.id)
			branches = append(branches, `SELECT ms.thread_id FROM `+table+` CROSS JOIN MessageScope ms ON ms.repository_id=? AND ms.arrival_seq=`+table+`.rowid AND ms.search_indexed=1 WHERE `+table+` MATCH ?`)
			matchArgs = append(matchArgs, target.repo, match)
		}
		q, args := t.threadsNewestQuery(r, " AND m.thread_id IN ("+strings.Join(branches, " UNION ")+")", matchArgs, limit)
		chunkRows, err := t.readThreadsNewestRows(q, args)
		if err != nil {
			return nil, "", err
		}
		for _, row := range chunkRows {
			if _, dup := seen[row.id]; !dup {
				seen[row.id] = struct{}{}
				merged = append(merged, row)
			}
		}
		slices.SortFunc(merged, compareThreadsNewestRows)
		if len(merged) > limit+1 {
			for _, dropped := range merged[limit+1:] {
				delete(seen, dropped.id)
			}
			merged = merged[:limit+1]
		}
	}
	out, nextCursor := formatThreadsNewestPage(merged, limit)
	return out, nextCursor, nil
}

type repositoryThreadHit struct {
	targetIdx  int
	arrivalSeq int64
	created    int64
	id         string
}

func (h repositoryThreadHit) before(other repositoryThreadHit) bool {
	return cmp.Or(cmp.Compare(other.created, h.created), cmp.Compare(other.id, h.id)) < 0
}

func (t *transaction) repositoryThreadMatches(threads map[string]map[string]any, match string, targets []repositorySearchTarget) error {
	ids, _ := json.Marshal(slices.Collect(maps.Keys(threads)))
	best := make(map[string]repositoryThreadHit, len(threads))
	for start := 0; start < len(targets); start += repositorySearchQueryChunk {
		end := min(start+repositorySearchQueryChunk, len(targets))
		branches := make([]string, 0, end-start)
		var args []any
		for idx := start; idx < end; idx++ {
			target := targets[idx]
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
			var hit repositoryThreadHit
			rows.Scan(&threadID, &hit.targetIdx, &hit.arrivalSeq, &hit.created, &hit.id)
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

	seqsByTarget := make([][]int64, len(targets))
	for _, hit := range best {
		seqsByTarget[hit.targetIdx] = append(seqsByTarget[hit.targetIdx], hit.arrivalSeq)
	}
	for idx, seqs := range seqsByTarget {
		if len(seqs) == 0 {
			continue
		}
		target := targets[idx]
		table, _ := repositorySearchNames(target.id)
		rawSeqs, _ := json.Marshal(seqs)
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

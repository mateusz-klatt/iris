package store

import (
	"strconv"
	"strings"
)

// repositoryVisibleSQL is applied before grouping and pagination. A missing
// filter on a member request means the union of its explicit read grants.
func (t *transaction) repositoryVisibleSQL(column string) (string, []any) {
	if t.console == nil || t.console.Role == "operator" {
		return "1=1", nil
	}
	return `EXISTS(SELECT 1 FROM ConsoleRepositoryAccess cg WHERE cg.account_id=? AND cg.repository_id=` + column + ` AND cg.mode IN ('ro','rw'))`, []any{t.console.ID}
}

// visibleIn applies the current repository grants to ADR 048's per-message scope.
// A message counts once even when the reader can see it through several repositories.
func (t *transaction) visibleIn(alias, repo string) (string, []any) {
	if repo == "" && (t.console == nil || t.console.Role == "operator") {
		return "1=1", nil
	}
	grant, args := t.repositoryVisibleSQL("msg_scope.repository_id")
	filter := "EXISTS(SELECT 1 FROM MessageScope msg_scope WHERE msg_scope.message_id=" + alias + ".id AND " + grant
	if repo != "" {
		filter += " AND msg_scope.repository_id=?"
		args = append(args, repo)
	}
	return filter + ")", args
}

// scopedMessageFrom starts broad reads at the permitted repository scope. The
// distinct IDs keep a message visible through several repositories in one row.
// Callers still constrain thread IDs in their outer query for unscoped reads.
func (t *transaction) scopedMessageFrom(alias, repo string, threads ...string) (string, []any) {
	member := t.console != nil && t.console.Role != "operator"
	if !member && repo == "" {
		return "Message " + alias, nil
	}

	from := "MessageScope msg_scope"
	filter := "msg_scope.repository_id=?"
	args := []any{repo}
	if member {
		from = `ConsoleRepositoryAccess grants
 CROSS JOIN MessageScope msg_scope ON msg_scope.repository_id=grants.repository_id`
		filter = "grants.account_id=? AND grants.mode IN ('ro','rw')"
		args = []any{t.console.ID}
		if repo != "" {
			filter += " AND msg_scope.repository_id=?"
			args = append(args, repo)
		}
	}
	switch {
	case len(threads) == 1:
		filter += " AND msg_scope.thread_id=?"
	case len(threads) > 1:
		filter += " AND msg_scope.thread_id IN (" + strings.Repeat("?,", len(threads)-1) + "?)"
	}
	for _, thread := range threads {
		args = append(args, thread)
	}
	scope := "SELECT DISTINCT msg_scope.message_id FROM " + from + " WHERE " + filter
	return "(" + scope + ") picked_scope CROSS JOIN Message " + alias + " ON " + alias + ".id=picked_scope.message_id", args
}

// recipientVisibleSQL limits a message's delivery states to the recipients that the account can
// read. A copy that a handover settled has the state of another recipient's copy, so the account must
// be able to read both. The recipient's Agent is joined as a, and the one with that state as r.
func (t *transaction) recipientVisibleSQL() (string, []any) {
	recipient, args := t.repositoryVisibleSQL("a.repository_id")
	reader, readerArgs := t.repositoryVisibleSQL("r.repository_id")
	return recipient + " AND " + reader, append(args, readerArgs...)
}

// Account searches filter search and participant matches before selecting a
// thread. Internal unscoped observations retain the store's search contract;
// they do not create a browser principal.
func (t *transaction) consoleMatchIn(alias, repo string) (string, []any) {
	if t.console == nil {
		return "1=1", nil
	}
	return t.visibleIn(alias, repo)
}

func (t *transaction) validateConsoleThreadFilters(r Request) error {
	if t.console == nil {
		return nil
	}
	if err := t.validateConsoleThreadParticipant(r.Agent); err != nil {
		return err
	}
	if r.Before != "" && (r.Sort != "relevance" || literalMatch(r.Q) == "") {
		if _, err := strconv.ParseInt(r.Before, 10, 64); err != nil {
			from, args := t.scopedMessageFrom("mc", r.RepositoryID, r.Before)
			var known bool
			if err := t.row(`SELECT EXISTS(SELECT 1 FROM `+from+` WHERE mc.thread_id=?)`, append(args, r.Before)...).Scan(&known); err != nil {
				return err
			}
			if !known {
				return fail("not_found", "unknown thread cursor")
			}
		}
	}
	return nil
}

func (t *transaction) validateConsoleThreadParticipant(agent string) error {
	if agent == "" || agent == "human" {
		return nil
	}
	scope, args := t.repositoryVisibleSQL("a.repository_id")
	var known int
	if err := t.row(`SELECT COUNT(*) FROM Agent a WHERE (a.id=? OR a.name=?) AND `+scope, append([]any{agent, agent}, args...)...).Scan(&known); err != nil {
		return err
	}
	if known == 0 {
		return fail("not_found", "unknown participant")
	}
	return nil
}

// consoleThreadParticipant matches a participant in an envelope visible in
// this view. The whole thread remains eligible even if another envelope is
// the search hit. Scoped reads start at the permitted message IDs. Unscoped
// reads start at the participant's executions and deliveries (#778).
func (t *transaction) consoleThreadParticipant(repo, agent string) (string, []any) {
	participant := "a.name=? OR a.id=?"
	participantArgs := []any{agent, agent}
	if agent == "human" {
		// The console presents each repository's human mailbox as one participant.
		participant, participantArgs = "a.client='human'", nil
	}
	recipient, recipientArgs := t.repositoryVisibleSQL("a.repository_id")
	if t.console != nil && (t.console.Role != "operator" || repo != "") {
		from, scopeArgs := t.scopedMessageFrom("mm", repo)
		q := `m.thread_id IN (SELECT mm.thread_id FROM ` + from +
			` CROSS JOIN Execution e ON e.id=mm.sender_execution_id
 CROSS JOIN Agent a ON a.id=e.agent_id WHERE (` + participant + `)
 UNION SELECT mm.thread_id FROM ` + from +
			` CROSS JOIN Delivery d ON d.message_id=mm.id
 CROSS JOIN Agent a ON a.id=d.recipient_agent_id WHERE (` + participant + `) AND ` + recipient + `)`
		args := append(append([]any{}, scopeArgs...), participantArgs...)
		args = append(args, scopeArgs...)
		args = append(args, participantArgs...)
		return q, append(args, recipientArgs...)
	}
	visible, visibleArgs := t.consoleMatchIn("mm", repo)
	q := `m.thread_id IN (SELECT mm.thread_id FROM Agent a CROSS JOIN Execution e ON e.agent_id=a.id CROSS JOIN Message mm ON mm.sender_execution_id=e.id WHERE (` + participant + `) AND ` + visible +
		` UNION SELECT mm.thread_id FROM Delivery d CROSS JOIN Message mm ON mm.id=d.message_id WHERE d.recipient_agent_id IN (SELECT a.id FROM Agent a WHERE (` + participant + `) AND ` + recipient + `) AND ` + visible + `)`
	args := append([]any{}, participantArgs...)
	args = append(args, visibleArgs...)
	args = append(args, participantArgs...)
	args = append(args, recipientArgs...)
	args = append(args, visibleArgs...)
	return q, args
}

// Authors are immutable message facts, not a directory of account profiles.
// Only authors of this view's messages contribute to its participants.
func (t *transaction) threadAuthors(thread map[string]any, repo string) error {
	id := thread["id"].(string)
	from, args := t.scopedMessageFrom("m", repo, id)
	rows, err := t.rows(`SELECT DISTINCT m.sender_account_id,m.sender_username,m.sender_display_name,COALESCE(m.sender_correspondence_locale,'') FROM `+
		from+` WHERE m.thread_id=? AND m.sender_account_id IS NOT NULL
 ORDER BY m.sender_account_id,m.sender_username,m.sender_display_name,COALESCE(m.sender_correspondence_locale,'') LIMIT ?`,
		append(args, id, t.connectorListLimit(connectorThreadPeopleLimit))...)
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	authors := []map[string]any{}
	for rows.Next() {
		if t.connectorTruncated(thread, len(authors)+1, connectorThreadPeopleLimit) {
			break
		}
		var accountID, username, displayName, correspondence string
		rows.Scan(&accountID, &username, &displayName, &correspondence)
		author := map[string]any{}
		messageAttribution(accountID, username, displayName, correspondence, "", author)
		authors = append(authors, author)
	}
	thread["authors"] = authors
	return rows.Err()
}

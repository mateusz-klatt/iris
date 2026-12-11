package store

import "strconv"

// repositoryVisibleSQL is applied before grouping and pagination. A missing
// filter on a member request means the union of its explicit read grants.
func (t *transaction) repositoryVisibleSQL(column string) (string, []any) {
	if t.console == nil || t.console.Role == "operator" {
		return "1=1", nil
	}
	return `EXISTS(SELECT 1 FROM ConsoleRepositoryAccess cg WHERE cg.account_id=? AND cg.repository_id=` + column + ` AND cg.mode IN ('ro','rw'))`, []any{t.console.ID}
}

// seesAllMail is true for the internal unscoped view and for operators, the callers
// no message is hidden from. Only they may search the shared full-text index, whose
// cost and BM25 statistics depend on every message in it (issue #665).
func (t *transaction) seesAllMail() bool {
	return t.console == nil || t.console.Role == "operator"
}

// visibleRows narrows a member's search to the messages of the repositories it may read,
// found through their indexes, so that it does not read every other message only to set
// it aside. visibleIn still decides what the member sees.
func (t *transaction) visibleRows(alias string) (string, []any) {
	return alias + `.rowid IN (SELECT mv.rowid FROM ConsoleRepositoryAccess gv JOIN Message mv ON mv.repository_id=gv.repository_id WHERE gv.account_id=? AND gv.mode IN ('ro','rw')
 UNION SELECT mv.rowid FROM ConsoleRepositoryAccess gv JOIN Agent av ON av.repository_id=gv.repository_id JOIN Delivery dv ON dv.recipient_agent_id=av.id JOIN Message mv ON mv.id=dv.message_id WHERE gv.account_id=? AND gv.mode IN ('ro','rw'))`, []any{t.console.ID, t.console.ID}
}

// visibleIn combines ADR 004's per-message envelope with the account predicate;
// a reply or a shared thread identifier never widens the repository grant.
func (t *transaction) visibleIn(alias, repo string) (string, []any) {
	filter, filterArgs := visibleIn(alias, repo)
	origin, originArgs := t.repositoryVisibleSQL(alias + ".repository_id")
	recipient, recipientArgs := t.repositoryVisibleSQL("av.repository_id")
	return "(" + filter + ") AND (" + origin + " OR EXISTS(SELECT 1 FROM Delivery dv JOIN Agent av ON av.id=dv.recipient_agent_id WHERE dv.message_id=" + alias + ".id AND " + recipient + "))", append(append(filterArgs, originArgs...), recipientArgs...)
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
			visible, args := t.visibleIn("mc", r.RepositoryID)
			var known int
			if err := t.row(`SELECT COUNT(*) FROM Message mc WHERE mc.thread_id=? AND `+visible, append([]any{r.Before}, args...)...).Scan(&known); err != nil {
				return err
			}
			if known == 0 {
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
// the search hit.
func (t *transaction) consoleThreadParticipant(repo, agent string) (string, []any) {
	participant := "a.name=? OR a.id=?"
	participantArgs := []any{agent, agent}
	if agent == "human" {
		// The console presents each repository's human mailbox as one participant.
		participant, participantArgs = "a.client='human'", nil
	}
	visible, visibleArgs := t.consoleMatchIn("mm", repo)
	recipient, recipientArgs := t.repositoryVisibleSQL("a.repository_id")
	q := `m.thread_id IN (SELECT mm.thread_id FROM Message mm JOIN Execution e ON e.id=mm.sender_execution_id JOIN Agent a ON a.id=e.agent_id WHERE (` + participant + `) AND ` + visible +
		` UNION SELECT mm.thread_id FROM Message mm JOIN Delivery d ON d.message_id=mm.id JOIN Agent a ON a.id=d.recipient_agent_id WHERE (` + participant + `) AND ` + visible + ` AND ` + recipient + `)`
	args := append([]any{}, participantArgs...)
	args = append(args, visibleArgs...)
	args = append(args, participantArgs...)
	args = append(args, visibleArgs...)
	args = append(args, recipientArgs...)
	return q, args
}

// Authors are immutable message facts, not a directory of account profiles.
// Only authors of this view's messages contribute to its participants.
func (t *transaction) threadAuthors(thread map[string]any, visible string, args []any) error {
	rows, err := t.rows(`SELECT DISTINCT m.sender_account_id,m.sender_username,m.sender_display_name,COALESCE(m.sender_correspondence_locale,'') FROM Message m WHERE m.thread_id=? AND m.sender_account_id IS NOT NULL AND `+visible+` ORDER BY m.sender_account_id,m.sender_username,m.sender_display_name,COALESCE(m.sender_correspondence_locale,'') LIMIT ?`, append(append([]any{thread["id"]}, args...), t.connectorListLimit(connectorThreadPeopleLimit))...)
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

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

// visibleIn combines ADR 004's per-message envelope with the account predicate;
// a reply or a shared thread identifier never widens the repository grant.
func (t *transaction) visibleIn(alias, repo string) (string, []any) {
	filter, filterArgs := visibleIn(alias, repo)
	origin, originArgs := t.repositoryVisibleSQL(alias + ".repository_id")
	recipient, recipientArgs := t.repositoryVisibleSQL("av.repository_id")
	return "(" + filter + ") AND (" + origin + " OR EXISTS(SELECT 1 FROM Delivery dv JOIN Agent av ON av.id=dv.recipient_agent_id WHERE dv.message_id=" + alias + ".id AND " + recipient + "))", append(append(filterArgs, originArgs...), recipientArgs...)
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
// the search hit. CROSS JOIN makes SQLite start at the participant and read only
// its own mail. Left to choose, it read every message and every delivery (#778).
// The list of mailboxes asks for access once for each of them. As a condition of
// the join, SQLite asked again for every delivery.
func (t *transaction) consoleThreadParticipant(repo, agent string) (string, []any) {
	participant := "a.name=? OR a.id=?"
	participantArgs := []any{agent, agent}
	if agent == "human" {
		// The console presents each repository's human mailbox as one participant.
		participant, participantArgs = "a.client='human'", nil
	}
	visible, visibleArgs := t.consoleMatchIn("mm", repo)
	recipient, recipientArgs := t.repositoryVisibleSQL("a.repository_id")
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

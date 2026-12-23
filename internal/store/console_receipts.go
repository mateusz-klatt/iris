package store

import "database/sql"

// consoleReceipts observes shared delivery state without ACKing it. An author
// has exactly the same current repository scope as every other account reader.
func (t *transaction) consoleReceipts(r Request) (map[string]any, error) {
	visible, visibleArgs := t.visibleIn("m", r.RepositoryID)
	originScope, originArgs := t.repositoryVisibleSQL("m.repository_id")
	var repo, client, account, username, display, correspondence, connector string
	err := t.row(`SELECT CASE WHEN `+originScope+` THEN m.repository_id ELSE '' END,x.client,
 COALESCE(m.sender_account_id,''),COALESCE(m.sender_username,''),COALESCE(m.sender_display_name,''),COALESCE(m.sender_correspondence_locale,''),COALESCE(m.sender_connector,'')
 FROM Message m JOIN Execution x ON x.id=m.sender_execution_id WHERE m.id=? AND `+visible,
		append(append(originArgs, r.Key), visibleArgs...)...).Scan(&repo, &client, &account, &username, &display, &correspondence, &connector)
	if err != nil {
		return nil, missing(err, "unknown message")
	}
	recipientScope, recipientArgs := t.recipientVisibleSQL()
	rows, err := t.rows(`SELECT d.id,`+mailAgentLabel+`,a.repository_id,d.state,COALESCE(d.handled_ms,d.acked_ms),`+duplicateOfLabel+`
 FROM DeliveryState d JOIN Agent a ON a.id=d.recipient_agent_id JOIN Agent r ON r.id=d.reader_agent_id WHERE d.message_id=? AND `+recipientScope+` ORDER BY a.name,d.id`, append([]any{r.Key}, recipientArgs...)...)
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	recipients := []map[string]any{}
	for rows.Next() {
		var delivery, name, repository, state, duplicateOf string
		var at sql.NullInt64
		rows.Scan(&delivery, &name, &repository, &state, &at, &duplicateOf)
		recipient := map[string]any{"id": delivery, "recipient": name, "repository_id": repository, "state": state, "at": timestamp(at)}
		putText(recipient, "duplicate_of", duplicateOf)
		recipients = append(recipients, recipient)
	}
	out := map[string]any{"message_id": r.Key, "recipients": recipients}
	messageAttribution(account, username, display, correspondence, connector, out)
	if repo != "" {
		out["repository_id"] = repo
		if client == "human" {
			out["reply_address"] = "human:" + repo
		}
	}
	if err = rows.Err(); err != nil {
		return nil, err
	}
	return out, t.markPeople(map[string]map[string]any{r.Key: out})
}

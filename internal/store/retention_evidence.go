package store

const migrationAgentEndEvidenceSQL = `UPDATE Agent SET latest_terminal_state='ended',latest_terminal_ms=?
 WHERE (SELECT state FROM Execution WHERE agent_id=Agent.id ORDER BY rowid DESC LIMIT 1)='ended'`

const recordAgentTerminalStateSQL = `UPDATE Agent SET latest_terminal_state=x.state,latest_terminal_ms=?
 FROM Execution x WHERE x.id=? AND Agent.id=x.agent_id AND Agent.retired_ms IS NULL
 AND x.rowid=(SELECT rowid FROM Execution WHERE agent_id=Agent.id ORDER BY rowid DESC LIMIT 1)`

func (t *transaction) recordAgentTerminalState(execution string, now int64) error {
	_, err := t.execQuiet(recordAgentTerminalStateSQL, now, execution)
	return err
}

func (t *transaction) recordEmptyRepositories(now int64) error {
	_, err := t.execQuiet(`UPDATE Repository SET empty_since_ms=? WHERE empty_since_ms IS NULL
 AND id IN (SELECT id FROM RetentionEmptyRepository)`, now)
	return err
}

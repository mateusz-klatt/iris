package store

import "time"

const slowWriteThreshold = 500 * time.Millisecond

// SlowWrite describes one transaction that held the writer for longer than the threshold.
// Wait covers the queue. Held includes post-commit publication and connection cleanup.
type SlowWrite struct {
	Operation           string
	Wait, Held          time.Duration
	Begin, Body, Commit time.Duration
	Failed              bool
}

// SetSlowWriteObserver observes slow writes after releasing the writer lock.
func (s *Store) SetSlowWriteObserver(observe func(SlowWrite)) {
	s.mu.Lock()
	defer s.mu.Unlock()
	s.observeSlowWrite = observe
}

// callWriteOperation admits only fixed dispatch names to the diagnostic. In particular,
// a caller's unknown operation still takes the existing error path without logging its text.
func callWriteOperation(operation string) string {
	switch operation {
	case "ack", "agent_presence", "agents", "agents_page", "bind", "check",
		"claim", "claim_batch", "claim_files", "claim_resource", "claims", "contact",
		"delegate_accept", "delegate_invite", "delegate_release", "end", "events", "expire",
		"forget", "heartbeat", "history", "hooks_seen", "inbox", "inbox_receipt",
		"merge", "merge_outside", "messages", "monitor_cursor", "policy", "read_body",
		"read_message_body", "receipts", "reconcile", "reconcile_scoped", "release", "sessions",
		"sessions_end", "sessions_outside", "status", "succeed", "thread", "touch",
		"touch_files", "ui_access", "ui_doctor_put", "ui_mail", "ui_messages", "ui_presence",
		"ui_read_to_you", "ui_resource_remove", "ui_revoke", "unalias", "validate", "vote_cast",
		"vote_open", "votes":
		return operation
	default:
		return "unknown"
	}
}

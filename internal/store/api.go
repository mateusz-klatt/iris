package store

import (
	"context"
	"database/sql"
	"errors"
	"fmt"
	"math"

	"github.com/mateusz-klatt/iris/internal/buildinfo"
)

// Call dispatches a domain operation. Writers use BEGIN IMMEDIATE under Store.mu
// (one transaction per batch for ui_read). Pure console reads use a query_only
// BEGIN DEFERRED snapshot without acquiring Store.mu, and agent history/thread
// reads check liveness in a short writer transaction before reading their snapshot
// outside Store.mu (ADR 048).
func (s *Store) Call(ctx context.Context, operation string, raw Request) (map[string]any, error) {
	if operation == "ui_read" {
		return s.readThread(ctx, raw)
	}
	if operation == "history" || operation == "thread" {
		return s.callAgentHistory(ctx, operation, raw)
	}
	if isConsoleReadOperation(operation) {
		return s.callRead(ctx, operation, raw)
	}
	if operation == "reconcile" {
		if out, ok := s.readUnchangedShell(ctx, raw); ok {
			return out, nil
		}
	}
	var out map[string]any
	var refused *Error
	var change *GenerationChange
	err := s.transact(ctx, callWriteOperation(operation), func(t *transaction) error {
		r, changed := raw.withoutRemoteCredentials()
		if changed {
			t.legacyRemoteRequest = &raw
		}
		principal, authorized := ctx.Value(authorizationKey{}).(Principal)
		if authorized {
			if err := t.authorize(principal, operation, r); err != nil {
				return err
			}
		}
		// Expiry runs before every operation except merge, so each one decides on
		// current leases, claims and receipts in its own snapshot. The named operation
		// "expire" runs it too: the hub's stream worker calls it once a second so
		// time-driven changes wake streams when no client calls. With no stream
		// connected, this sweep stops; those transitions wait for another operation.
		// Within Call, only "expire" also cleans up console sessions by their expiry time.
		// A merge plan and a refused merge must leave even expired leases and
		// delivery attempts untouched. The merge checks liveness without expiring.
		// An unalias plan likewise changes nothing. A console or connector send runs it
		// itself once its checks and limits pass (consoleSend), so a refused or repeated
		// send does no expiry work under the writer lock.
		consoleSend := t.console != nil && (operation == "ui_messages" || operation == "ui_mail")
		if operation != "merge" && operation != "merge_outside" && operation != "unalias" && operation != "succeed" && !consoleSend {
			if err := t.expire(); err != nil {
				return err
			}
		}
		// Long-lived clients may still carry a repository id retired by an
		// operator merge. Their stable Execution determines local read scope.
		// The fleet directory (agents with all) checks that Execution only for a
		// host-bound credential; an owner or legacy token keeps the earlier
		// behaviour and never answers lost there (ADR 040 compatibility). Its
		// filtered form is newer than that rule and always checks it.
		if (operation == "claims" || operation == "agents_page" || (operation == "agents" && (!r.All || t.boundHost != ""))) && r.ExecutionID != "" {
			e, err := t.live(r.ExecutionID, r.Generation)
			if err != nil {
				return err
			}
			r.RepositoryID = e.Repo
		}
		registers := operation == "sessions" || operation == "sessions_outside" || operation == "succeed"
		registersShell := shellSession(operation, r)
		var err error
		switch operation {
		case "delegate_invite", "delegate_accept", "delegate_release", "touch", "touch_files", "claim", "claim_files", "claim_batch", "claim_resource", "release", "messages", "vote_open", "vote_cast", "ack", "end", "heartbeat", "reconcile", "reconcile_scoped", "inbox_receipt", "agent_presence":
			// A shell reconcile that names its session registers it first, and a first
			// registration has no generation to give.
			if r.Generation <= 0 && !registersShell {
				return fail("bad_request", "generation is required")
			}
		}
		switch operation {
		case "expire":
			// Session cleanup belongs to shared maintenance, not unrelated domain
			// calls. Authorization independently rejects sessions at their deadline.
			_, err = t.exec(expireConsoleSessionsSQL, t.s.clock.Now().UnixMilli())
			out = map[string]any{}
		case "ui_messages", "ui_revoke", "ui_doctor_put":
			if t.console != nil && operation == "ui_messages" {
				out, err = t.consoleSend(r)
			} else {
				out, err = t.operator(operation, r)
			}
			if err == nil && t.console != nil && operation == "ui_revoke" {
				err = t.consoleAction(t.console.ID, "", operation)
			}
		case "ui_mail", "ui_read_to_you":
			if t.console == nil {
				return fail("forbidden", "a console account session is required")
			}
			if operation == "ui_mail" {
				out, err = t.consoleSend(r)
			} else {
				out, err = t.readToYou(r)
			}
		case "reconcile", "reconcile_scoped":
			if err = scopeFits(operation, r); err != nil {
				return err
			}
			if registersShell {
				out, err = t.shellSession(&r)
			} else {
				out, err = t.reconcile(r)
			}
		case "check":
			out, err = t.check(r)
		case "sessions":
			out, err = t.session(r)
		case "sessions_outside":
			out, err = t.sessionOutside(r)
		case "sessions_end":
			out, err = t.sessionEnd(r)
		case "succeed":
			out, err = t.succeed(r)
		case "bind":
			out, err = t.bind(r)
		case "heartbeat":
			out, err = t.heartbeat(r)
		case "end":
			out, err = t.end(r)
		case "touch":
			out, err = t.touch(r)
		case "touch_files":
			out, err = t.touchFiles(r)
		case "claim":
			out, err = t.explicit(r)
		case "claim_files":
			out, err = t.explicitFile(r)
		case "claim_batch":
			out, err = t.explicitBatch(r)
		case "claim_resource":
			out, err = t.claimResource(r)
		case "release":
			out, err = t.release(r)
		case "delegate_invite":
			out, err = t.inviteClaimDelegate(r)
		case "delegate_accept":
			out, err = t.acceptClaimParent(r)
		case "delegate_release":
			out, err = t.releaseDelegateClaims(r)
		case "claims":
			var v []map[string]any
			v, err = t.claims(r.RepositoryID)
			if err == nil && r.ExecutionID != "" {
				v, err = t.ownClaimsElsewhere(v, r.ExecutionID, r.RepositoryID)
			}
			out = map[string]any{"claims": v}
			if err == nil {
				err = t.addResources(out, r.ExecutionID)
			}
		case "messages":
			r.Source = ""
			out, err = t.send(r)
		case "vote_open":
			out, err = t.openVote(r)
		case "vote_cast":
			out, err = t.castBallot(r)
		case "votes":
			out, err = t.votes(r)
		case "inbox":
			out, err = t.inbox(r)
		case "inbox_receipt":
			out, err = t.inboxReceipt(r)
		case "ack":
			out, err = t.ack(r, r.Key)
		case "receipts":
			out, err = t.receipts(r, r.Key)
		case "read_body":
			out, err = t.readBody(r, r.Key)
		case "read_message_body":
			out, err = t.readMessageBody(r)
		case "agents":
			var v []map[string]any
			if r.All {
				v, err = t.everyAgent()
			} else {
				v, err = t.agents(r.RepositoryID, true)
			}
			out = map[string]any{"agents": v}
		case "agents_page":
			out, err = t.peersPage(r)
		case "agent_presence":
			out, err = t.setOwnPresence(r)
		case "ui_presence", "ui_resource_remove":
			if t.console == nil {
				return fail("forbidden", "a console account session is required")
			}
			if operation == "ui_presence" {
				out, err = t.setConsolePresence(r)
			} else {
				out, err = t.removeResource(r)
			}
			if err == nil {
				err = t.consoleAction(t.console.ID, "", operation)
			}
		case "ui_access":
			if t.console == nil {
				return fail("forbidden", "a console account session is required")
			}
			out, err = t.consoleAccess(r)
		case "events":
			out, err = t.events(r)
		case "contact":
			out, err = t.contact(r)
		case "policy":
			out, err = t.autoClaimScope(r)
		case "hooks_seen":
			out, err = t.hooksSeen(r.Host, r.Platform)
			if err == nil && r.ShowWake {
				err = t.addDoctorWake(r, out)
			}
		case "forget":
			out, err = t.forget(r)
		case "merge_outside":
			out, err = t.mergeOutside(r)
		case "merge":
			out, err = t.mergeRepositories(r)
		case "unalias":
			out, err = t.unalias(r)
		case "monitor_cursor":
			out, err = t.monitorCursor(r)
		case "validate":
			var e execution
			e, err = t.live(r.ExecutionID, r.Generation)
			out = baseBound(e, legacyCapabilities())
		case "status":
			out = map[string]any{"version": buildinfo.String(), "stream": s.stream, "boot_epoch": s.epoch}
			// Counts and the database's size grow with every message, so on a quiet hub they
			// show another account's send (issue #665). Only the owner, and a caller inside
			// the process, sees them; a host token gets the rest without them.
			if authorized && principal.Kind != OwnerPrincipal {
				break
			}
			counts := map[string]int{}
			for _, table := range []string{"Agent", "Execution", "Claim", "Message", "Delivery"} {
				var n int
				if err = t.row("SELECT COUNT(*) FROM " + table).Scan(&n); err != nil {
					return err
				}
				counts[table] = n
			}
			// The database grows with mail, which nothing prunes (ADR 006), so its size is shown.
			var bytes int64
			if err = t.row("SELECT page_count*page_size FROM pragma_page_count(),pragma_page_size()").Scan(&bytes); err != nil {
				return err
			}
			out["counts"], out["database_bytes"] = counts, bytes
		default:
			return fail("not_found", "unknown operation")
		}
		var lost *Error
		if (registers || registersShell) && errors.As(err, &lost) && lost.Code == "lost" {
			return t.registrationLost(r, lost)
		}
		if err == nil && ((registers && !t.replayed) || operation == "heartbeat") {
			ex := r.ExecutionID
			if registers {
				ex, _ = out["execution_id"].(string)
			}
			_, err = t.exec("UPDATE Execution SET last_seen_ms=? WHERE id=?", t.s.clock.Now().UnixMilli(), ex)
		}
		// Only a registering hook establishes initial hook reachability for a hookless shim
		// succession child; standalone touch or execution-addressed reconcile cannot unlock it (ADR 039).
		if err == nil && (operation == "touch" || operation == "touch_files" || operation == "reconcile" || operation == "reconcile_scoped" || (registers && r.Source == "hook")) {
			ex := r.ExecutionID
			if registers {
				ex, _ = out["execution_id"].(string)
			}
			hookSQL := "UPDATE Execution SET hook_seen_ms=? WHERE id=? AND NOT (creation_source IS 'shim' AND creation_proof IS 'shim_succession' AND hook_seen_ms=0)"
			if (registers || registersShell) && r.Source == "hook" {
				hookSQL = "UPDATE Execution SET hook_seen_ms=? WHERE id=?"
			}
			_, err = t.exec(hookSQL, t.s.clock.Now().UnixMilli(), ex)
		}
		if err == nil {
			switch operation {
			case "succeed":
				if !t.replayed {
					err = t.event("", "", "changed", "")
				}
			case "sessions", "sessions_outside", "touch", "touch_files", "claim", "claim_files", "claim_batch", "claim_resource", "release", "messages", "ack":
				err = t.event("", "", "changed", "")
			}
		}
		refused = t.refused
		change = t.generationChange
		if use := machineUseFrom(ctx); err == nil && refused == nil && use != nil && operation != "validate" {
			t.recordLegacyUse(*use)
		}
		return err
	})
	if observe, ok := ctx.Value(generationObserverKey{}).(func(GenerationChange)); ok && err == nil && change != nil {
		// transact has committed and released the store lock: a slow logger must
		// not prevent unrelated sessions from renewing their leases.
		observe(*change)
	}
	if err == nil && refused != nil {
		return nil, refused
	}
	return out, err
}

// pendingDeliveries counts mail that needs its recipient's attention: not fetched yet, or
// fetched by an Execution that is gone. A fetched delivery stays unread until it is
// acknowledged, but while its fetcher lives it needs no one's attention.
const pendingDeliveriesSQL = `SELECT COUNT(*) FROM Delivery WHERE recipient_agent_id=? AND attention=1 AND id NOT IN (SELECT delivery_id FROM Ack)`

func (t *transaction) pendingDeliveries(agent string) (int, error) {
	return t.countMail(pendingDeliveriesSQL, agent)
}

// unreadMail counts unsettled deliveries, including fetched mail. The partial
// index from migration 050 keeps session renewal independent of settled mail.
func (t *transaction) unreadMail(agent string) (int, error) {
	return t.countMail("SELECT COUNT(*) FROM Delivery WHERE recipient_agent_id=? AND acked=0", agent)
}

// countMail runs a count on Delivery over the mail that the token may see.
func (t *transaction) countMail(query string, args ...any) (int, error) {
	visible, more := t.scope.mail()
	var n int
	err := t.row(query+visible, append(args, more...)...).Scan(&n)
	return n, err
}

// monitorCursor says where a monitor resumes. A new session is a new Execution
// with no cursor, and it must not hear the agent's whole history again, so it
// starts at the newest event and is told about mail still waiting. A path freed
// for this Execution before its first monitor connected is the exception: the
// monitor starts just before that event, so the ordinary replay announces it
// (freedRewind).
//
// Only the monitor writes its cursor, through events with its consumer id, and it
// does so once it has printed everything up to that point. So a cursor here proves
// the waiting mail behind it was announced. A first connection that fails before
// its reset frame leaves no cursor, and the next one is told about the mail again.
func (t *transaction) monitorCursor(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	consumer := r.ExecutionID + ":iris-watch"
	var cursor int64
	err = t.row("SELECT seq FROM Cursor WHERE consumer_id=?", consumer).Scan(&cursor)
	if err == nil {
		return map[string]any{"cursor": cursor, "pending": 0}, nil
	}
	if !errors.Is(err, sql.ErrNoRows) {
		return nil, err
	}
	if cursor, _, err = t.eventMarks(e.AgentID); err != nil {
		return nil, err
	}
	from, err := t.freedRewind(e)
	if err != nil {
		return nil, err
	}
	// The replay announces the waiting mail too when it starts before that mail's newest event,
	// so the monitor needs no reset. A reset would follow frames the monitor had already
	// checkpointed past, or count replayed mail a second time. Mail whose event is gone or older
	// than the bound keeps the reset and the newest event: the reset wakes the session anyway.
	var pending, stale int
	var oldest sql.NullInt64
	visible, args := t.scope.mail()
	args = append([]any{t.s.clock.Now().Add(-waitLimit).UnixMilli(), e.AgentID}, args...)
	if err = t.row(pendingReplaySQL+visible, args...).Scan(&pending, &stale, &oldest); err != nil {
		return nil, err
	}
	if from >= cursor || stale > 0 {
		return map[string]any{"cursor": cursor, "pending": pending}, nil
	}
	if oldest.Valid {
		from = min(from, oldest.Int64-1)
	}
	return map[string]any{"cursor": from, "pending": 0}, nil
}

// pendingReplaySQL counts the agent's waiting mail as pendingDeliveriesSQL does, counts those
// messages whose newest inbox_changed event is gone or older than the bound, and gives the oldest
// of those newest events.
const pendingReplaySQL = `SELECT COUNT(*),COALESCE(SUM(NOT EXISTS(SELECT 1 FROM Event WHERE agent_id=Delivery.recipient_agent_id AND agent_seq=Delivery.attention_seq AND kind='inbox_changed' AND object_id=Delivery.id AND created_ms>=?)),0),MIN(attention_seq)
 FROM Delivery WHERE recipient_agent_id=? AND attention=1 AND id NOT IN (SELECT delivery_id FROM Ack)`

// freedRewindSQL lists the paths freed for e within the last waitLimit, newest first,
// with the waiter's worktree key and the repository that owned the wait. An old event
// has a null key and stays repository-wide. An event with no repository is legacy.
const freedRewindSQL = `SELECT agent_seq,object_id,COALESCE(worktree_key,''),COALESCE(repository_id,'') FROM Event WHERE agent_id=? AND kind='claim_available' AND execution_id=? AND created_ms>=? ORDER BY agent_seq DESC`

// freedRewind is the cursor just before the newest path freed for e that is still free, or the
// largest cursor when there is none. Unlike freedPathsSQL, which counts every such event because
// availability is historical, it skips a path that a live claim now overlaps, whoever holds it, e
// included: rewinding for that path would wake the session for nothing. The event keeps the path
// but not whether the wait was exact or prefix, so the path is compared as a prefix, which skips
// more rather than less. An event older than waitLimit is skipped too, as its waiter would have
// expired. That bounds the replay to the agent's events of the last hour.
//
// Each event is judged against the repository that owned the wait, not e's repository. A
// superproject Execution can be waiting on a submodule path, and the two repositories can
// hold the same path name under different policies (ADR 033). Under worktree, only decision
// 2's exempt automatic pair is non-blocking. Under repository any overlap still blocks, and
// the event's key is ignored (ADR 037).
//
// A legacy event with no repository is only rewound if the path is free across all
// repositories. The Execution's repository alone could miss a submodule claim. A
// known repository that was removed cannot be resolved for replay.
func (t *transaction) freedRewind(e execution) (int64, error) {
	rows, err := t.rows(freedRewindSQL, e.AgentID, e.ID, t.s.clock.Now().Add(-waitLimit).UnixMilli())
	if err != nil {
		return 0, err
	}
	type freed struct {
		seq         int64
		key         string
		worktreeKey string
		repo        string
	}
	var fs []freed
	for rows.Next() {
		var f freed
		rows.Scan(&f.seq, &f.key, &f.worktreeKey, &f.repo)
		fs = append(fs, f)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil || len(fs) == 0 {
		return math.MaxInt64, err
	}
	scopes := map[string]string{}
	claims := map[string][]claim{}
	for _, f := range fs {
		if f.repo == "" {
			legacy, loaded := claims[""]
			if !loaded {
				legacy, err = t.legacyWaitClaims()
				if err != nil {
					return 0, err
				}
				claims[""] = legacy
			}
			// No repository policy is known, so use the more conservative folded
			// comparison and give no cross-worktree exemption.
			if !rewindBlocked("repository", pathKey(f.key, "folded"), "", legacy) {
				return f.seq - 1, nil
			}
			continue
		}
		scope, seen := scopes[f.repo]
		if !seen {
			scope, err = t.claimScope(f.repo)
			if errors.Is(err, sql.ErrNoRows) {
				continue
			}
			if err != nil {
				return 0, err
			}
			cs, err := t.claimRows(f.repo)
			if err != nil {
				return 0, err
			}
			scopes[f.repo] = scope
			claims[f.repo] = cs
		}
		if !rewindBlocked(scope, f.key, f.worktreeKey, claims[f.repo]) {
			return f.seq - 1, nil
		}
	}
	return math.MaxInt64, nil
}

func (t *transaction) legacyWaitClaims() ([]claim, error) {
	rows, err := t.rows("SELECT c.path,c.kind FROM Claim c JOIN Execution e ON e.id=c.execution_id WHERE c.revoked_ms IS NULL AND e.state='active' AND " + notResources("c.repository_id"))
	if err != nil {
		return nil, err
	}
	defer func() { _ = rows.Close() }()
	var claims []claim
	for rows.Next() {
		var c claim
		rows.Scan(&c.Path, &c.Kind)
		c.Key = pathKey(c.Path, "folded")
		claims = append(claims, c)
	}
	return claims, rows.Err()
}

// rewindBlocked reports whether any live claim still covers the freed path. A null event
// key is treated as an explicit wait, so it is never the exempt automatic pair.
func rewindBlocked(scope, key, worktreeKey string, cs []claim) bool {
	incoming := "explicit"
	if worktreeKey != "" {
		incoming = "auto"
	}
	kind := "prefix"
	if isResourceKey(key) {
		// The name of a resource covers no other name.
		kind = "exact"
	}
	for _, c := range cs {
		if !overlaps(key, kind, c.Key, c.Kind) {
			continue
		}
		if exemptAutoOverlap(scope, c.Origin, c.WorktreeKey, incoming, worktreeKey) {
			continue
		}
		return true
	}
	return false
}

// agentEventsSQL takes the condition of hostScope.mail at its one %s: mail that the token may not
// see needs no attention either.
const agentEventsSQL = `SELECT agent_seq,kind,kind='inbox_changed' AND NOT EXISTS (SELECT 1 FROM Delivery WHERE id=object_id AND attention=1 AND id NOT IN (SELECT delivery_id FROM Ack)%s) FROM Event WHERE agent_seq>? AND agent_id=? AND (execution_id IS NULL OR execution_id=?) ORDER BY agent_seq LIMIT ?`

func (t *transaction) events(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if r.After < 0 {
		return nil, fail("bad_request", "negative event cursor")
	}
	high, pruned, err := t.eventMarks(e.AgentID)
	if err != nil {
		return nil, err
	}
	pending, err := t.pendingDeliveries(e.AgentID)
	if err != nil {
		return nil, err
	}
	stream := agentStream(t.s.stream, e.AgentID)
	reset := (r.Stream != "" && r.Stream != stream) || r.After < pruned || r.After > high
	out := map[string]any{"stream": stream, "events": []map[string]any{}, "high_water": high, "pending": pending}
	if reset {
		claims, err := t.claims(e.Repo)
		if err != nil {
			return nil, err
		}
		unread, err := t.unreadMail(e.AgentID)
		if err != nil {
			return nil, err
		}
		out["reset"] = true
		out["snapshot"] = map[string]any{"claims": claims, "unread": unread}
	} else {
		// A delivery that is no longer waiting was already seen, so its event needs no attention.
		visible, args := t.scope.mail()
		args = append(args, r.After, e.AgentID, e.ID, boundedLimit(r.Limit, 100, 1000))
		rows, err := t.rows(fmt.Sprintf(agentEventsSQL, visible), args...)
		if err != nil {
			return nil, err
		}
		events := []map[string]any{}
		for rows.Next() {
			var seq int64
			var kind string
			var settled bool
			rows.Scan(&seq, &kind, &settled)
			event := map[string]any{"cursor": seq, "kind": kind}
			if settled {
				event["settled"] = true
			}
			events = append(events, event)
		}
		err = rows.Err()
		_ = rows.Close()
		if err != nil {
			return nil, err
		}
		out["events"] = events
	}
	// A position that needs a reset is not in this log, so it is not kept as a place to start from.
	if r.ConsumerID != "" && !reset {
		// Namespace consumers by Execution, so names do not allow one stream to move another. A saved
		// position beyond the log is from before a restore. It would reset every new monitor.
		consumer := fmt.Sprintf("%s:%s", e.ID, r.ConsumerID)
		if _, err = t.execQuiet("INSERT INTO Cursor VALUES(?,?,?) ON CONFLICT(consumer_id) DO UPDATE SET seq=excluded.seq WHERE excluded.seq>Cursor.seq OR Cursor.seq>?", consumer, e.ID, r.After, high); err != nil {
			return nil, err
		}
	}
	// Only a read that asks for the attention block receives it, as planned for Codex's wake (ADR
	// 017). A watch socket reads events on every wake but needs no attention block, so it pays
	// nothing for one.
	if r.Attention {
		out["attention"], err = t.attention(e)
	}
	return out, err
}

// PruneEvents removes an acknowledged retention prefix. Reconnecting clients get a
// reset and consistent snapshot when their cursor precedes this prefix.
func (s *Store) PruneEvents(ctx context.Context, through int64) error {
	return s.transact(ctx, "prune_events", func(t *transaction) error {
		if _, err := t.exec(prunePrefixMarksSQL, through); err != nil {
			return err
		}
		_, err := t.exec("DELETE FROM Event WHERE seq<=?", through)
		return err
	})
}

func isConsoleReadOperation(operation string) bool {
	switch operation {
	case "ui_overview", "ui_deliveries", "ui_threads", "ui_thread", "ui_message_search", "ui_doctor_get", "ui_events", "ui_receipts", "ui_people", "ui_agents", "ui_agent", "ui_claims", "ui_votes", "ui_accounts", "ui_repo_aliases":
		return true
	default:
		return false
	}
}

func (s *Store) callRead(ctx context.Context, operation string, r Request) (map[string]any, error) {
	var out map[string]any
	err := s.readTransact(ctx, func(t *transaction) error {
		if principal, ok := ctx.Value(authorizationKey{}).(Principal); ok {
			if err := t.authorize(principal, operation, r); err != nil {
				return err
			}
		}
		switch operation {
		case "ui_receipts", "ui_message_search", "ui_people", "ui_agents", "ui_agent", "ui_claims", "ui_votes", "ui_accounts", "ui_repo_aliases":
			if t.console == nil {
				return fail("forbidden", "a console account session is required")
			}
			var err error
			switch operation {
			case "ui_message_search":
				out, err = t.consoleMessageSearch(r)
			case "ui_people":
				out, err = t.consolePeople(r)
			case "ui_agents":
				out, err = t.consoleAgents(r)
			case "ui_agent":
				out, err = t.consoleAgent(r)
			case "ui_claims":
				out, err = t.consoleClaims(r)
			case "ui_votes":
				out, err = t.consoleVotes(r)
			case "ui_accounts":
				out, err = t.consoleAccounts(r)
			case "ui_repo_aliases":
				out, err = t.repoAliases(r)
			default:
				out, err = t.consoleReceipts(r)
			}
			return err
		case "ui_events":
			if t.console != nil {
				var err error
				out, err = t.consoleEvents()
				return err
			}
		}
		var err error
		out, err = t.operator(operation, r)
		return err
	})
	return out, err
}

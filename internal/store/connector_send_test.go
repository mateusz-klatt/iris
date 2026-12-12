package store

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"fmt"
	"slices"
	"strings"
	"testing"
	"time"
)

const connectorSendScopes = "iris.read iris.send"

// sender is a connector that its person allowed to send.
func (f *connectorFixture) sender(t *testing.T, n byte) Principal {
	t.Helper()
	return ConnectorPrincipalFor(f.tokens(t, connectorSendScopes, n).AccessToken, connectorTestResource)
}

// twinSender sends through a second live grant of the same person and client.
func (f *connectorFixture) twinSender(t *testing.T, n byte) Principal {
	t.Helper()
	return ConnectorPrincipalFor(f.legacyTwin(t, connectorSendScopes, n).AccessToken, connectorTestResource)
}

// writer is another person who may write in the repository and uses the same client.
func (f *connectorFixture) writer(t *testing.T, n byte) *connectorFixture {
	t.Helper()
	other := f.anotherPerson(t, n)
	grantNamed(t, f.s, other.account, f.repo, "rw")
	return other
}

func (f *connectorFixture) mail(body string) Request {
	return Request{RepositoryID: f.repo, To: []string{f.agent}, Subject: "from an assistant", Body: body}
}

func (f *connectorFixture) send(t *testing.T, p Principal, r Request) map[string]any {
	t.Helper()
	out, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *connectorFixture) sendRefused(t *testing.T, p Principal, r Request, code string) {
	t.Helper()
	before := rowCount(t, f.s, "SELECT COUNT(*) FROM Message")
	_, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", r)
	consoleError(t, err, code)
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Message") != before {
		t.Fatal("a refused send stored mail")
	}
}

func TestConnectorMailNamesThePersonAndFreezesTheAssistant(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	sent := f.send(t, p, f.mail("hello"))
	if sent["sender_account_id"] != f.account.ID || sent["sender_connector"] != "Claude" {
		t.Fatal("the result does not name the person and the assistant", sent)
	}
	// Renaming the client later does not rewrite who sent the message.
	if _, err := f.s.db.Exec("UPDATE ConnectorClient SET name='Renamed'"); err != nil {
		t.Fatal(err)
	}
	thread, err := f.s.CallAuthorized(t.Context(), p, "ui_thread", Request{Key: sent["thread_id"].(string)})
	if err != nil {
		t.Fatal(err)
	}
	if m := thread["messages"].([]map[string]any)[0]; m["sender_connector"] != "Claude" || m["sender_account_id"] != f.account.ID {
		t.Fatal("the stored message lost its author", m)
	}
	// Mail the same person sends from the console does not claim an assistant.
	r := f.mail("typed by hand")
	r.Key = "console"
	if out := consoleCall(t, f.s, f.person, "ui_messages", r); out["sender_connector"] != nil {
		t.Fatal("console mail names an assistant", out)
	}
	for _, q := range []string{
		"UPDATE Message SET sender_connector='Other' WHERE sender_connector='Claude'",
		"INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,sender_connector) SELECT 'x',sender_execution_id,'','',1,repository_id,'x','Claude' FROM Message LIMIT 1",
	} {
		if _, err := f.s.db.Exec(q); err == nil || !strings.Contains(err.Error(), "connector authorship") {
			t.Fatal("the store accepted a changed or anonymous assistant", q, err)
		}
	}
}

func TestConnectorRetryWithinTenMinutesSendsOnce(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	f.clock.advance(9 * time.Minute)
	r := f.mail("once")
	first := f.send(t, p, r)
	f.clock.advance(2 * time.Minute)
	if again := f.send(t, p, r); again["message_id"] != first["message_id"] {
		t.Fatal("a retry two minutes later sent again")
	}
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != 1 {
		t.Fatal("messages", n)
	}
	// A key from the caller is not a way around it, and another body is another message.
	r.Key = "another"
	if again := f.send(t, p, r); again["message_id"] != first["message_id"] {
		t.Fatal("a caller's key sent the same message again")
	}
	if other := f.send(t, p, f.mail("twice")); other["message_id"] == first["message_id"] {
		t.Fatal("a different message was taken for a retry")
	}
	// Another grant is never a retry of this one: another assistant of the same person, the same
	// assistant of another person, or a second grant that both share.
	for _, other := range []Principal{f.anotherAssistant(t).sender(t, 2), f.writer(t, 3).sender(t, 3), f.twinSender(t, 4)} {
		if again := f.send(t, other, f.mail("once")); again["message_id"] == first["message_id"] {
			t.Fatal("another grant's message was taken for a retry")
		}
	}
}

// Only the wall clock steps back, as a correction does; monotonic time goes on. The window then
// ends by the connector clock: on the wall clock the first call would still be recent.
func TestConnectorRetrySendsOnceAfterTheClockStepsBack(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	first := f.send(t, p, f.mail("once"))
	f.clock.wall = f.clock.wall.Add(-time.Hour)
	f.clock.advance(connectorSendWindow - time.Minute)
	if again := f.send(t, p, f.mail("once")); again["message_id"] != first["message_id"] {
		t.Fatal("a retry after the wall clock stepped back sent again")
	}
	f.clock.advance(time.Minute)
	if again := f.send(t, p, f.mail("once")); again["message_id"] == first["message_id"] {
		t.Fatal("the retry window followed the wall clock")
	}
}

// The grant's limit is counted from what it stored, so a restart does not give it a new minute.
func TestConnectorSendLimitHoldsAcrossARestart(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	for i := range connectorSendLimit {
		f.send(t, p, f.mail(fmt.Sprint(i)))
	}
	f.rollBack(t, 0)
	f.s.EnableConnectorSend()
	f.sendRefused(t, p, f.mail("after the restart"), "rate_limited")
	f.clock.advance(time.Minute - time.Millisecond)
	f.sendRefused(t, p, f.mail("still inside the minute"), "rate_limited")
	f.clock.advance(time.Millisecond)
	f.send(t, p, f.mail("a minute later"))
}

// A send the account's limits refuse does not use up the grant's.
func TestConnectorSendRefusedByTheAccountCostsTheGrantNothing(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	f.s.chargeWindow("console-send:"+f.account.ID, crossLimit, f.clock.Now())
	for i := range connectorSendLimit {
		f.sendRefused(t, p, f.mail(fmt.Sprint(i)), "rate_limited")
	}
	delete(f.s.cross, "console-send:"+f.account.ID)
	for i := range connectorSendLimit {
		f.send(t, p, f.mail(fmt.Sprint(i)))
	}
	f.sendRefused(t, p, f.mail("one too many"), "rate_limited")
}

// A wall clock a day behind when the message was sent, then corrected, does not drop the retry
// record early: it ages by the connector clock that its lookup uses.
func TestConnectorRetryRecordAgesByTheConnectorClock(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	f.clock.wall = f.clock.wall.Add(-operationHorizon - time.Hour)
	first := f.send(t, p, f.mail("once"))
	f.clock.wall = f.clock.wall.Add(operationHorizon + time.Hour)
	f.clock.advance(time.Minute)
	sweep := func() {
		t.Helper()
		if _, err := f.s.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	sweep()
	if again := f.send(t, p, f.mail("once")); again["message_id"] != first["message_id"] {
		t.Fatal("the retry record went by the wall clock")
	}
	f.clock.advance(operationHorizon)
	sweep()
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleOperation"); n != 0 {
		t.Fatal("a retry record outlived its day", n)
	}
}

// The connector clock ran a day past a send while the wall clock stayed behind. A sweep that
// stops before it can persist that clock deletes no retry record, so a restart that resumes the
// clock from its floor still answers an identical retry with the first result.
func TestASweepThatStopsKeepsTheRetryRecordsItsClockWouldDrop(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	first := f.send(t, p, f.mail("once"))
	f.clock.tick += (operationHorizon + time.Minute).Milliseconds()
	if _, err := f.s.db.Exec("CREATE TRIGGER no_floor BEFORE UPDATE ON ConnectorRequestExpiry BEGIN SELECT RAISE(ABORT,'stopped'); END"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.Sweep(t.Context()); err == nil || !strings.Contains(err.Error(), "stopped") {
		t.Fatal("the sweep did not stop", err)
	}
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleOperation"); n != 1 {
		t.Fatal("the sweep deleted retry records without persisting its clock", n)
	}
	if _, err := f.s.db.Exec("DROP TRIGGER no_floor"); err != nil {
		t.Fatal(err)
	}
	f.rollBack(t, 0)
	f.s.EnableConnectorSend()
	if again := f.send(t, p, f.mail("once")); again["message_id"] != first["message_id"] {
		t.Fatal("an identical retry sent again")
	}
}

// The retry lookup seeks one request's keys and the count seeks the last minute, so neither walks
// the rest of the day's records while it holds the writer. The sweep seeks its old ones too.
func TestConnectorSendQueriesSeekOnlyTheRecordsTheyNeed(t *testing.T) {
	f := newConnectorFixture(t)
	for _, q := range []struct {
		sql, plan string
		args      []any
	}{
		{connectorRetrySQL, "SEARCH ConsoleOperation USING COVERING INDEX sqlite_autoindex_ConsoleOperation_1 (account_id=? AND key>? AND key<?)", []any{"", "", "", ""}},
		// The account comes first, so no other account's records are in the range.
		{connectorRecentSQL, "SEARCH ConsoleOperation USING INDEX console_operation_connector_account (account_id=? AND <expr>>?)", []any{"", 0, ""}},
		{expireConnectorRetries, "SEARCH ConsoleOperation USING INDEX console_operation_connector_time (<expr><?)", []any{0, ""}},
		{expireConsoleRetries, "SEARCH ConsoleOperation USING INDEX console_operation_created (created_ms<?)", []any{0, "", 0}},
	} {
		if plan := consoleExplainLines(t, f.s.db, q.sql, q.args); !slices.Contains(plan, q.plan) || slices.ContainsFunc(plan, func(line string) bool { return strings.HasPrefix(line, "SCAN ConsoleOperation") }) {
			t.Errorf("%s\nplan %q\nwant %q", q.sql, plan, q.plan)
		}
	}
}

// Migration 043 only adds indexes, so it takes in the records that v0.12.0 and v0.13.0 stored
// before it, and the grant's count starts with them. Those hubs did not persist the connector
// clock with a send, so after the upgrade their records can be ahead of the resumed clock.
func TestConnectorRecordsFromBeforeTheIndexCount(t *testing.T) {
	for _, ahead := range []time.Duration{0, 5 * time.Second} {
		t.Run(ahead.String(), func(t *testing.T) {
			f := newConnectorFixture(t)
			p := f.sender(t, 1)
			if _, err := f.s.db.Exec("DROP INDEX console_operation_connector_account; DROP INDEX console_operation_connector_time; PRAGMA user_version=42"); err != nil {
				t.Fatal(err)
			}
			grant := f.grant(t)
			for i := range connectorSendLimit {
				request := f.fingerprint(fmt.Sprint("before ", i))
				f.plant(t, oldConnectorKey(grant, request[:], fmt.Sprintf("%020d", f.clock.Now().Add(ahead).UnixMilli())), request[:])
			}
			f.rollBack(t, 0)
			f.s.EnableConnectorSend()
			f.sendRefused(t, p, f.mail("the eleventh"), "rate_limited")
			f.clock.advance(ahead + time.Minute)
			f.send(t, p, f.mail("a minute later"))
		})
	}
}

// A send whose limit cannot be counted is not sent.
func TestConnectorSendFailsWhenItsLimitCannotBeCounted(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	if _, err := f.s.db.Exec("DROP INDEX console_operation_connector_account"); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", f.mail("x")); err == nil || !strings.Contains(err.Error(), "console_operation_connector_account") {
		t.Fatal("sent without knowing the count", err)
	}
	// The account's own limits are checked first, so a send past one does not read the count.
	f.s.chargeWindow("console-send:"+f.account.ID, crossLimit, f.clock.Now())
	f.sendRefused(t, p, f.mail("x"), "rate_limited")
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != 0 {
		t.Fatal("messages", n)
	}
}

// Two sends that race for the grant's last place in the minute: one is sent, one refused.
func TestConcurrentConnectorSendsShareTheLastPlace(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	for i := range connectorSendLimit - 1 {
		f.send(t, p, f.mail(fmt.Sprint(i)))
	}
	start, results := make(chan struct{}), make(chan error, 2)
	for i := range 2 {
		go func() {
			<-start
			_, err := f.s.CallAuthorized(context.Background(), p, "ui_messages", f.mail(fmt.Sprint("racing ", i)))
			results <- err
		}()
	}
	close(start)
	first, second := <-results, <-results
	if first != nil {
		first, second = second, first
	}
	if first != nil {
		t.Fatal("neither send took the last place", first, second)
	}
	consoleError(t, second, "rate_limited")
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != connectorSendLimit {
		t.Fatal("messages", n)
	}
}

// A console could store a key of the connector's shape before the namespace was reserved. However
// far ahead its time is, the sweep ages it like any other console key, by the wall clock.
func TestSweepDropsAConsoleKeyWithATimeInTheFuture(t *testing.T) {
	f := newConnectorFixture(t)
	request := f.fingerprint("typed by hand")
	for _, at := range []string{"99999999999999999999", fmt.Sprintf("%020d", f.clock.Now().Add(365*24*time.Hour).UnixMilli()), "9999999999999999999x"} {
		f.plant(t, oldConnectorKey("console", request[:], at), request[:])
	}
	for _, step := range []struct {
		after time.Duration
		left  int
	}{{operationHorizon, 3}, {time.Millisecond, 0}} {
		f.clock.advance(step.after)
		if _, err := f.s.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
		if n := rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleOperation"); n != step.left {
			t.Fatalf("%d records left, want %d", n, step.left)
		}
	}
}

// Only the store makes keys in the connector's namespace, and it reads only those with a time in
// them, so no key from the console can stand in for an assistant's first call.
func TestConnectorRetryKeysAreTheStoresOwn(t *testing.T) {
	f := newConnectorFixture(t)
	r := f.mail("typed by hand")
	r.Key = connectorKeyPrefix + "mine"
	_, err := f.s.CallConsole(t.Context(), f.person, "ui_messages", r)
	consoleError(t, err, "bad_request")

	p := f.sender(t, 1)
	grant := f.grant(t)
	// A key with no valid time, in the range the grant's retry lookup reads.
	request := f.fingerprint("planted")
	f.plant(t, oldConnectorKey(grant, request[:], "9999999999999999999x"), request[:])
	// Keys with a valid time that are not this grant's digest of their own request.
	for i := range connectorSendLimit {
		other := f.fingerprint(fmt.Sprint("other ", i))
		f.plant(t, oldConnectorKey(grant, []byte(fmt.Sprint("console ", i)), fmt.Sprintf("%020d", f.clock.Now().UnixMilli()+int64(i))), other[:])
	}
	f.send(t, p, f.mail("planted"))
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != 1 {
		t.Fatal("messages", n)
	}
}

func (f *connectorFixture) grant(t *testing.T) string {
	t.Helper()
	var grant string
	if err := f.s.db.QueryRow("SELECT id FROM ConnectorGrant ORDER BY created_ms,id LIMIT 1").Scan(&grant); err != nil {
		t.Fatal(err)
	}
	return grant
}

func (f *connectorFixture) fingerprint(body string) [32]byte {
	return consoleFingerprint("send", consoleMessageRequest{RepositoryID: f.repo, To: []string{f.agent}, Subject: "from an assistant", Body: body})
}

// plant stores a retry record with no message behind it, as a sweep or deletion leaves one.
func (f *connectorFixture) plant(t *testing.T, key string, hash []byte) {
	t.Helper()
	if _, err := f.s.db.Exec(`INSERT INTO ConsoleOperation(account_id,key,request_hash,origin_repository_id,recipient_ids_json,created_ms,tombstone)
 VALUES(?,?,?,?,'[]',?,1)`, f.account.ID, key, hash, f.repo, f.clock.Now().UnixMilli()); err != nil {
		t.Fatal(err)
	}
}

// oldConnectorKey spells out the layout hubs have used since connector sends began, independently
// of the store's code, so a change to it fails here.
func oldConnectorKey(grant string, request []byte, at string) string {
	sum := sha256.Sum256([]byte(grant + " " + string(request)))
	return "connector:" + hex.EncodeToString(sum[:16]) + ":" + at
}

// A hub keeps the retry keys of the hubs before it, so after an upgrade, and after a rollback, a
// retry of a send whose answer was lost finds it, and the grant's earlier sends count.
func TestConnectorSendReadsTheRecordsOfAnotherHubVersion(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	grant := f.grant(t)
	first := f.send(t, p, f.mail("once"))
	request := f.fingerprint("once")
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleOperation WHERE key='"+oldConnectorKey(grant, request[:], fmt.Sprintf("%020d", f.clock.Now().UnixMilli()))+"'"); n != 1 {
		t.Fatal("the send's key is not in the layout older hubs read")
	}
	f.clock.advance(time.Minute)
	f.rollBack(t, 0)
	f.s.EnableConnectorSend()
	if again := f.send(t, p, f.mail("once")); again["message_id"] != first["message_id"] {
		t.Fatal("a retry after a restart sent again")
	}
	// Nine sends an older hub stored in the last minute leave room for one.
	for i := range connectorSendLimit - 1 {
		other := f.fingerprint(fmt.Sprint("before ", i))
		f.plant(t, oldConnectorKey(grant, other[:], fmt.Sprintf("%020d", f.clock.Now().UnixMilli()-int64(i))), other[:])
	}
	f.send(t, p, f.mail("the tenth"))
	f.sendRefused(t, p, f.mail("the eleventh"), "rate_limited")
}

// A send that cannot record the connector clock it ran at sends nothing: after a restart its key
// could otherwise fall outside the window, and a retry would send again.
func TestConnectorSendFailsWhenItCannotRecordItsClock(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	if _, err := f.s.db.Exec("CREATE TRIGGER no_floor BEFORE UPDATE ON ConnectorRequestExpiry BEGIN SELECT RAISE(ABORT,'no floor'); END"); err != nil {
		t.Fatal(err)
	}
	f.clock.advance(time.Millisecond)
	if _, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", f.mail("x")); err == nil || !strings.Contains(err.Error(), "no floor") {
		t.Fatal("sent without recording the clock", err)
	}
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != 0 {
		t.Fatal("messages", n)
	}
}

// A refused or repeated send leaves expiry to the next operation; an accepted one runs it.
func TestOnlyAnAcceptedConnectorSendExpiresLeases(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	f.send(t, p, f.mail("once"))
	// The session's lease runs out now, while the access token is still good.
	if _, err := f.s.db.Exec("UPDATE Execution SET deadline_tick_ms=?", f.clock.tick); err != nil {
		t.Fatal(err)
	}
	active := func() int {
		return rowCount(t, f.s, "SELECT COUNT(*) FROM Execution WHERE state='active'")
	}
	// Expiry would fail here, so a send that ran it would fail with this error rather than its
	// own answer: a refusal rolls back, and its state alone could not show that expiry ran.
	if _, err := f.s.db.Exec("CREATE TRIGGER no_expiry BEFORE UPDATE OF state ON Execution BEGIN SELECT RAISE(ABORT,'expiry ran'); END"); err != nil {
		t.Fatal(err)
	}
	f.send(t, p, f.mail("once"))
	r := f.mail("x")
	r.To = nil
	f.sendRefused(t, p, r, "bad_request")
	f.s.chargeWindow("console-send:"+f.account.ID, crossLimit, f.clock.Now())
	f.sendRefused(t, p, f.mail("limited"), "rate_limited")
	if active() != 1 {
		t.Fatal("a repeated or refused send expired a lease")
	}
	if _, err := f.s.db.Exec("DROP TRIGGER no_expiry"); err != nil {
		t.Fatal(err)
	}
	delete(f.s.cross, "console-send:"+f.account.ID)
	sent := f.send(t, p, f.mail("new"))
	if active() != 0 {
		t.Fatal("an accepted send left an expired lease")
	}
	if !sent["deliveries"].([]map[string]any)[0]["queued"].(bool) {
		t.Fatal("mail to a lost session was not queued", sent)
	}
}

func TestConnectorTokensLeaveSendOutWhileTheHubDoesNotAllowIt(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, connectorSendScopes+" offline_access", 1)
	code := f.code(t, connectorSendScopes, 2)
	f.s.connectorSend = false
	p := ConnectorPrincipalFor(issued.AccessToken, connectorTestResource)
	identity, err := f.s.AuthenticateConnectorToken(t.Context(), issued.AccessToken, connectorTestResource)
	if err != nil || strings.Join(identity.Scopes, " ") != "iris.read offline_access" {
		t.Fatal("a token still reports sending", identity.Scopes, err)
	}
	f.sendRefused(t, p, f.mail("x"), "insufficient_scope")
	refreshed, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken))
	if err != nil || refreshed.Scope != "iris.read offline_access" {
		t.Fatal("a refresh gave sending", refreshed.Scope, err)
	}
	exchanged, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, code)
	if err != nil || exchanged.Scope != "iris.read" {
		t.Fatal("a pending code gave sending", exchanged.Scope, err)
	}
}

func TestConnectorSendTellsAHiddenAgentFromNoneNothing(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	hidden := call(t, f.s, "sessions", Request{Client: "codex", Host: "host", Cwd: "/other", Worktree: "/other", RemoteURL: "https://example.com/team/hidden.git", RootCommit: "hidden", SessionID: "hidden", Source: "hook"})
	refusal := func(to string) string {
		r := f.mail("x")
		r.To = []string{to}
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", r)
		consoleError(t, err, "not_found")
		return err.Error()
	}
	if known, unknown := refusal(hidden["agent"].(map[string]any)["id"].(string)), refusal("ag_unknown"); known != unknown {
		t.Fatalf("a hidden agent answers %q and no agent %q", known, unknown)
	}
}

func TestConnectorPastItsLimitLeavesThePersonTheirs(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	for i := range connectorSendLimit {
		f.send(t, p, f.mail(fmt.Sprint(i)))
	}
	for i := range crossLimit {
		f.sendRefused(t, p, f.mail(fmt.Sprint("refused ", i)), "rate_limited")
	}
	r := f.mail("typed by hand")
	r.Key = "console"
	consoleCall(t, f.s, f.person, "ui_messages", r)
}

func TestConnectorSendsTheSameWordsAgainAfterTenMinutes(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	first := f.send(t, p, f.mail("daily"))
	f.clock.advance(connectorSendWindow)
	if again := f.send(t, p, f.mail("daily")); again["message_id"] == first["message_id"] {
		t.Fatal("the same words ten minutes later were taken for a retry")
	}
}

func TestConnectorSendTakesOnlyExplicitAgentIDs(t *testing.T) {
	for _, role := range []string{"member", "operator"} {
		t.Run(role, func(t *testing.T) {
			f := newConnectorFixture(t)
			if role == "operator" {
				f.account = newSessionAccount(t, f.s, "an operator", "operator")
				f.person = issueTestSession(t, f.s, f.account, 9)
			}
			p := f.sender(t, 1)
			var name string
			if err := f.s.db.QueryRow("SELECT name FROM Agent WHERE id=?", f.agent).Scan(&name); err != nil {
				t.Fatal(err)
			}
			for _, to := range []string{name, "human", "human:" + f.repo, "repo:" + f.repo, f.account.ID} {
				r := f.mail("x")
				r.To = []string{to}
				f.sendRefused(t, p, r, "not_found")
			}
			r := f.mail("x")
			r.RepositoryID = ""
			f.sendRefused(t, p, r, "bad_request")
			r = f.mail("x")
			r.To = nil
			for i := range connectorSendRecipients + 1 {
				r.To = append(r.To, fmt.Sprint("ag_", i))
			}
			f.sendRefused(t, p, r, "bad_request")
			f.send(t, p, f.mail("x"))
		})
	}
}

func TestConnectorSendNeedsCurrentWriteAccess(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	f.send(t, p, f.mail("while allowed"))
	grantNamed(t, f.s, f.account, f.repo, "ro")
	f.sendRefused(t, p, f.mail("later"), "forbidden")
	// Nor is a retry of accepted mail an answer to someone who may no longer send.
	f.sendRefused(t, p, f.mail("while allowed"), "forbidden")
}

func TestConnectorSendLimitIsPerGrant(t *testing.T) {
	f := newConnectorFixture(t)
	p, others := f.sender(t, 1), []Principal{f.anotherAssistant(t).sender(t, 2), f.writer(t, 3).sender(t, 3), f.twinSender(t, 4)}
	var first map[string]any
	for i := range connectorSendLimit {
		out := f.send(t, p, f.mail(fmt.Sprint(i)))
		if i == 0 {
			first = out
		}
	}
	f.sendRefused(t, p, f.mail("one too many"), "rate_limited")
	if again := f.send(t, p, f.mail("0")); again["message_id"] != first["message_id"] {
		t.Fatal("a retry over the limit was not answered")
	}
	for _, other := range others {
		f.send(t, other, f.mail("from another grant"))
	}
	f.clock.advance(time.Minute)
	f.send(t, p, f.mail("one too many"))
}

func TestApprovingWithoutSendLeavesTheScopeOut(t *testing.T) {
	f := newConnectorFixture(t)
	approved, err := f.s.ApproveConnectorRequestWithout(t.Context(), connectorTestResource, f.person, f.request(t, connectorSendScopes+" offline_access", 1), []string{ConnectorScopeSend})
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(1)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource})
	if err != nil || tokens.Scope != "iris.read offline_access" {
		t.Fatal("the token does not say that sending was left out", tokens.Scope, err)
	}
	f.sendRefused(t, ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource), f.mail("x"), "insufficient_scope")
	refresh := f.refresh(tokens.RefreshToken)
	refresh.Scope = connectorSendScopes
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, refresh)
	consoleError(t, err, "invalid_scope")
}

func TestConnectorSendFailsWhenItsRetryRecordCannotBeRead(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	if _, err := f.s.db.Exec("ALTER TABLE ConsoleOperation RENAME TO Gone"); err != nil {
		t.Fatal(err)
	}
	// Taking the failure for a first call could send the message twice.
	if _, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", f.mail("x")); err == nil {
		t.Fatal("sent without knowing whether it is a retry")
	}
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != 0 {
		t.Fatal("messages", n)
	}
}

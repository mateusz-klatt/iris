package store

import (
	"fmt"
	"maps"
	"strings"
	"testing"
	"time"
)

// retryTime is the retry clock's current time.
func retryTime(s *Store) int64 { return (&transaction{s: s}).retryNow() }

// aDayAndMore is a jump of the wall clock past the day that a retry record lives.
const aDayAndMore = operationHorizon + time.Hour

// repeater sends as the three kinds of client whose repeats the hub has to recognise. An agent and a
// console keep the key of the call whose answer they lost; the store derives a connector's key. A
// jump of the clock or a restart can end a session, a login or an access token, and each send first
// does what the client would then do.
type repeater struct {
	*connectorFixture
	agent  Request
	to     string
	tokens ConnectorTokens
	logins byte
}

func newRepeater(t *testing.T) *repeater {
	t.Helper()
	f := newConnectorFixture(t)
	agent, _ := session(t, f.s, 1)
	_, other := session(t, f.s, 2)
	return &repeater{connectorFixture: f, agent: agent, to: agentName(other), tokens: f.tokens(t, connectorSendScopes+" offline_access", 1)}
}

func (r *repeater) agentSend(t *testing.T, words string) string {
	t.Helper()
	// After a restart the hub gives a session back only for the generation that it had. When its
	// lease is over, that is refused, and the session starts its next generation.
	_, _ = r.s.Call(t.Context(), "sessions", Request{Client: "codex", Host: "host", SessionID: "1", Cwd: "/repo/w1", Worktree: "/repo/w1", Generation: r.agent.Generation})
	r.agent, _ = session(t, r.s, 1)
	return call(t, r.s, "messages", sendTo(r.agent, words, words, r.to))["message_id"].(string)
}

func (r *repeater) consoleSend(t *testing.T, words string) string {
	t.Helper()
	r.logins++
	mail := r.mail(words)
	mail.Key = words
	return consoleCall(t, r.s, issueTestSession(t, r.s, r.account, 100+r.logins), "ui_messages", mail)["message_id"].(string)
}

// connector signs in with the access token, and with a new one once that has expired: the hub allows
// a refresh only every few minutes.
func (r *repeater) connector(t *testing.T) Principal {
	t.Helper()
	if _, err := r.s.AuthenticateConnectorToken(t.Context(), r.tokens.AccessToken, connectorTestResource); err != nil {
		if r.tokens, err = r.s.RefreshConnectorToken(t.Context(), connectorTestResource, r.auth, r.refresh(r.tokens.RefreshToken)); err != nil {
			t.Fatal(err)
		}
	}
	return ConnectorPrincipalFor(r.tokens.AccessToken, connectorTestResource)
}

func (r *repeater) connectorSend(t *testing.T, words string) string {
	t.Helper()
	return r.send(t, r.connector(t), r.mail(words))["message_id"].(string)
}

// sendAll sends the words as each kind of client and returns the message IDs they were answered with.
func (r *repeater) sendAll(t *testing.T, words string) map[string]string {
	t.Helper()
	return map[string]string{"agent": r.agentSend(t, words), "console": r.consoleSend(t, words), "connector": r.connectorSend(t, words)}
}

// repeated sends the words again and wants the first answers.
func (r *repeater) repeated(t *testing.T, words string, first map[string]string) {
	t.Helper()
	if again := r.sendAll(t, words); !maps.Equal(again, first) {
		t.Fatalf("a repeat sent again: first %v, then %v", first, again)
	}
}

// jump moves only the wall clock, as a correction or a bad time source does.
func (f *connectorFixture) jump(d time.Duration) { f.clock.wall = f.clock.wall.Add(d) }

// crash ends the hub without saving its clocks and starts it again.
func (f *connectorFixture) crash(t *testing.T) {
	t.Helper()
	f.rollBack(t, 0)
	f.s.EnableConnectorSend()
}

// stop ends the hub as a clean stop does, and starts it again after the given downtime.
func (f *connectorFixture) stop(t *testing.T, down time.Duration) {
	t.Helper()
	if err := f.s.SaveClocks(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.jump(down)
	f.crash(t)
}

// records is how many retry records are left, of all three kinds.
func (r *repeater) records(t *testing.T) int {
	t.Helper()
	return rowCount(t, r.s, "SELECT (SELECT COUNT(*) FROM Operation)+(SELECT COUNT(*) FROM ConsoleOperation)")
}

// older makes the database one that a hub from before migration 044 has used.
func (r *repeater) older(t *testing.T) {
	t.Helper()
	retentionWrite(t, r.s, removeConnectorOwnerSchema+removeRetryClockSchema+"PRAGMA user_version=43")
}

func TestARepeatAfterTheWallClockJumpsForwardSendsNothing(t *testing.T) {
	r := newRepeater(t)
	first := r.sendAll(t, "once")
	for _, d := range []time.Duration{connectorSendWindow + time.Minute, aDayAndMore} {
		r.jump(d)
		sweep(t, r.s)
		r.repeated(t, "once", first)
	}
}

// What was sent before the wall clock stepped back, and what was sent while it was behind, both keep
// their records when it is corrected.
func TestARepeatAfterACorrectedStepBackSendsNothing(t *testing.T) {
	r := newRepeater(t)
	first := r.sendAll(t, "before")
	r.jump(-aDayAndMore)
	sweep(t, r.s)
	behind := r.sendAll(t, "behind")
	r.jump(aDayAndMore)
	sweep(t, r.s)
	r.repeated(t, "before", first)
	r.repeated(t, "behind", behind)
}

func TestARepeatAfterRestartsOnAWrongClockSendsNothing(t *testing.T) {
	r := newRepeater(t)
	first := r.sendAll(t, "once")
	for _, d := range []time.Duration{aDayAndMore, -aDayAndMore} {
		r.jump(d)
		r.crash(t)
		sweep(t, r.s)
		r.repeated(t, "once", first)
	}
}

// A hub from before migration 044 judged a connector's record by the connector clock, which keeps a
// jump that was corrected later. The upgrade takes every record for new instead, so each of them goes
// after another day of running time.
func TestARepeatAcrossTheUpgradeSendsNothing(t *testing.T) {
	r := newRepeater(t)
	first := r.sendAll(t, "once")
	r.jump(aDayAndMore)
	if err := r.s.SaveClocks(t.Context()); err != nil {
		t.Fatal(err)
	}
	r.jump(-aDayAndMore)
	r.older(t)
	r.crash(t)
	sweep(t, r.s)
	r.repeated(t, "once", first)
	r.clock.advance(operationHorizon + time.Millisecond)
	sweep(t, r.s)
	if n := r.records(t); n != 0 {
		t.Fatal("records from before the upgrade left a day after it:", n)
	}
}

func TestAfterACrashTheRetryClockIsNotBehindItsRecords(t *testing.T) {
	r := newRepeater(t)
	for name, send := range map[string]func(*testing.T, string) string{"agent": r.agentSend, "console": r.consoleSend} {
		// This time is counted, but only the record says so.
		r.clock.advance(30 * time.Minute)
		send(t, name)
		stored := retryTime(r.s)
		r.crash(t)
		if now := retryTime(r.s); now != stored {
			t.Fatalf("%s: the clock resumed at %d, and the newest record is from %d", name, now, stored)
		}
	}
}

func TestOnlyACrashLosesCountedTime(t *testing.T) {
	r := newRepeater(t)
	began := retryTime(r.s)
	r.clock.advance(30 * time.Minute)
	r.stop(t, 5*time.Hour)
	if counted := time.Duration(retryTime(r.s)-began) * time.Millisecond; counted != 30*time.Minute {
		t.Fatal("after a clean stop the clock has counted", counted)
	}
	r.clock.advance(20 * time.Minute)
	sweep(t, r.s)
	r.clock.advance(40 * time.Minute)
	r.crash(t)
	if counted := time.Duration(retryTime(r.s)-began) * time.Millisecond; counted != 50*time.Minute {
		t.Fatal("after a crash 40 minutes past the last sweep the clock has counted", counted)
	}
}

func TestARetryRecordLivesForADayOfRunningTime(t *testing.T) {
	r := newRepeater(t)
	r.sendAll(t, "once")
	for range 3 {
		r.clock.advance(operationHorizon / 3)
		r.stop(t, 5*time.Hour)
	}
	sweep(t, r.s)
	if n := r.records(t); n != 3 {
		t.Fatal("records left after a day of running time, before its last millisecond:", n)
	}
	r.clock.advance(time.Millisecond)
	sweep(t, r.s)
	if n := r.records(t); n != 0 {
		t.Fatal("records left after more than a day of running time:", n)
	}
}

func TestAJumpForwardGivesAConnectorNoFreshMinute(t *testing.T) {
	r := newRepeater(t)
	for i := range connectorSendLimit {
		r.connectorSend(t, fmt.Sprint(i))
	}
	r.jump(time.Hour)
	r.sendRefused(t, r.connector(t), r.mail("after the jump"), "rate_limited")
	r.clock.advance(time.Minute)
	r.connectorSend(t, "a minute later")
}

// v0.14.0 could store a key ahead of the clock that it resumed from later. That key is the greatest of
// its request, but it is too old to be retried, so it must not hide the message sent after it.
func TestAKeyAheadOfTheClockHidesNoNewerMessage(t *testing.T) {
	r := newRepeater(t)
	request := r.fingerprint("once")
	r.plant(t, oldConnectorKey(r.grant(t), request[:], fmt.Sprintf("%020d", r.clock.Now().Add(time.Hour).UnixMilli())), request[:])
	r.crash(t)
	r.clock.advance(connectorSendWindow + time.Millisecond)
	sent := r.connectorSend(t, "once")
	if again := r.connectorSend(t, "once"); again != sent {
		t.Fatalf("the repeat of %s sent %s", sent, again)
	}
	// If both were recent, the one stored later would still answer, whatever their keys say.
	retentionWrite(t, r.s, "UPDATE ConsoleOperation SET retry_ms=? WHERE tombstone=1", retryTime(r.s)-1)
	if again := r.connectorSend(t, "once"); again != sent {
		t.Fatalf("beside a recent key ahead of the clock the repeat of %s was answered with %s", sent, again)
	}
}

// After a rollback an older hub sends the same words again and does not date the record. Back on
// this hub, that record can get the very time of the first one, and the later key decides.
func TestARepeatAfterARollbackNamesTheSecondMessage(t *testing.T) {
	r := newRepeater(t)
	r.connectorSend(t, "once")
	r.clock.advance(connectorSendWindow + time.Millisecond)
	second := r.connectorSend(t, "once")
	retentionWrite(t, r.s, "UPDATE ConsoleOperation SET retry_ms=NULL WHERE message_id=?", second)
	r.crash(t)
	if n := rowCount(t, r.s, "SELECT COUNT(DISTINCT retry_ms) FROM ConsoleOperation"); n != 1 {
		t.Fatal("the two records have different times, so the key decides nothing")
	}
	if again := r.connectorSend(t, "once"); again != second {
		t.Fatalf("the repeat of %s was answered with %s", second, again)
	}
}

func TestASweepThatCannotSaveAClockDeletesNothing(t *testing.T) {
	for _, clock := range []string{"RetryClock", "ConnectorRequestExpiry"} {
		t.Run(clock, func(t *testing.T) {
			r := newRepeater(t)
			r.sendAll(t, "once")
			r.clock.advance(operationHorizon + time.Millisecond)
			retentionWrite(t, r.s, "CREATE TRIGGER no_save BEFORE UPDATE ON "+clock+" BEGIN SELECT RAISE(ABORT,'stopped'); END")
			if _, err := r.s.Sweep(t.Context()); err == nil || !strings.Contains(err.Error(), "stopped") {
				t.Fatal("the sweep did not stop:", err)
			}
			if n := r.records(t); n != 3 {
				t.Fatal("a sweep that saved no clock left records:", n)
			}
			retentionWrite(t, r.s, "DROP TRIGGER no_save")
			sweep(t, r.s)
			if n := r.records(t); n != 0 {
				t.Fatal("the next sweep left records:", n)
			}
		})
	}
}

// Without its newest record the clock resumes behind the time that it had reached. The records left
// then look younger, which is safe, and never older.
func TestForgettingTheNewestRecordMakesNoOtherOlder(t *testing.T) {
	r := newRepeater(t)
	r.sendAll(t, "once")
	r.clock.advance(time.Hour)
	newest, registered := session(t, r.s, 3)
	call(t, r.s, "messages", sendTo(newest, "newest", "newest", r.to))
	call(t, r.s, "end", newest)
	call(t, r.s, "forget", Request{Agent: agentName(registered)})
	age := func() time.Duration {
		oldest := rowCount(t, r.s, "SELECT MIN(ms) FROM (SELECT retry_ms ms FROM Operation UNION ALL SELECT retry_ms FROM ConsoleOperation)")
		return time.Duration(retryTime(r.s)-int64(oldest)) * time.Millisecond
	}
	if n, before := r.records(t), age(); n != 3 || before != time.Hour {
		t.Fatalf("after the forget %d records are left, the oldest %v old", n, before)
	}
	r.crash(t)
	if after := age(); after != 0 {
		t.Fatalf("after the restart the oldest record is %v old", after)
	}
}

func TestTheRetryClockStartsFromTheLaterOfTheTwoClocks(t *testing.T) {
	for _, floor := range []time.Duration{-time.Hour, time.Hour} {
		r := newRepeater(t)
		r.older(t)
		retentionWrite(t, r.s, "UPDATE ConnectorRequestExpiry SET floor_ms=?", r.clock.Now().Add(floor).UnixMilli())
		r.crash(t)
		if got, want := retryTime(r.s), r.clock.Now().Add(max(floor, 0)).UnixMilli(); got != want {
			t.Errorf("with the connector clock %v from the wall clock the retry clock starts at %d, want %d", floor, got, want)
		}
	}
}

// The saves change nothing that a stream shows.
func TestSavingTheClocksWakesNoStream(t *testing.T) {
	s, clock, _ := testStore(t)
	sweep(t, s)
	changes := s.Changes()
	saved := func() int64 { return int64(rowCount(t, s, "SELECT saved_ms FROM RetryClock")) }
	clock.advance(time.Hour)
	sweep(t, s)
	if saved() != retryTime(s) {
		t.Fatal("the sweep did not save the clock")
	}
	clock.advance(time.Minute)
	if err := s.SaveClocks(t.Context()); err != nil {
		t.Fatal(err)
	}
	if saved() != retryTime(s) {
		t.Fatal("the stop did not save the clock")
	}
	select {
	case <-changes:
		t.Fatal("saving a clock woke the streams")
	default:
	}
}

// Each edit stores a record, so the day's table is large: the sweep and the start seek in it.
func TestRetryRecordQueriesSeekTheIndexes(t *testing.T) {
	s, _, _ := testStore(t)
	for _, q := range []struct {
		sql   string
		plans []string
		args  []any
	}{
		{expireOperations, []string{"SEARCH Operation USING COVERING INDEX operation_retry (retry_ms<?)"}, []any{0}},
		{expireConsoleOperations, []string{"SEARCH ConsoleOperation USING COVERING INDEX console_operation_retry (retry_ms<?)"}, []any{0}},
		{resumeRetryClockSQL, []string{"SEARCH Operation USING COVERING INDEX operation_retry", "SEARCH ConsoleOperation USING COVERING INDEX console_operation_retry"}, nil},
		{fmt.Sprintf(dateRecordsSQL, "Operation"), []string{"SEARCH Operation USING INDEX operation_retry (retry_ms=?)"}, []any{0}},
		{fmt.Sprintf(dateRecordsSQL, "ConsoleOperation"), []string{"SEARCH ConsoleOperation USING INDEX console_operation_retry (retry_ms=?)"}, []any{0}},
	} {
		plan := strings.Join(consoleExplainLines(t, s.db, q.sql, q.args), "\n")
		for _, want := range q.plans {
			if !strings.Contains(plan, want) || strings.Contains(plan, "SCAN Operation") || strings.Contains(plan, "SCAN ConsoleOperation") {
				t.Errorf("%s\nplan %s\nwant %s", q.sql, plan, want)
			}
		}
	}
}

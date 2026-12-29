package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"testing"
	"testing/synctest"
	"time"
)

// All messages have the same timestamp, so a timestamp-only cursor would
// either miss mail or revisit the start of the thread.
func sharedThread(t *testing.T, s *Store, n int) (Request, Request) {
	t.Helper()
	sender, info := session(t, s, 1)
	first := call(t, s, "messages", sendTo(sender, "start", "first", "human"))
	repo := info["repository_id"].(string)
	thread := first["thread_id"].(string)
	if _, err := s.db.Exec(`WITH RECURSIVE seq(i) AS (VALUES(2) UNION ALL SELECT i+1 FROM seq WHERE i<?)
 INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id)
 SELECT 'ms_batch_'||i,?,'shared','unread',?,?,? FROM seq`, n, sender.ExecutionID, s.clock.Now().UnixMilli(), repo, thread); err != nil {
		t.Fatal(err)
	}
	if _, err := s.db.Exec(`INSERT INTO Delivery(id,message_id,recipient_agent_id,attention)
 SELECT 'dl_'||id,id,?,1 FROM Message WHERE thread_id=? AND id<>?`, "human_"+repo, thread, first["message_id"]); err != nil {
		t.Fatal(err)
	}
	return sender, Request{Key: thread, RepositoryID: repo, LastMessageID: fmt.Sprintf("ms_batch_%d", n)}
}

func TestSharedReadPublishesEachCommit(t *testing.T) {
	for _, n := range []int{readBatchSize, 2*readBatchSize + 1} {
		t.Run(fmt.Sprint(n), func(t *testing.T) {
			s, _, _ := testStore(t)
			_, r := sharedThread(t, s, n)
			operator := createTestConsoleAccount(t, s, "Reader", "operator")
			p := consoleTestPrincipal(t, s, operator)
			other := createTestConsoleAccount(t, s, "Observer", "member")
			giveReadGrant(t, s, other, r.RepositoryID, "ro")
			watcher := consoleTestPrincipal(t, s, other)
			cursor := func() int64 {
				event := consoleCall(t, s, watcher, "ui_events", Request{})
				if event["kind"] != "changed" || len(event) != 2 {
					t.Fatalf("unexpected console event %v", event)
				}
				return event["cursor"].(int64)
			}
			events := func() int { return rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='changed'") }
			start, previous, wake := events(), cursor(), s.Changes()
			commits := 0
			ctx := WithLockObserver(t.Context(), func(_, _ time.Duration) {
				commits++
				select {
				case <-wake:
				default:
					t.Fatalf("commit %d left the waiting console asleep", commits)
				}
				next := cursor()
				if next <= previous || events() != start+commits {
					t.Fatalf("commit %d: revision %d -> %d, events %d", commits, previous, next, events()-start)
				}
				if got := rowCount(t, s, "SELECT COUNT(*) FROM Ack"); got != min(commits*readBatchSize, n) {
					t.Fatalf("commit %d acknowledged %d of %d", commits, got, n)
				}
				previous, wake = next, s.Changes()
			})
			out, err := s.CallConsole(ctx, p, "ui_read", r)
			if err != nil || len(out) != 1 || out["read"] != n || commits != (n+readBatchSize-1)/readBatchSize {
				t.Fatalf("got %v, %v in %d transactions", out, err, commits)
			}
			if got := rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE action='ui_read' AND actor_account_id=? AND outcome='accepted'", operator.ID); got != 1 {
				t.Fatalf("one call recorded %d acceptances", got)
			}
			if out := consoleCall(t, s, p, "ui_read", r); out["read"] != 0 || cursor() != previous || events() != start+commits {
				t.Fatal("retry changed mail or announced a second acknowledgement", out)
			}
		})
	}
}

func TestSharedReadLetsAnotherWriterDeliverAfterWatermark(t *testing.T) {
	s, _, _ := testStore(t)
	sender, r := sharedThread(t, s, readBatchSize+1)
	var late string
	ctx := WithLockObserver(t.Context(), func(_, _ time.Duration) {
		if late != "" {
			return
		}
		if got := rowCount(t, s, "SELECT COUNT(*) FROM Ack"); got != readBatchSize {
			t.Fatalf("writer got its turn after %d acknowledgements", got)
		}
		reply := sendTo(sender, "concurrent", "not in snapshot", "human")
		reply.ReplyTo = r.LastMessageID
		late = call(t, s, "messages", reply)["message_id"].(string)
	})
	out, err := s.Call(ctx, "ui_read", r)
	if err != nil || out["read"] != readBatchSize+1 || late == "" {
		t.Fatal(out, err, late)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM DeliveryState WHERE message_id=? AND state='pending'", late) != 1 {
		t.Fatal("mail delivered between batches was marked read")
	}
	r.LastMessageID = late
	if out := call(t, s, "ui_read", r); out["read"] != 1 {
		t.Fatal("opening the new snapshot should acknowledge only the late reply", out)
	}
}

// A hook that waits for the writer must not wait for the whole thread.
func TestAWaitingWriterGoesBeforeTheNextReadBatch(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		s, _, _ := testStore(t)
		_, r := sharedThread(t, s, 3*readBatchSize)
		var read map[string]any
		var readErr, writeErr error
		seen := 0
		s.mu.Lock()
		go func() { read, readErr = s.Call(t.Context(), "ui_read", r) }()
		synctest.Wait() // the read is first in the queue, the writer second
		go func() {
			writeErr = s.transact(t.Context(), "test_write", func(t *transaction) error {
				return t.row("SELECT COUNT(*) FROM Ack").Scan(&seen)
			})
		}()
		synctest.Wait()
		s.mu.Unlock()
		synctest.Wait()
		if readErr != nil || writeErr != nil || read["read"] != 3*readBatchSize {
			t.Fatal(read, readErr, writeErr)
		}
		if seen != readBatchSize {
			t.Fatalf("the waiting writer got its turn after %d acknowledgements, want %d", seen, readBatchSize)
		}
	})
}

func TestSharedReadCanSplitOneMessageAcrossBatches(t *testing.T) {
	s, _, _ := testStore(t)
	sender, r := sharedThread(t, s, readBatchSize-1)
	_, other := thirdReadRepository(t, s, "second")
	reply := sendTo(sender, "both", "two human inboxes and an agent", "human", "human:"+other["repository_id"].(string), agentName(other))
	reply.ReplyTo = r.LastMessageID
	r.LastMessageID = call(t, s, "messages", reply)["message_id"].(string)
	r.RepositoryID = ""
	if _, err := s.db.Exec("UPDATE Delivery SET attempt=3 WHERE message_id=?", r.LastMessageID); err != nil {
		t.Fatal(err)
	}
	var counts []int
	ctx := WithLockObserver(t.Context(), func(_, _ time.Duration) {
		counts = append(counts, rowCount(t, s, "SELECT COUNT(*) FROM Ack"))
	})
	out, err := s.Call(ctx, "ui_read", r)
	if err != nil || out["read"] != readBatchSize+1 || len(counts) != 2 || counts[0] != readBatchSize || counts[1] != readBatchSize+1 {
		t.Fatal(out, err, counts)
	}
	if got := rowCount(t, s, `SELECT COUNT(*) FROM Delivery d JOIN Ack k ON k.delivery_id=d.id
 JOIN Agent a ON a.id=d.recipient_agent_id WHERE d.message_id=? AND a.client='human'
 AND d.execution_id='operator_'||a.repository_id AND k.execution_id=d.execution_id
 AND k.attempt=3 AND d.attempt=3 AND d.attention=0`, r.LastMessageID); got != 2 {
		t.Fatalf("got %d human receipts with the right reader and attempt", got)
	}
}

func TestSharedReadSeeksWithinTiedTimestamps(t *testing.T) {
	s, _, _ := testStore(t)
	plan := strings.Join(consoleExplainLines(t, s.db, readBatchSQL,
		[]any{"repo", "thread", 1000, 100, 200, 300, readBatchSize + 1}), "\n")
	if !strings.Contains(plan, "message_thread (thread_id=? AND created_ms=? AND rowid>?") ||
		!strings.Contains(plan, "message_thread (thread_id=? AND created_ms>?") ||
		strings.Contains(plan, "TEMP B-TREE") || strings.Contains(plan, "SCAN Ack") {
		t.Fatalf("read must seek in both index ranges without sorting the thread or scanning receipts:\n%s", plan)
	}
}

// A read of named messages starts at their IDs and reads only their deliveries. A long thread
// or a hub with much mail costs it no more.
func TestAReadOfNamedMessagesReadsOnlyTheirDeliveries(t *testing.T) {
	s, _, _ := testStore(t)
	plan := consoleExplainLines(t, s.db, readShownSQL,
		[]any{"repo", "thread", 100, `["ms_one"]`, readBatchSize + 1})
	if !planHas(plan,
		"SEARCH m USING INDEX sqlite_autoindex_Message_1 (id=?)",
		"SEARCH d USING INDEX sqlite_autoindex_Delivery_2 (message_id=?)") {
		t.Fatalf("read must seek the messages named, then their deliveries:\n%s", strings.Join(plan, "\n"))
	}
}

// Messages to several operators can hold more deliveries than one transaction takes.
func TestAReadOfNamedMessagesReleasesTheWriterBetweenBatches(t *testing.T) {
	s, _, _ := testStore(t)
	sender, r := sharedThread(t, s, shownMessages)
	r.RepositoryID = ""
	for _, name := range []string{"second", "third"} {
		_, other := thirdReadRepository(t, s, name)
		repo := other["repository_id"].(string)
		reply := sendTo(sender, name, "opens the mailbox", "human:"+repo)
		reply.ReplyTo = r.LastMessageID
		call(t, s, "messages", reply)
		if _, err := s.db.Exec(`INSERT INTO Delivery(id,message_id,recipient_agent_id,attention)
 SELECT 'dl_'||?1||id,id,'human_'||?1,1 FROM Message WHERE thread_id=?2 AND body='unread'`, repo, r.Key); err != nil {
			t.Fatal(err)
		}
	}
	for i := 2; i <= shownMessages; i++ {
		r.MessageIDs = append(r.MessageIDs, fmt.Sprintf("ms_batch_%d", i))
	}
	shown := 3 * len(r.MessageIDs)
	var counts []int
	ctx := WithLockObserver(t.Context(), func(_, _ time.Duration) {
		counts = append(counts, rowCount(t, s, "SELECT COUNT(*) FROM Ack"))
	})
	out, err := s.Call(ctx, "ui_read", r)
	if err != nil || out["read"] != shown || len(counts) != 2 || counts[0] != readBatchSize || counts[1] != shown {
		t.Fatalf("read %v, %v with %v acknowledged after each commit, want %d and %d", out, err, counts, readBatchSize, shown)
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM DeliveryState WHERE state='pending'"); got != 3 {
		t.Fatalf("%d deliveries are unread, want the three that no ID named", got)
	}
}

// A client that goes away as a batch commits must neither stop nor hide that commit.
func TestSharedReadFinishesACommitThatItsClientNoLongerWaitsFor(t *testing.T) {
	s, _, file := testStore(t)
	_, r := sharedThread(t, s, readBatchSize+1)
	fault := installFaultDriver(t, s, file)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fault.onCommit = cancel
	wake := s.Changes()
	out, err := s.Call(ctx, "ui_read", r)
	if !errors.Is(err, context.Canceled) || out != nil {
		t.Fatalf("read without a client returned %v, %v", out, err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("the committed batch left the waiting consoles asleep")
	}
	if got := rowCount(t, s, "SELECT COUNT(*) FROM Ack"); got != readBatchSize {
		t.Fatalf("read acknowledged %d messages, want the first batch of %d", got, readBatchSize)
	}
}

// A caller that cancels just as SQLite commits a revocation must still evict in-memory connector
// admission and wake waiting streams (#864, point 54).
func TestRevocationFinishesACommitThatItsCallerCancels(t *testing.T) {
	s, _, file := testStore(t)
	account := createTestConsoleAccount(t, s, "member", "member")
	consoleReader := issueTestSession(t, s, account, 1)
	client, secret, err := s.AddConnectorClient(t.Context(), "Claude", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, challenge := pkcePair(1)
	authReq, err := s.RequestConnectorAuthorization(t.Context(), connectorTestResource, ConnectorAuthorization{
		ClientID: client.ID, RedirectURI: connectorTestRedirect, CodeChallenge: challenge,
		CodeChallengeMethod: "S256", State: "s1", Scope: ConnectorScopeRead, Resource: connectorTestResource,
	})
	if err != nil {
		t.Fatal(err)
	}
	approved, err := s.ApproveConnectorRequest(t.Context(), connectorTestResource, consoleReader, authReq)
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(1)
	tokens, err := s.ExchangeConnectorCode(t.Context(), connectorTestResource,
		ConnectorClientAuth{ID: client.ID, Secret: secret, Method: ConnectorSecretBasic},
		ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource})
	if err != nil {
		t.Fatal(err)
	}
	if s.ConnectorTokenCandidate(tokens.AccessToken, connectorTestResource) == "" {
		t.Fatal("expected connector token in admission cache before disable")
	}

	fault := installFaultDriver(t, s, file)
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	fault.onCommit = cancel
	wake := s.Changes()
	if _, err := s.ReplaceConsoleAccess(ctx, account.ID, account.EditRevision, "member", true, nil); err != nil {
		t.Fatalf("ReplaceConsoleAccess cancelled at COMMIT returned %v, want nil", err)
	}
	select {
	case <-wake:
	default:
		t.Fatal("the committed revocation left waiting streams asleep")
	}
	if got := s.ConnectorTokenCandidate(tokens.AccessToken, connectorTestResource); got != "" {
		t.Fatalf("revoked connector token remained in admission cache as %q", got)
	}
}

func TestSharedReadMeetsAMergeBetweenBatches(t *testing.T) {
	for _, wholeHub := range []bool{true, false} {
		t.Run(fmt.Sprintf("whole hub %t", wholeHub), func(t *testing.T) {
			s, _, _ := testStore(t)
			_, r := sharedThread(t, s, readBatchSize+3)
			from := r.RepositoryID
			_, other := thirdReadRepository(t, s, "destination")
			into := other["repository_id"].(string)
			if wholeHub {
				r.RepositoryID = ""
			}
			merged := false
			ctx := WithLockObserver(t.Context(), func(_, _ time.Duration) {
				if !merged {
					merged = true
					call(t, s, "merge", mergeRequest(from, into, false))
				}
			})
			out, err := s.Call(ctx, "ui_read", r)
			if wholeHub {
				if err != nil || out["read"] != readBatchSize+3 {
					t.Fatal("a merge stopped the whole-hub read", out, err)
				}
				// The second batch must look its operator up again, not reuse the first one's.
				if got := rowCount(t, s, "SELECT COUNT(*) FROM Ack WHERE execution_id=?", "operator_"+into); got != 3 {
					t.Fatalf("the destination's operator has %d receipts, want 3", got)
				}
			} else {
				consoleError(t, err, "not_found")
				if got := rowCount(t, s, "SELECT COUNT(*) FROM Ack"); got != readBatchSize {
					t.Fatalf("read acknowledged %d messages before the merge, want %d", got, readBatchSize)
				}
				r.RepositoryID = into
				if out := call(t, s, "ui_read", r); out["read"] != 3 {
					t.Fatal("the destination did not finish the remaining mail", out)
				}
			}
			if got := rowCount(t, s, `SELECT COUNT(*) FROM Ack k JOIN Execution e ON e.id=k.execution_id WHERE e.repository_id=?`, into); got != readBatchSize+3 {
				t.Fatalf("%d receipts belong to the destination, want %d", got, readBatchSize+3)
			}
		})
	}
}

func TestInterruptedSharedReadCanResume(t *testing.T) {
	for _, stop := range []string{"cancel", "logout", "disable", "shutdown", "commit failure"} {
		t.Run(stop, func(t *testing.T) {
			s, clock, file := testStore(t)
			_, r := sharedThread(t, s, readBatchSize+3)
			actor := createTestConsoleAccount(t, s, "Reader", "operator")
			other := createTestConsoleAccount(t, s, "Other", "operator")
			p := consoleTestPrincipal(t, s, actor)
			before := consoleRevision(t, s, other)
			events := rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='changed'")
			var fault *storageFault
			if stop == "commit failure" {
				fault = installFaultDriver(t, s, file)
			}
			ctx, cancel := context.WithCancel(t.Context())
			defer cancel()
			stopped := false
			ctx = WithLockObserver(ctx, func(_, _ time.Duration) {
				if stopped {
					return
				}
				stopped = true
				var err error
				switch stop {
				case "cancel":
					cancel()
				case "logout":
					err = s.DeleteConsoleSession(t.Context(), p.SessionDigest)
				case "disable":
					_, err = s.ReplaceConsoleAccess(t.Context(), actor.ID, actor.EditRevision, "operator", true, nil)
				case "shutdown":
					err = s.Close()
				case "commit failure":
					fault.discover = true
				}
				if err != nil {
					t.Fatal(err)
				}
			})
			out, err := s.CallConsole(ctx, p, "ui_read", r)
			if err == nil || out != nil {
				t.Fatalf("interrupted read returned %v, %v", out, err)
			}
			switch stop {
			case "logout", "disable":
				consoleError(t, err, "unauthorized")
			case "cancel":
				if !errors.Is(err, context.Canceled) {
					t.Fatal(err)
				}
			case "shutdown":
				s, err = Open(file, clock)
				if err != nil {
					t.Fatal(err)
				}
				defer func() { _ = s.Close() }()
			case "commit failure":
				fault.discover = false
				if !errors.Is(err, errStorageFault) {
					t.Fatal(err)
				}
			}
			if got := rowCount(t, s, "SELECT COUNT(*) FROM Ack"); got != readBatchSize {
				t.Fatalf("interruption left %d acknowledgements", got)
			}
			if consoleRevision(t, s, other) <= before || rowCount(t, s, "SELECT COUNT(*) FROM Event WHERE kind='changed'") != events+1 {
				t.Fatal("committed batch missing from console or event log")
			}
			if rowCount(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE actor_account_id=? AND action='ui_read' AND outcome='accepted'", actor.ID) != 1 {
				t.Fatal("missing or duplicate acceptance for the interrupted request")
			}
			if stop == "logout" || stop == "disable" {
				p = consoleTestPrincipal(t, s, other)
			}
			if out := consoleCall(t, s, p, "ui_read", r); out["read"] != 3 {
				t.Fatal("retry did not finish exactly the remaining deliveries", out)
			}
		})
	}
}

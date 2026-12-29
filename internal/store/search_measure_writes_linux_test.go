//go:build linux

package store

import (
	"context"
	"errors"
	"fmt"
	"strings"
)

// Run before a scope disappears, while the external content still exists.
// The bit keeps us from issuing an FTS5 delete for an unbuilt posting.
func measureUnindex(t *transaction, messageID string) error {
	if err := measurePostings(t, messageID, "", true); err != nil {
		return err
	}
	_, err := t.exec(`INSERT INTO MessageSearch(MessageSearch,rowid,subject,body)
 SELECT 'delete',rowid,subject,body FROM Message WHERE id=?`, messageID)
	return err
}

// An empty repo selects all the message's scopes. New memberships start unindexed.
func measurePostings(t *transaction, messageID, repo string, remove bool) error {
	rows, err := t.rows(`SELECT r.n FROM MessageScope ms LEFT JOIN MeasureRepo r ON r.repo=ms.repository_id
 WHERE ms.message_id=? AND (?='' OR ms.repository_id=?) AND ms.indexed=?`, messageID, repo, repo, remove)
	if err != nil {
		return err
	}
	var numbers []int
	for rows.Next() {
		var n int
		rows.Scan(&n)
		numbers = append(numbers, n)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	for _, n := range numbers {
		table := measureFTS(n)
		columns, values := "", ""
		if remove {
			columns, values = table+",", "'delete',"
		}
		if _, err = t.exec("INSERT INTO "+table+"("+columns+"rowid,subject,body) SELECT "+values+"rowid,subject,body FROM Message WHERE id=?", messageID); err != nil {
			return err
		}
	}
	_, err = t.exec(`UPDATE MessageScope SET indexed=? WHERE message_id=? AND (?='' OR repository_id=?) AND indexed=?`, !remove, messageID, repo, repo, remove)
	return err
}

// The timed path includes delivery and inbox event writes, but omits recipient
// discovery, permission checks, request caching and the HTTP exchange.
func measureDeliver(t *transaction, token string, at int64, recipients []int, indexed bool) error {
	body := strings.Repeat("Sample build finished and the integration tests passed. ", 18)
	if _, err := t.exec(`INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id)
 VALUES(?,'measure-e1',?,?,?,'measure-r1',?)`, token, token, body, at, token); err != nil {
		return err
	}
	for _, n := range recipients {
		agent := fmt.Sprintf("measure-a%d", n)
		delivery := fmt.Sprintf("%s-%d", token, n)
		if _, err := t.exec("INSERT INTO Delivery(id,message_id,recipient_agent_id,attention) VALUES(?,?,?,1)", delivery, token, agent); err != nil {
			return err
		}
		if err := t.event(agent, "", "inbox_changed", delivery); err != nil {
			return err
		}
	}
	if indexed {
		return measurePostings(t, token, "", false)
	}
	return nil
}

// Check the actual postings outside the timed writes. Reading a content-backed
// FTS5 table without MATCH would read Message even for an empty index.
func measureCheckHit(ctx context.Context, s *Store, table, token string, want int) error {
	var got int
	if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM "+table+" WHERE "+table+" MATCH ?", token).Scan(&got); err != nil {
		return err
	}
	if got != want {
		return errors.New("unexpected synthetic term count")
	}
	return nil
}

func measureWrites(ctx context.Context, s *Store, indexed bool, samples int) (any, error) {
	out := map[string]any{}
	stage := "a"
	if indexed {
		stage = "b"
	}
	for _, c := range []struct {
		name       string
		recipients []int
		scopes     int
	}{
		{"local", []int{1}, 1},
		{"cross", []int{2}, 2},
		{"fanout", []int{2, 3, 4}, 4},
	} {
		var token string
		var spans []measureSpan
		for i := range samples {
			token = fmt.Sprintf("measure%s%s%08d", c.name, stage, i)
			span, err := measureWrite(ctx, s, func(t *transaction) error {
				return measureDeliver(t, token, t.s.clock.Now().UnixMilli(), c.recipients, indexed)
			})
			if err != nil {
				return nil, err
			}
			spans = append(spans, span)
		}
		// Check the last message of each series on the committed database.
		var n int
		if err := s.db.QueryRowContext(ctx, "SELECT count(*) FROM MessageScope WHERE message_id=? AND indexed=?", token, indexed).Scan(&n); err != nil {
			return nil, err
		}
		if n != c.scopes {
			return nil, errors.New("unexpected synthetic scope count")
		}
		if err := measureCheckHit(ctx, s, "MessageSearch", token, 1); err != nil {
			return nil, err
		}
		if indexed {
			for j := 1; j <= c.scopes; j++ {
				if err := measureCheckHit(ctx, s, measureFTS(j), token, 1); err != nil {
					return nil, err
				}
			}
		}
		out[c.name] = measureSpans(spans)
	}
	return out, nil
}

func measureArrival(ctx context.Context, s *Store, behind bool) error {
	token, at := "measurearrivallate", int64(9000000000000)
	if behind {
		token, at = "measurearrivalearly", 1
	}
	if _, err := measureWrite(ctx, s, func(t *transaction) error { return measureDeliver(t, token, at, []int{2}, true) }); err != nil {
		return err
	}
	return measureCheckHit(ctx, s, measureFTS(1), token, 1)
}

// Exercise only the index-relevant part of a handover and forget on an
// unacknowledged, single-recipient delivery. This is a synthetic-only probe.
func measureMutations(ctx context.Context, s *Store, batch int) (any, error) {
	const token = "measurehandover"
	const merged = "measuremerge"
	if _, err := measureWrite(ctx, s, func(t *transaction) error {
		now := t.s.clock.Now().UnixMilli()
		if err := measureDeliver(t, token, now, []int{2}, true); err != nil {
			return err
		}
		return measureDeliver(t, merged, now, []int{4}, true)
	}); err != nil {
		return nil, err
	}

	move, err := measureWrite(ctx, s, func(t *transaction) error {
		if err := measurePostings(t, token, "measure-r2", true); err != nil {
			return err
		}
		if _, err := t.exec(`UPDATE Delivery SET recipient_agent_id='measure-a4',execution_id=NULL,attention=1,receipt_due_ms=NULL WHERE id=?`, token+"-2"); err != nil {
			return err
		}
		if err := t.event("measure-a4", "", "inbox_changed", token+"-2"); err != nil {
			return err
		}
		return measurePostings(t, token, "", false)
	})
	if err != nil {
		return nil, err
	}
	for n, want := range []int{1, 0, 0, 1} {
		if err := measureCheckHit(ctx, s, measureFTS(n+1), token, want); err != nil {
			return nil, err
		}
	}
	forget, err := measureWrite(ctx, s, func(t *transaction) error {
		if err := measureUnindex(t, token); err != nil {
			return err
		}
		if _, err := t.exec("DELETE FROM Delivery WHERE message_id=?", token); err != nil {
			return err
		}
		_, err := t.exec("DELETE FROM Message WHERE id=?", token)
		return err
	})
	if err != nil {
		return nil, err
	}
	for _, table := range []string{"MessageSearch", measureFTS(1), measureFTS(4)} {
		if err := measureCheckHit(ctx, s, table, token, 0); err != nil {
			return nil, err
		}
	}

	// Execute the store's merge inside the same transaction as retirement.
	// This probe runs no readers until the destination has been rebuilt.
	merge, err := measureWrite(ctx, s, func(t *transaction) error {
		for _, n := range []int{4, 3} {
			if _, err := t.exec("DROP TABLE " + measureFTS(n)); err != nil {
				return err
			}
		}
		if _, err := t.exec("DELETE FROM MeasureRepo WHERE n=4"); err != nil {
			return err
		}
		if _, err := t.mergeRepositories(Request{FromRepository: "measure-r4", IntoRepository: "measure-r3"}); err != nil {
			return err
		}
		if _, err := t.exec("UPDATE MessageScope SET indexed=0 WHERE repository_id='measure-r3'"); err != nil {
			return err
		}
		return measureCreateFTS(t, 3)
	})
	if err != nil {
		return nil, err
	}
	rebuild, err := measureFillRepo(ctx, s, 3, batch)
	if err != nil {
		return nil, err
	}
	if err := measureCheckHit(ctx, s, measureFTS(3), merged, 1); err != nil {
		return nil, err
	}
	return map[string]any{
		"handover": measureSpans([]measureSpan{move}),
		"forget":   measureSpans([]measureSpan{forget}),
		"merge":    measureSpans([]measureSpan{merge}),
		"rebuild":  measureSpans(rebuild),
	}, nil
}

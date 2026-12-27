package store

import (
	"context"
	"encoding/json"
	"reflect"
	"slices"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

// ballotBox is a hub on which three agents of one repository settle a question.
type ballotBox struct {
	s                  *Store
	clock              *fakeClock
	file               string
	opener, anna, bert Request
	names              []string // opener, anna, bert
}

func newBallotBox(t *testing.T) *ballotBox {
	t.Helper()
	b := &ballotBox{}
	b.s, b.clock, b.file = testStore(t)
	for i, r := range []*Request{&b.opener, &b.anna, &b.bert} {
		in, out := session(t, b.s, i+1)
		*r, b.names = in, append(b.names, agentName(out))
	}
	return b
}

// question is a request of the opener that asks anna and bert.
func (b *ballotBox) question(key string) Request {
	r := sendTo(b.opener, key, "Which one?", b.names[1], b.names[2])
	r.Subject, r.Options = "Colour", []string{"red", "green", "blue"}
	return r
}

func (b *ballotBox) ask(t *testing.T, r Request) string {
	t.Helper()
	return call(t, b.s, "vote_open", r)["vote_id"].(string)
}

func ballot(voter Request, key, vote string, choice int) Request {
	voter.Key, voter.VoteID, voter.Choice = key, vote, choice
	return voter
}

func (b *ballotBox) result(t *testing.T, reader Request, vote string) map[string]any {
	t.Helper()
	reader.VoteID = vote
	return onlyVote(t, call(t, b.s, "votes", reader))
}

func onlyVote(t *testing.T, page map[string]any) map[string]any {
	t.Helper()
	list := page["votes"].([]map[string]any)
	if len(list) != 1 || page["next"] != "" {
		t.Fatalf("want one vote, got %v", page)
	}
	return list[0]
}

func expectFields(t *testing.T, got map[string]any, want map[string]any) {
	t.Helper()
	for name, value := range want {
		if !reflect.DeepEqual(got[name], value) {
			t.Fatalf("%s is %#v, want %#v, in %v", name, got[name], value, got)
		}
	}
}

func expectNone(t *testing.T, got map[string]any, names ...string) {
	t.Helper()
	for _, name := range names {
		if _, there := got[name]; there {
			t.Fatalf("%s shows in %v", name, got)
		}
	}
}

func TestAVoteCountsOneBallotOfEachVoterAndClosesWithTheLast(t *testing.T) {
	b := newBallotBox(t)
	question := b.question("q")
	question.Choice = 2
	out := call(t, b.s, "vote_open", question)
	id := out["vote_id"].(string)
	expectFields(t, out, map[string]any{"message_id": id, "thread_id": id, "closes_at": b.clock.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)})
	mail := call(t, b.s, "inbox", b.anna)["deliveries"].([]map[string]any)
	if len(mail) != 1 || mail[0]["message_id"] != id {
		t.Fatalf("the question did not arrive as mail: %v", mail)
	}

	// Before its own ballot, a voter learns how many voted, and the choice that came with the question.
	before := b.result(t, b.anna, id)
	expectFields(t, before, map[string]any{"closed": false, "voters": 3, "voted": 1, "missing": 2, "opener_choice": 2})
	expectNone(t, before, "counts", "leading", "ballots", "your_choice")

	first := call(t, b.s, "vote_cast", ballot(b.anna, "a1", id, 1))
	if first["thread_id"] != id {
		t.Fatalf("the ballot is no reply in the question's thread: %v", first)
	}
	seen := first["vote"].(map[string]any)
	expectFields(t, seen, map[string]any{"closed": false, "your_choice": 1, "voted": 2, "missing": 1, "counts": []int{1, 1, 0}})
	expectNone(t, seen, "leading", "ballots")
	expectNone(t, b.result(t, b.bert, id), "counts")

	// A second ballot of the same agent replaces its first one.
	call(t, b.s, "vote_cast", ballot(b.anna, "a2", id, 2))
	last := ballot(b.bert, "b1", id, 3)
	last.Body = "I choose option 1, count me there"
	expectFields(t, call(t, b.s, "vote_cast", last)["vote"].(map[string]any),
		map[string]any{"closed": true, "voted": 3, "missing": 0, "counts": []int{0, 2, 1}, "leading": []int{2}})

	repo := b.result(t, b.opener, id)["ballots"].([]map[string]any)
	choices := map[string]any{}
	for _, one := range repo {
		choices[one["voter"].(string)] = one["choice"]
	}
	if want := map[string]any{b.names[0]: 2, b.names[1]: 2, b.names[2]: 3}; !reflect.DeepEqual(choices, want) {
		t.Fatalf("the opener sees %v, want %v", choices, want)
	}
	subjects := []string{}
	for _, d := range call(t, b.s, "inbox", b.opener)["deliveries"].([]map[string]any) {
		subjects = append(subjects, d["subject"].(string))
	}
	slices.Sort(subjects)
	if want := []string{"Vote 1: red", "Vote 2: green", "Vote 3: blue"}; !slices.Equal(subjects, want) {
		t.Fatalf("the opener got %q, want %q", subjects, want)
	}
	refusedWith(t, b.s, "vote_cast", ballot(b.anna, "a3", id, 1), "conflict")
}

func TestAVoteEndsAtItsDeadline(t *testing.T) {
	b := newBallotBox(t)
	question := b.question("q")
	question.ClosesInMinutes = 5
	id := b.ask(t, question)
	b.clock.advance(5*time.Minute - time.Millisecond)
	call(t, b.s, "vote_cast", ballot(b.anna, "a1", id, 1))
	b.clock.advance(time.Millisecond)
	refusedWith(t, b.s, "vote_cast", ballot(b.anna, "a2", id, 2), "conflict")
	refusedWith(t, b.s, "vote_cast", ballot(b.bert, "b1", id, 2), "conflict")
	// Once it is closed, a voter that never voted sees the numbers too.
	got := b.result(t, b.bert, id)
	expectFields(t, got, map[string]any{"closed": true, "missing": 1, "counts": []int{1, 0, 0}, "leading": []int{1}})
	expectNone(t, got, "your_choice", "ballots")

	silent := b.ask(t, b.question("silent"))
	b.clock.advance(24 * time.Hour)
	opener, _ := session(t, b.s, 1)
	expectNone(t, b.result(t, opener, silent), "leading")
}

func TestATieHasSeveralLeadingOptions(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	call(t, b.s, "vote_cast", ballot(b.anna, "a", id, 3))
	expectFields(t, call(t, b.s, "vote_cast", ballot(b.bert, "b", id, 1))["vote"].(map[string]any), map[string]any{"leading": []int{1, 3}})
}

func TestTheLastTwoBallotsAtOnceBothCount(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	closed := make(chan bool, 2)
	var wait sync.WaitGroup
	for i, voter := range []Request{b.anna, b.bert} {
		wait.Go(func() {
			out, err := b.s.Call(context.Background(), "vote_cast", ballot(voter, "k", id, i+1))
			if err != nil {
				t.Error(err)
				return
			}
			closed <- out["vote"].(map[string]any)["closed"].(bool)
		})
	}
	wait.Wait()
	close(closed)
	n := 0
	for last := range closed {
		if last {
			n++
		}
	}
	if n != 1 {
		t.Fatalf("%d ballots closed the vote, want 1", n)
	}
	expectFields(t, b.result(t, b.opener, id), map[string]any{"counts": []int{1, 1, 0}, "missing": 0})
}

func TestARepeatedCallNeitherAsksNorCountsTwice(t *testing.T) {
	b := newBallotBox(t)
	question := b.question("q")
	id := b.ask(t, question)
	if again := b.ask(t, question); again != id {
		t.Fatalf("the retry opened %s next to %s", again, id)
	}
	other := question
	other.Options = []string{"red", "green"}
	refusedWith(t, b.s, "vote_open", other, "key_reused")

	cast := ballot(b.anna, "k", id, 1)
	reply := call(t, b.s, "vote_cast", cast)["message_id"]
	if again := call(t, b.s, "vote_cast", cast)["message_id"]; again != reply {
		t.Fatalf("the retry sent %v next to %v", again, reply)
	}
	cast.Choice = 2
	refusedWith(t, b.s, "vote_cast", cast, "key_reused")
	if n := count(t, b.s, "SELECT COUNT(*) FROM Message"); n != 2 {
		t.Fatalf("%d messages are stored, want the question and one ballot", n)
	}
}

// A voter that lost the answer has no key to ask with again. So the hub itself knows a ballot that is
// there already, also when it was the one that closed the vote.
func TestTheSameBallotWithANewKeyIsNotSentAgain(t *testing.T) {
	b := newBallotBox(t)
	question := b.question("q")
	question.Choice = 2
	id := b.ask(t, question)
	call(t, b.s, "vote_cast", ballot(b.anna, "a1", id, 1))
	last := ballot(b.bert, "b1", id, 1)
	last.Body = "it is calmer"
	sent := call(t, b.s, "vote_cast", last)
	last.Key = "b2"
	again := call(t, b.s, "vote_cast", last)
	expectFields(t, again, map[string]any{"message_id": sent["message_id"], "thread_id": id, "deliveries": []map[string]any{}, "vote": sent["vote"]})
	if n := count(t, b.s, "SELECT COUNT(*) FROM Message"); n != 3 {
		t.Fatalf("%d messages are stored, want the question and two ballots", n)
	}

	// Anything else is a new ballot, and the vote is closed.
	other := last
	other.Key, other.Body = "b3", "another reason"
	refusedWith(t, b.s, "vote_cast", other, "conflict")
	last.Key, last.Choice = "b4", 2
	refusedWith(t, b.s, "vote_cast", last, "conflict")
}

func TestARepeatedBallotRetriesAcrossSessionRecoveryAndUpgrades(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))

	first := ballot(b.anna, "a1", id, 1)
	first.Body = "same reason"
	sent := call(t, b.s, "vote_cast", first)

	// Session 2 ("anna") loses its lease and re-registers at Generation 2 of the same SessionID ("2").
	b.clock.advance(20 * time.Minute)
	gen2, _ := session(t, b.s, 2)
	if gen2.ExecutionID == b.anna.ExecutionID || gen2.Generation <= b.anna.Generation {
		t.Fatalf("expected new generation for anna, got %v after %v", gen2, b.anna)
	}

	// Repeating the same choice and reason under a fresh key hits repeatedBallot (reusing Gen 1's reply),
	// and retrying that exact request in Gen 2 and after another recovery in Gen 3 returns the cached answer.
	repeat := ballot(gen2, "a2", id, 1)
	repeat.Body = "same reason"
	got2 := call(t, b.s, "vote_cast", repeat)
	expectFields(t, got2, map[string]any{"message_id": sent["message_id"], "thread_id": id, "deliveries": []map[string]any{}})
	sameJSON := func(a, b map[string]any) bool {
		ra, errA := json.Marshal(a)
		rb, errB := json.Marshal(b)
		return errA == nil && errB == nil && string(ra) == string(rb)
	}
	if retrySameGen := call(t, b.s, "vote_cast", repeat); !sameJSON(retrySameGen, got2) {
		t.Fatalf("retry in same recovered generation returned %v, want %v", retrySameGen, got2)
	}

	b.clock.advance(20 * time.Minute)
	gen3, annaOut := session(t, b.s, 2)
	retryNextGen := ballot(gen3, "a2", id, 1)
	retryNextGen.Body = "same reason"
	if got3 := call(t, b.s, "vote_cast", retryNextGen); !sameJSON(got3, got2) {
		t.Fatalf("retry in next generation returned %v, want %v", got3, got2)
	}

	// Reusing the key with different arguments or from a different session of the same agent is refused.
	diffChoice := retryNextGen
	diffChoice.Choice = 2
	refusedWith(t, b.s, "vote_cast", diffChoice, "key_reused")

	call(t, b.s, "end", gen3)
	newSessOut := call(t, b.s, "sessions", Request{
		Client: "codex", Host: "host", Cwd: "/repo/w2", Worktree: "/repo/w2",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
		SessionID: "2-later-session", Source: "hook",
	})
	if agentName(newSessOut) != agentName(annaOut) {
		t.Fatalf("new session landed on %s, want %s", agentName(newSessOut), agentName(annaOut))
	}
	newSess := Request{ExecutionID: newSessOut["execution_id"].(string), Generation: newSessOut["generation"].(int64)}
	otherSessionSameBallot := ballot(newSess, "a2", id, 1)
	otherSessionSameBallot.Body = "same reason"
	refusedWith(t, b.s, "vote_cast", otherSessionSameBallot, "key_reused")

	// A v1.4.0 Operation row stored before upgrading to session-scoped hashes still replays across recovery.
	annaID := annaOut["agent"].(map[string]any)["id"].(string)
	v140Hash := hashVoteV140("vote_cast", first)
	if _, err := b.s.db.Exec("UPDATE Operation SET request_hash=? WHERE principal_agent_id=? AND key='a1'", v140Hash, annaID); err != nil {
		t.Fatal(err)
	}
	b.clock.advance(20 * time.Minute)
	newSessGen2Out := call(t, b.s, "sessions", Request{
		Client: "codex", Host: "host", Cwd: "/repo/w2", Worktree: "/repo/w2",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root",
		SessionID: "2", Source: "hook",
	})
	gen4 := Request{ExecutionID: newSessGen2Out["execution_id"].(string), Generation: newSessGen2Out["generation"].(int64)}
	v140Retry := ballot(gen4, "a1", id, 1)
	v140Retry.Body = "same reason"
	if replayed := call(t, b.s, "vote_cast", v140Retry); replayed["message_id"] != sent["message_id"] {
		t.Fatalf("v1.4.0 retry across recovery returned %v, want %v", replayed, sent)
	}
}

func TestOnlyAVoterHasABallot(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	stranger, _ := session(t, b.s, 4)
	refusedWith(t, b.s, "vote_cast", ballot(stranger, "k", id, 1), "not_found")
	refusedWith(t, b.s, "votes", ballot(stranger, "", id, 0), "not_found")
	refusedWith(t, b.s, "vote_cast", ballot(b.anna, "k", "ms_unknown", 1), "not_found")
	refusedWith(t, b.s, "vote_cast", ballot(b.opener, "k", id, 1), "forbidden")
	for _, choice := range []int{-1, 0, 4} {
		refusedWith(t, b.s, "vote_cast", ballot(b.anna, "k", id, choice), "bad_request")
	}
	long := ballot(b.anna, "k", id, 1)
	long.Body = strings.Repeat("x", 16385)
	refusedWith(t, b.s, "vote_cast", long, "too_large")
	for _, op := range []string{"vote_open", "vote_cast"} {
		refusedWith(t, b.s, op, Request{ExecutionID: b.anna.ExecutionID}, "bad_request")
	}
	refusedWith(t, b.s, "vote_cast", ballot(b.anna, "", id, 1), "bad_request")
	unknown := Request{ExecutionID: "ex_unknown", Generation: 1}
	for _, op := range []string{"vote_open", "vote_cast", "votes"} {
		refusedWith(t, b.s, op, unknown, "lost")
	}
	expectFields(t, b.result(t, b.opener, id), map[string]any{"voted": 0})
	expectNone(t, b.result(t, b.opener, id), "opener_choice", "your_choice")

	// The voters have seen the opener's own ballot, so it stays.
	mine := b.question("mine")
	mine.Choice = 1
	refusedWith(t, b.s, "vote_cast", ballot(b.opener, "k", b.ask(t, mine), 2), "conflict")
}

func TestAVoteThatCannotWorkIsRefused(t *testing.T) {
	b := newBallotBox(t)
	for name, c := range map[string]struct {
		change func(*Request)
		code   string
	}{
		"no voters":            {func(r *Request) { r.To = nil }, "bad_request"},
		"too many voters":      {func(r *Request) { r.To = slices.Repeat([]string{b.names[1]}, 21) }, "bad_request"},
		"a person":             {func(r *Request) { r.To = []string{"human"} }, "bad_request"},
		"a repository's inbox": {func(r *Request) { r.To = []string{"human:project"} }, "bad_request"},
		"a repository":         {func(r *Request) { r.To = []string{"repo:project"} }, "bad_request"},
		"an unknown agent":     {func(r *Request) { r.To = []string{"nobody"} }, "not_found"},
		"the opener":           {func(r *Request) { r.To = append(r.To, b.names[0]) }, "bad_request"},
		"one option":           {func(r *Request) { r.Options = r.Options[:1] }, "bad_request"},
		"seven options":        {func(r *Request) { r.Options = strings.Split("1234567", "") }, "bad_request"},
		"an empty option":      {func(r *Request) { r.Options[1] = " " }, "bad_request"},
		"a long option":        {func(r *Request) { r.Options[1] = strings.Repeat("x", 201) }, "bad_request"},
		"a line break":         {func(r *Request) { r.Options[1] = "a\nb" }, "bad_request"},
		"a direction control":  {func(r *Request) { r.Options[1] = "a\u202eb" }, "bad_request"},
		"the same option":      {func(r *Request) { r.Options[2] = r.Options[0] }, "bad_request"},
		"too short":            {func(r *Request) { r.ClosesInMinutes = 4 }, "bad_request"},
		"too long":             {func(r *Request) { r.ClosesInMinutes = 7*24*60 + 1 }, "bad_request"},
		"no such choice":       {func(r *Request) { r.Choice = 4 }, "bad_request"},
		"a negative choice":    {func(r *Request) { r.Choice = -1 }, "bad_request"},
		"a long subject":       {func(r *Request) { r.Subject = strings.Repeat("x", 1025) }, "too_large"},
		"no key":               {func(r *Request) { r.Key = "" }, "bad_request"},
	} {
		t.Run(name, func(t *testing.T) {
			r := b.question("k")
			c.change(&r)
			refusedWith(t, b.s, "vote_open", r, c.code)
		})
	}
	if n := count(t, b.s, "SELECT COUNT(*) FROM Message"); n != 0 {
		t.Fatalf("refused votes left %d messages", n)
	}
}

func TestTheOpenerSeesWhichVoterHasNoSession(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	call(t, b.s, "end", b.bert)
	call(t, b.s, "vote_cast", ballot(b.anna, "k", id, 1))
	call(t, b.s, "end", b.anna)
	for _, one := range b.result(t, b.opener, id)["ballots"].([]map[string]any) {
		if away := one["unreachable"] == true; away != (one["voter"] == b.names[2]) {
			t.Fatalf("only the voter without a ballot and a session is unreachable, got %v", one)
		}
	}
}

// A handover moves the place in open votes with the mail, for a voter and for the opener.
func TestAHandoverMovesThePlaceInEveryVote(t *testing.T) {
	b := newBallotBox(t)
	fallback, stray := mcpFallback(t, b.s, 4242)
	question := b.question("q")
	question.To = append(question.To, stray)
	asked := b.ask(t, question)
	mine := sendTo(fallback, "mine", "Which one?", b.names[1])
	mine.Options, mine.Choice = []string{"yes", "no"}, 2
	opened := b.ask(t, mine)
	ended := sendTo(fallback, "ended", "Which one?", b.names[1])
	ended.Options = mine.Options
	done := b.ask(t, ended)
	call(t, b.s, "vote_cast", ballot(b.anna, "done", done, 1))

	hook, _ := hookSession(t, b.s, 4242)
	refusedWith(t, b.s, "vote_cast", ballot(hook, "early", asked, 1), "not_found")
	handOverTo(t, b.s, fallback, hook)
	expectFields(t, call(t, b.s, "vote_cast", ballot(hook, "k", asked, 1))["vote"].(map[string]any), map[string]any{"voters": 3, "voted": 1})
	expectFields(t, b.result(t, hook, opened), map[string]any{"voters": 2, "opener_choice": 2, "your_choice": 2})
	call(t, b.s, "vote_cast", ballot(b.anna, "k", opened, 1))
	mail := call(t, b.s, "inbox", hook)["deliveries"].([]map[string]any)
	if !slices.ContainsFunc(mail, func(d map[string]any) bool { return d["vote_id"] == opened && d["choice"] == 1 }) {
		t.Fatalf("the ballot did not reach the opener's new mailbox: %v", mail)
	}
	// The result of a vote that has ended is there for the new mailbox too.
	expectFields(t, b.result(t, hook, done), map[string]any{"closed": true, "counts": []int{1, 0}})
}

// A closed vote keeps its numbers, also when both mailboxes voted in it or the stray mailbox opened it with a choice.
func TestAHandoverChangesNoResult(t *testing.T) {
	b := newBallotBox(t)
	fallback, stray := mcpFallback(t, b.s, 4242)
	hook, own := hookSession(t, b.s, 4242)
	question := b.question("q")
	question.To = []string{stray, own}
	id := b.ask(t, question)
	call(t, b.s, "vote_cast", ballot(fallback, "k", id, 1))
	call(t, b.s, "vote_cast", ballot(hook, "k", id, 2))
	before := b.result(t, hook, id)

	closedByOpener := sendTo(fallback, "closed-opener", "Which one?", own)
	closedByOpener.Subject, closedByOpener.Options, closedByOpener.Choice = "Recommendation", []string{"red", "green", "blue"}, 3
	closedOpenerID := b.ask(t, closedByOpener)
	call(t, b.s, "vote_cast", ballot(hook, "k-closed", closedOpenerID, 2))
	beforeOpener := b.result(t, fallback, closedOpenerID)

	openByOpener := sendTo(fallback, "open-opener", "Which one?", own, b.names[1])
	openByOpener.Subject, openByOpener.Options, openByOpener.Choice = "Open recommendation", []string{"red", "green", "blue"}, 3
	openOpenerID := b.ask(t, openByOpener)
	call(t, b.s, "vote_cast", ballot(hook, "k-open", openOpenerID, 2))

	handOverTo(t, b.s, fallback, hook)
	if after := b.result(t, hook, id); !reflect.DeepEqual(after, before) {
		t.Fatalf("the handover changed %v to %v", before, after)
	}
	afterOpener := b.result(t, hook, closedOpenerID)
	expectFields(t, beforeOpener, map[string]any{"closed": true, "opener_choice": 3, "counts": []int{0, 1, 1}, "leading": []int{2, 3}})
	expectFields(t, afterOpener, map[string]any{"closed": true, "opener_choice": 3, "your_choice": 2, "counts": []int{0, 1, 1}, "leading": []int{2, 3}})

	// In an open vote that the stray mailbox opened with an immutable recommendation, handover keeps
	// that recommendation rather than replacing it with a duplicate voter row's ballot.
	expectFields(t, b.result(t, hook, openOpenerID), map[string]any{"closed": false, "voters": 2, "voted": 1, "opener_choice": 3, "your_choice": 3, "counts": []int{0, 0, 1}})
	expectFields(t, b.result(t, b.anna, openOpenerID), map[string]any{"closed": false, "voters": 2, "voted": 1, "opener_choice": 3})
	refusedWith(t, b.s, "vote_cast", ballot(hook, "k-open-change", openOpenerID, 1), "conflict")
}

// With both mailboxes as voters, one place is left, and a ballot is never lost to an empty place.
func TestAHandoverLeavesOnePlaceForTwoMailboxes(t *testing.T) {
	for name, c := range map[string]struct {
		stray, own int // the choices, 0 for none
		choice     any
		voted      int
	}{
		"neither has voted":        {0, 0, nil, 0},
		"only the stray has voted": {1, 0, 1, 1},
		"only the session's own":   {0, 2, 2, 1},
		"both have voted":          {1, 2, 2, 1},
	} {
		t.Run(name, func(t *testing.T) {
			b := newBallotBox(t)
			fallback, stray := mcpFallback(t, b.s, 4242)
			hook, own := hookSession(t, b.s, 4242)
			question := b.question("q")
			question.To = []string{stray, own, b.names[1]}
			id := b.ask(t, question)
			if c.stray != 0 {
				call(t, b.s, "vote_cast", ballot(fallback, "k", id, c.stray))
			}
			if c.own != 0 {
				call(t, b.s, "vote_cast", ballot(hook, "k", id, c.own))
			}
			handOverTo(t, b.s, fallback, hook)
			got := b.result(t, hook, id)
			expectFields(t, got, map[string]any{"voters": 2, "voted": c.voted, "your_choice": c.choice})
		})
	}
}

// A session that opened a vote from its first mailbox and was also asked has one ballot, and may still
// give it when none came with the question. The voters aren't told that later one.
func TestAnOpenerByHandoverMayStillVote(t *testing.T) {
	b := newBallotBox(t)
	fallback, _ := mcpFallback(t, b.s, 4242)
	hook, own := hookSession(t, b.s, 4242)
	question := sendTo(fallback, "q", "Which one?", own, b.names[1])
	question.Options = []string{"yes", "no"}
	id := b.ask(t, question)
	handOverTo(t, b.s, fallback, hook)
	call(t, b.s, "vote_cast", ballot(hook, "k", id, 1))
	expectNone(t, b.result(t, b.anna, id), "opener_choice", "counts")
	// It does not become a recommendation when its reply is deleted.
	execAll(t, b.s, "UPDATE VoteBallot SET reply_id=NULL")
	expectNone(t, b.result(t, b.anna, id), "opener_choice", "counts")
	refusedWith(t, b.s, "vote_cast", ballot(hook, "again", id, 2), "conflict")
}

func TestForgettingAnAgentTakesItsVotesAlong(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	call(t, b.s, "vote_cast", ballot(b.anna, "k", id, 1))
	call(t, b.s, "end", b.bert)
	out := call(t, b.s, "forget", Request{Agent: b.names[2]})
	if counts := out["counts"].(map[string]int); counts["VoteBallot"] != 1 || counts["Vote"] != 0 {
		t.Fatalf("forgetting a voter reports %v", counts)
	}
	// The vote waited only for the forgotten voter.
	expectFields(t, b.result(t, b.anna, id), map[string]any{"closed": true, "voters": 1, "leading": []int{1}})
	call(t, b.s, "end", b.opener)
	if counts := call(t, b.s, "forget", Request{Agent: b.names[0]})["counts"].(map[string]int); counts["VoteBallot"] != 1 || counts["Vote"] != 1 {
		t.Fatalf("forgetting the opener reports %v", counts)
	}
	if n := count(t, b.s, "SELECT (SELECT COUNT(*) FROM Vote)+(SELECT COUNT(*) FROM VoteBallot)"); n != 0 {
		t.Fatalf("%d rows are left", n)
	}
}

// An older hub forgets without knowing of votes. The cascades do it there, and leave the ballot when
// only the reply goes.
func TestAnOlderHubLeavesNoVoteBehind(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	reply := call(t, b.s, "vote_cast", ballot(b.anna, "k", id, 1))["message_id"].(string)
	execAll(t, b.s, "DELETE FROM Delivery", "DELETE FROM Message WHERE id='"+reply+"'")
	expectFields(t, b.result(t, b.anna, id), map[string]any{"your_choice": 1})
	execAll(t, b.s, "DELETE FROM Message WHERE id='"+id+"'")
	if n := count(t, b.s, "SELECT (SELECT COUNT(*) FROM Vote)+(SELECT COUNT(*) FROM VoteBallot)"); n != 0 {
		t.Fatalf("%d rows are left", n)
	}
}

// The sweep would delete a vote together with its opener or a voter that has nothing else left.
func TestTheSweepKeepsAgentsThatAVoteNames(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	execAll(t, b.s,
		"INSERT INTO Agent(id,repository_id,name,host,slot,worktree,client,retired_ms) SELECT v.id,repository_id,v.id,'host',9,'/gone','codex',1 FROM Agent,(SELECT 'opener' AS id UNION ALL SELECT 'voter' UNION ALL SELECT 'nobody') v WHERE Agent.name='"+b.names[0]+"'",
		"UPDATE Vote SET opener_id='opener' WHERE message_id='"+id+"'",
		"INSERT INTO VoteBallot(vote_id,agent_id,choice) VALUES('"+id+"','voter',1)")
	if _, err := b.s.Sweep(context.Background()); err != nil {
		t.Fatal(err)
	}
	if n := count(t, b.s, "SELECT COUNT(*) FROM Agent WHERE id IN ('opener','voter')"); n != 2 {
		t.Fatalf("%d of the 2 named agents are left", n)
	}
	if n := count(t, b.s, "SELECT COUNT(*) FROM Agent WHERE id='nobody'"); n != 0 {
		t.Fatal("the sweep kept an agent that nothing names")
	}
}

// The upgrade adds votes to a database that has mail.
func TestTheUpgradeAddsVotes(t *testing.T) {
	b := newBallotBox(t)
	call(t, b.s, "messages", sendTo(b.opener, "m", "b", b.names[1]))
	call(t, b.s, "end", b.opener)
	call(t, b.s, "end", b.anna)
	execAll(t, b.s, removeVoteSchema, "PRAGMA user_version=47")
	b.s = restart(t, b.s, b.file, b.clock)
	b.opener, _ = session(t, b.s, 1)
	b.anna, _ = session(t, b.s, 2)
	id := b.ask(t, b.question("q"))
	expectFields(t, call(t, b.s, "vote_cast", ballot(b.anna, "k", id, 1))["vote"].(map[string]any), map[string]any{"voted": 1})
}

// A computer that a person added asks and votes by the rules of mail (ADR 051): it must be able to
// write where its question or ballot goes.
func TestAMembersComputerVotesWithinItsRepositories(t *testing.T) {
	h := newMemberHub(t)
	home, office := h.open(t, "alpha"), h.office["alpha"]
	name := func(r Request) string {
		var out string
		if err := h.s.db.QueryRow("SELECT a.name FROM Agent a JOIN Execution x ON x.agent_id=a.id WHERE x.id=?", r.ExecutionID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	ask := func(from Request, key string, to ...Request) Request {
		r := sendTo(from, key, "Which one?")
		r.Options = []string{"yes", "no"}
		for _, voter := range to {
			r.To = append(r.To, name(voter))
		}
		return r
	}
	refused := func(op string, r Request, code string) {
		t.Helper()
		_, err := h.s.CallAuthorized(t.Context(), h.home, op, r)
		machineTestError(t, err, code, "")
	}

	own := machineTestCall(t, h.s, h.home, "vote_open", ask(home, "own", office))["vote_id"].(string)
	call(t, h.s, "vote_cast", ballot(office, "k", own, 1))
	expectFields(t, onlyVote(t, machineTestCall(t, h.s, h.home, "votes", ballot(home, "", own, 0))), map[string]any{"closed": true, "leading": []int{1}})
	// It reads beta and may not write there, and it doesn't know of gamma.
	refused("vote_open", ask(home, "beta", h.office["beta"]), "not_found")
	refused("vote_open", ask(home, "gamma", h.office["gamma"]), "not_found")
	fromBeta := call(t, h.s, "vote_open", ask(h.office["beta"], "from beta", home))["vote_id"].(string)
	seenFromBeta := onlyVote(t, machineTestCall(t, h.s, h.home, "votes", ballot(home, "", fromBeta, 0)))
	expectFields(t, seenFromBeta, map[string]any{"opener": name(h.office["beta"]), "missing": 1})
	expectNone(t, seenFromBeta, "partial")
	refused("vote_cast", ballot(home, "k", fromBeta, 1), "not_found")
	fromGamma := call(t, h.s, "vote_open", ask(h.office["gamma"], "from gamma", home))["vote_id"].(string)
	refused("votes", ballot(home, "", fromGamma, 0), "not_found")
	if list := machineTestCall(t, h.s, h.home, "votes", home)["votes"].([]map[string]any); len(list) != 2 || list[0]["vote_id"] != fromBeta || list[1]["vote_id"] != own {
		t.Fatalf("the member's computer lists %v", list)
	}

	// A voter in gamma stays unnamed, and the numbers say that they leave somebody out.
	mixed := call(t, h.s, "vote_open", ask(office, "mixed", home, h.office["gamma"]))["vote_id"].(string)
	call(t, h.s, "vote_cast", ballot(h.office["gamma"], "k", mixed, 2))
	got := machineTestCall(t, h.s, h.home, "vote_cast", ballot(home, "k", mixed, 1))["vote"].(map[string]any)
	expectFields(t, got, map[string]any{"closed": true, "partial": true, "voters": 1, "counts": []int{1, 0}})
	expectNone(t, got, "leading")
}

// Questions and ballots to another repository use up the limit that mail has.
func TestVotesCountAgainstTheCrossRepositoryLimit(t *testing.T) {
	s, a, _, b, bo := crossRepo(t)
	question := sendTo(a, "q", "Which one?", agentName(bo))
	question.Options = []string{"yes", "no"}
	id := call(t, s, "vote_open", question)["vote_id"].(string)
	if !s.allowCross("", crossLimit-1, s.clock.Now()) {
		t.Fatal("the question used more than its one recipient")
	}
	question.Key = "next"
	refusedWith(t, s, "vote_open", question, "rate_limited")
	refusedWith(t, s, "vote_cast", ballot(b, "k", id, 1), "rate_limited")
}

func TestVotesAreListedOpenOnesFirst(t *testing.T) {
	b := newBallotBox(t)
	names := map[string]string{}
	for i, key := range []string{"old closed", "old open", "new closed", "new open"} {
		b.clock.advance(time.Second)
		question := b.question(key)
		question.To = question.To[:1]
		id := b.ask(t, question)
		names[id] = key
		if i%2 == 0 {
			call(t, b.s, "vote_cast", ballot(b.anna, key, id, 1))
		}
	}
	list := func(reader Request, limit int) []string {
		got := []string{}
		reader.Limit = limit
		for {
			page := call(t, b.s, "votes", reader)
			for _, one := range page["votes"].([]map[string]any) {
				got = append(got, names[one["vote_id"].(string)])
			}
			if reader.Before = page["next"].(string); reader.Before == "" {
				return got
			}
		}
	}
	want := []string{"new open", "old open", "new closed", "old closed"}
	for _, reader := range []Request{b.opener, b.anna} {
		for _, limit := range []int{0, 1, 2, 3} {
			if got := list(reader, limit); !slices.Equal(got, want) {
				t.Fatalf("pages of %d list %q, want %q", limit, got, want)
			}
		}
	}
	if got := list(b.bert, 0); len(got) != 0 {
		t.Fatalf("an agent without a part in them sees %q", got)
	}
	page := b.anna
	page.Limit = 1
	first := call(t, b.s, "votes", page)
	expectFields(t, first["votes"].([]map[string]any)[0], map[string]any{"subject": "Colour", "opener": b.names[0], "asked_at": b.clock.Now().UTC().Format(time.RFC3339Nano)})
	for reader, before := range map[*Request]string{&b.anna: "x", &b.bert: first["next"].(string)} {
		other := *reader
		other.Before = before
		refusedWith(t, b.s, "votes", other, "bad_request")
	}
}

// tickingClock moves on at every reading, as time does while the hub writes an answer.
type tickingClock struct{ *fakeClock }

func (c tickingClock) Now() time.Time {
	c.advance(time.Millisecond)
	return c.wall
}

func TestAPageOfVotesIsOfOneMoment(t *testing.T) {
	b := newBallotBox(t)
	b.ask(t, b.question("k"))
	closes := b.clock.Now().Add(usualVoteMinutes * time.Minute)
	b.clock.advance(usualVoteMinutes*time.Minute - time.Second)
	operator := readConsolePrincipal(t, b.s, createTestConsoleAccount(t, b.s, "operator", "operator"))
	b.s.clock = tickingClock{b.clock}
	// One of these reads passes the deadline between choosing the vote and showing it.
	for ms := range 30 {
		for state, closed := range map[string]bool{"open": false, "closed": true} {
			b.clock.wall = closes.Add(-time.Duration(ms) * time.Millisecond)
			for _, one := range accountRead(t, b.s, operator, "ui_votes", Request{VoteState: state})["votes"].([]map[string]any) {
				if one["closed"] != closed {
					t.Fatalf("%d ms before the deadline, state=%s lists a vote with closed=%v", ms, state, one["closed"])
				}
			}
		}
	}
}

// Mail shows the options with the question and the choice with the ballot that counts.
func TestMailShowsWhatBelongsToAVote(t *testing.T) {
	b := newBallotBox(t)
	id := b.ask(t, b.question("q"))
	closes := b.clock.Now().Add(24 * time.Hour).UTC().Format(time.RFC3339Nano)
	question := map[string]any{"vote_id": id, "options": json.RawMessage(`["red","green","blue"]`), "closes_at": closes}
	mail := call(t, b.s, "inbox", b.anna)["deliveries"].([]map[string]any)
	expectFields(t, mail[0], question)
	read := b.anna
	read.Key = mail[0]["id"].(string)
	expectFields(t, call(t, b.s, "read_body", read), question)
	read.Key = id
	expectFields(t, call(t, b.s, "read_message_body", read), question)
	for i := range 2 {
		call(t, b.s, "vote_cast", ballot(b.anna, strconv.Itoa(i), id, i+1))
	}
	replaced, counts := map[string]any{}, map[string]any{}
	for _, m := range call(t, b.s, "inbox", b.opener)["deliveries"].([]map[string]any) {
		if m["subject"] == "Vote 1: red" {
			replaced = m
		} else {
			counts = m
		}
	}
	expectNone(t, replaced, "vote_id", "choice", "options")
	expectFields(t, counts, map[string]any{"vote_id": id, "choice": 2})
	expectNone(t, counts, "options", "closes_at")
	thread := b.bert
	thread.Key = id
	if seen := call(t, b.s, "thread", thread)["messages"].([]map[string]any); len(seen) != 1 {
		t.Fatalf("a voter reads the other's ballot in the thread: %v", seen)
	} else {
		expectFields(t, seen[0], question)
	}
}

// A person sees the votes whose question they may read, and in them only voters whose repository they
// may read.
func TestAPersonSeesVotesWithinTheirRepositories(t *testing.T) {
	s, a, ao, b, bo := crossRepo(t)
	c, co := thirdReadRepository(t, s, "third")
	repoA, repoB := ao["repository_id"].(string), bo["repository_id"].(string)
	ask := func(from Request, key string, to ...map[string]any) string {
		question := sendTo(from, key, "Which one?")
		question.Subject, question.Options, question.ClosesInMinutes = key, []string{"yes", "no"}, 30
		for _, voter := range to {
			question.To = append(question.To, agentName(voter))
		}
		return call(t, s, "vote_open", question)["vote_id"].(string)
	}
	mixed, hidden, inbound := ask(a, "mixed", bo, co), ask(a, "hidden", co), ask(c, "inbound", bo)
	call(t, s, "vote_cast", ballot(b, "k", mixed, 1))
	call(t, s, "vote_cast", ballot(c, "k", mixed, 2))

	operator := readConsolePrincipal(t, s, createTestConsoleAccount(t, s, "operator", "operator"))
	member := createTestConsoleAccount(t, s, "member", "member")
	giveReadGrant(t, s, member, repoB, "ro")
	reader := readConsolePrincipal(t, s, member)
	list := func(p Principal, r Request) []string {
		t.Helper()
		var ids []string
		for {
			page := accountRead(t, s, p, "ui_votes", r)
			for _, one := range page["votes"].([]map[string]any) {
				ids = append(ids, one["vote_id"].(string))
			}
			if r.Before = page["next"].(string); r.Before == "" {
				return ids
			}
		}
	}
	same := func(got []string, want ...string) {
		t.Helper()
		slices.Sort(got)
		slices.Sort(want)
		if !slices.Equal(got, want) {
			t.Fatalf("got %q, want %q", got, want)
		}
	}
	same(list(operator, Request{Limit: 1}), mixed, hidden, inbound)
	same(list(operator, Request{RepositoryID: repoB}), mixed, inbound)
	same(list(operator, Request{VoteState: "open", Limit: 1}), hidden, inbound)
	same(list(operator, Request{VoteState: "closed"}), mixed)
	same(list(reader, Request{}), mixed, inbound)
	open := func(p Principal, want int) {
		t.Helper()
		for _, compact := range []bool{false, true} {
			if got := accountRead(t, s, p, "ui_overview", Request{Compact: compact})["open_votes"]; got != want || len(list(p, Request{VoteState: "open"})) != want {
				t.Fatalf("the overview counts %v open votes, want %d as in the list", got, want)
			}
		}
	}
	open(operator, 2)
	open(reader, 1)

	one := func(p Principal, id string) map[string]any {
		t.Helper()
		return onlyVote(t, accountRead(t, s, p, "ui_votes", Request{VoteID: id}))
	}
	whole := one(operator, mixed)
	expectFields(t, whole, map[string]any{"repository_id": repoA, "subject": "mixed", "opener": agentName(ao), "closed": true, "voters": 2, "counts": []int{1, 1}, "leading": []int{1, 2}})
	expectNone(t, whole, "partial", "your_choice")
	if len(whole["ballots"].([]map[string]any)) != 2 {
		t.Fatalf("the operator sees %v", whole["ballots"])
	}
	part := one(reader, mixed)
	expectFields(t, part, map[string]any{"opener": agentName(ao), "partial": true, "closed": true, "voters": 1, "counts": []int{1, 0},
		"ballots": []map[string]any{{"voter": agentName(bo), "repository_id": repoB, "choice": 1}}})
	expectNone(t, part, "leading", "repository_id")
	// A person sees each choice also in an open vote, and an opener that still sent the question stays named.
	inboundSeen := one(reader, inbound)
	expectFields(t, inboundSeen, map[string]any{"opener": agentName(co), "closed": false, "missing": 1, "counts": []int{0, 0}})
	expectNone(t, inboundSeen, "partial")

	// The thread shows the same vote, and other threads none.
	if inThread := accountRead(t, s, reader, "ui_thread", Request{Key: mixed})["vote"]; !reflect.DeepEqual(inThread, part) {
		t.Fatalf("the thread shows %v, want %v", inThread, part)
	}
	mail := call(t, s, "messages", sendTo(b, "mail", "no vote", agentName(ao)))["thread_id"].(string)
	expectNone(t, accountRead(t, s, reader, "ui_thread", Request{Key: mail}), "vote")

	for r, code := range map[*Request]string{
		{VoteID: hidden}:         "not_found",
		{VoteState: "undecided"}: "bad_request",
		{Before: "x"}:            "bad_request",
		{Before: accountRead(t, s, operator, "ui_votes", Request{Limit: 1})["next"].(string)}: "bad_request",
	} {
		_, err := s.CallConsole(t.Context(), reader, "ui_votes", *r)
		consoleError(t, err, code)
	}

	s.clock.(*fakeClock).advance(30 * time.Minute) // the deadline
	open(operator, 0)
	open(reader, 0)
}

// When a handover moves a vote's opener to a repository that a reader cannot read, the vote omits
// the opener's name without marking a complete voter count partial, across agents, the console and
// a connector.
func TestAnUnreadableOpenerAfterHandoverStaysHiddenAcrossReaders(t *testing.T) {
	h := newMemberHub(t)
	home := h.open(t, "alpha")
	agentOf := func(r Request) string {
		var out string
		if err := h.s.db.QueryRow("SELECT a.name FROM Agent a JOIN Execution x ON x.agent_id=a.id WHERE x.id=?", r.ExecutionID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	gammaName := ""
	homeName := agentOf(home)

	// An MCP fallback on the office host starts in alpha before the client's hook registers in gamma
	// on the same process, opens two votes in alpha, and then hands over to the hook session in gamma.
	fbReq := projectCheckout("office", "alpha")
	fbReq.ClientPID, fbReq.Source, fbReq.SessionID = 777, "mcp", "mcp-777-1"
	fbReq.Worktree, fbReq.WorktreeID = "/src/alpha-mcp", "1:alpha-mcp"
	fbReq.SingleSession, fbReq.SuccessionProof = true, true
	fallback := sessionIn(call(t, h.s, "sessions", fbReq))

	gammaReq := projectCheckout("office", "gamma")
	gammaReq.ClientPID, gammaReq.SessionID = 777, "gamma-777"
	gammaReq.Worktree, gammaReq.WorktreeID = "/src/gamma-777", "1:gamma-777"
	gammaHook := sessionIn(call(t, h.s, "sessions", gammaReq))
	gammaName = agentOf(gammaHook)

	askAlpha := func(key string, choice int) string {
		q := sendTo(fallback, key, "Which one?", homeName)
		q.Subject, q.Options, q.Choice, q.ClosesInMinutes = key, []string{"yes", "no"}, choice, 5
		return call(t, h.s, "vote_open", q)["vote_id"].(string)
	}
	withoutChoice := askAlpha("without-choice", 0)
	withChoice := askAlpha("with-choice", 2)
	call(t, h.s, "vote_cast", ballot(home, "v-before", withoutChoice, 1))
	handOverTo(t, h.s, fallback, gammaHook)
	h.clock.advance(6 * time.Minute)

	// An unrestricted credential still sees the handed-over opener in gamma.
	expectFields(t, onlyVote(t, call(t, h.s, "votes", ballot(gammaHook, "", withoutChoice, 0))),
		map[string]any{"opener": gammaName, "closed": true, "voters": 1, "counts": []int{1, 0}, "leading": []int{1}})

	consoleReader := issueTestSession(t, h.s, h.member, 1)
	client, secret, err := h.s.AddConnectorClient(t.Context(), "Claude", []string{connectorTestRedirect}, "")
	if err != nil {
		t.Fatal(err)
	}
	_, challenge := pkcePair(1)
	authReq, err := h.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, ConnectorAuthorization{
		ClientID: client.ID, RedirectURI: connectorTestRedirect, CodeChallenge: challenge,
		CodeChallengeMethod: "S256", State: "s1", Scope: ConnectorScopeRead, Resource: connectorTestResource,
	})
	if err != nil {
		t.Fatal(err)
	}
	approved, err := h.s.ApproveConnectorRequest(t.Context(), connectorTestResource, consoleReader, authReq)
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(1)
	tokens, err := h.s.ExchangeConnectorCode(t.Context(), connectorTestResource,
		ConnectorClientAuth{ID: client.ID, Secret: secret, Method: ConnectorSecretBasic},
		ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource})
	if err != nil {
		t.Fatal(err)
	}
	connectorReader := ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource)

	checkCompleteWithoutOpener := func(label string, got map[string]any) {
		t.Helper()
		expectFields(t, got, map[string]any{"closed": true, "voters": 1, "voted": 1, "counts": []int{1, 0}, "leading": []int{1}})
		expectNone(t, got, "opener", "opener_choice", "partial")
		raw, _ := json.Marshal(got)
		if strings.Contains(string(raw), gammaName) {
			t.Fatalf("%s leaked %q in %s", label, gammaName, raw)
		}
	}
	checkPartialWithHiddenOpenerBallot := func(label string, got map[string]any) {
		t.Helper()
		expectFields(t, got, map[string]any{"closed": true, "partial": true, "voters": 1, "voted": 0, "counts": []int{0, 0}})
		expectNone(t, got, "opener", "opener_choice", "leading")
		raw, _ := json.Marshal(got)
		if strings.Contains(string(raw), gammaName) {
			t.Fatalf("%s leaked %q in %s", label, gammaName, raw)
		}
	}

	// 1. Agent reader via member's host token.
	for _, id := range []string{withoutChoice, withChoice} {
		got := onlyVote(t, machineTestCall(t, h.s, h.home, "votes", ballot(home, "", id, 0)))
		if id == withoutChoice {
			checkCompleteWithoutOpener("agent "+id, got)
		} else {
			checkPartialWithHiddenOpenerBallot("agent "+id, got)
		}
	}

	// 2. Console reader and 3. Remote connector reader (both ui_votes and ui_thread).
	readOp := func(kind string, op string, r Request) map[string]any {
		t.Helper()
		if kind == "console" {
			return accountRead(t, h.s, consoleReader, op, r)
		}
		out, err := h.s.CallAuthorized(t.Context(), connectorReader, op, r)
		if err != nil {
			t.Fatalf("connector %s: %v", op, err)
		}
		return out
	}
	for _, kind := range []string{"console", "connector"} {
		for _, id := range []string{withoutChoice, withChoice} {
			got := onlyVote(t, readOp(kind, "ui_votes", Request{VoteID: id}))
			if id == withoutChoice {
				checkCompleteWithoutOpener(kind+" votes "+id, got)
			} else {
				checkPartialWithHiddenOpenerBallot(kind+" votes "+id, got)
			}
			threadOut := readOp(kind, "ui_thread", Request{Key: id})
			if !reflect.DeepEqual(threadOut["vote"], got) {
				t.Fatalf("%s thread vote %v != %v", kind, threadOut["vote"], got)
			}
			rawThread, _ := json.Marshal(threadOut)
			if strings.Contains(string(rawThread), gammaName) {
				t.Fatalf("%s ui_thread leaked %q in %s", kind, gammaName, rawThread)
			}
		}
	}
}

// Retrying open_vote or vote rechecks current repository access before replaying a saved result.
func TestVoteRetriesRecheckRepositoryAccess(t *testing.T) {
	h := newMemberHub(t)
	home := h.open(t, "alpha")
	agentOf := func(r Request) string {
		var out string
		if err := h.s.db.QueryRow("SELECT a.name FROM Agent a JOIN Execution x ON x.agent_id=a.id WHERE x.id=?", r.ExecutionID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	refused := func(op string, r Request, code string) {
		t.Helper()
		_, err := h.s.CallAuthorized(t.Context(), h.home, op, r)
		machineTestError(t, err, code, "")
	}
	revoke := func(project string) {
		t.Helper()
		if _, err := h.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", h.member.ID, h.repos[project]); err != nil {
			t.Fatal(err)
		}
	}

	// Grant rw on gamma, open a vote from alpha to gamma, and verify retry succeeds while rw holds.
	grantNamed(t, h.s, h.member, h.repos["gamma"], "rw")
	openReq := sendTo(home, "open-gamma", "Which one?", agentOf(h.office["gamma"]))
	openReq.Subject, openReq.Options = "To gamma", []string{"yes", "no"}
	openedID := machineTestCall(t, h.s, h.home, "vote_open", openReq)["vote_id"].(string)
	if retryID := machineTestCall(t, h.s, h.home, "vote_open", openReq)["vote_id"].(string); retryID != openedID {
		t.Fatalf("retry while rw returned %s, want %s", retryID, openedID)
	}

	// Downgrading gamma to ro or revoking it refuses the open_vote retry.
	grantNamed(t, h.s, h.member, h.repos["gamma"], "ro")
	refused("vote_open", openReq, "not_found")
	revoke("gamma")
	refused("vote_open", openReq, "not_found")

	// Re-grant rw on gamma, open a vote in gamma asking home, cast both a new ballot and a repeated ballot.
	grantNamed(t, h.s, h.member, h.repos["gamma"], "rw")
	askFromGamma := sendTo(h.office["gamma"], "from-gamma", "Which one?", agentOf(home), agentOf(h.office["beta"]))
	askFromGamma.Subject, askFromGamma.Options = "From gamma", []string{"yes", "no"}
	gammaVote := call(t, h.s, "vote_open", askFromGamma)["vote_id"].(string)

	castNew := ballot(home, "cast-new", gammaVote, 1)
	castNew.Body = "initial"
	firstNew := machineTestCall(t, h.s, h.home, "vote_cast", castNew)
	if retryNew := machineTestCall(t, h.s, h.home, "vote_cast", castNew); retryNew["message_id"] != firstNew["message_id"] {
		t.Fatalf("new ballot retry while rw returned %v, want %v", retryNew, firstNew)
	}

	castRepeat := ballot(home, "cast-repeat", gammaVote, 1)
	castRepeat.Body = "initial"
	firstRepeat := machineTestCall(t, h.s, h.home, "vote_cast", castRepeat)
	if retryRepeat := machineTestCall(t, h.s, h.home, "vote_cast", castRepeat); retryRepeat["message_id"] != firstRepeat["message_id"] {
		t.Fatalf("repeated ballot retry while rw returned %v, want %v", retryRepeat, firstRepeat)
	}

	// Downgrading gamma to ro refuses the new-ballot retry (which delivered to gamma).
	grantNamed(t, h.s, h.member, h.repos["gamma"], "ro")
	refused("vote_cast", castNew, "not_found")

	// Revoking gamma completely refuses both the new-ballot retry and the repeated-ballot retry.
	revoke("gamma")
	refused("vote_cast", castNew, "not_found")
	refused("vote_cast", castRepeat, "not_found")

	// On an alpha vote with a voter in beta, revoking beta before retrying vote_cast hides beta's count.
	askMixed := sendTo(h.office["alpha"], "mixed-alpha", "Which one?", agentOf(home), agentOf(h.office["beta"]))
	askMixed.Subject, askMixed.Options = "Mixed alpha", []string{"yes", "no"}
	mixedID := call(t, h.s, "vote_open", askMixed)["vote_id"].(string)
	call(t, h.s, "vote_cast", ballot(h.office["beta"], "beta-k", mixedID, 2))
	castMixed := ballot(home, "cast-mixed", mixedID, 1)
	beforeRevoke := machineTestCall(t, h.s, h.home, "vote_cast", castMixed)["vote"].(map[string]any)
	expectFields(t, beforeRevoke, map[string]any{"closed": true, "voters": 2, "counts": []int{1, 1}, "leading": []int{1, 2}})
	expectNone(t, beforeRevoke, "partial")

	revoke("beta")
	afterRevoke := machineTestCall(t, h.s, h.home, "vote_cast", castMixed)["vote"].(map[string]any)
	expectFields(t, afterRevoke, map[string]any{"closed": true, "partial": true, "voters": 1, "counts": []int{1, 0}})
	expectNone(t, afterRevoke, "leading")
}

// Retrying send rechecks current write access on recipient repositories and read visibility on any
// reply_to message before replaying a saved result (#864, point 52).
func TestSendRetriesRecheckRepositoryAccess(t *testing.T) {
	h := newMemberHub(t)
	home := h.open(t, "alpha")
	agentOf := func(r Request) string {
		var out string
		if err := h.s.db.QueryRow("SELECT a.name FROM Agent a JOIN Execution x ON x.agent_id=a.id WHERE x.id=?", r.ExecutionID).Scan(&out); err != nil {
			t.Fatal(err)
		}
		return out
	}
	refused := func(r Request) {
		t.Helper()
		_, err := h.s.CallAuthorized(t.Context(), h.home, "messages", r)
		machineTestError(t, err, "not_found", "")
	}
	revoke := func(project string) {
		t.Helper()
		if _, err := h.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", h.member.ID, h.repos[project]); err != nil {
			t.Fatal(err)
		}
	}

	// 1. Direct send to gamma: retry succeeds while rw holds, fails on downgrade to ro or revocation.
	grantNamed(t, h.s, h.member, h.repos["gamma"], "rw")
	toGamma := sendTo(home, "mail-gamma", "hello gamma", agentOf(h.office["gamma"]))
	sentID := machineTestCall(t, h.s, h.home, "messages", toGamma)["message_id"].(string)
	if retryID := machineTestCall(t, h.s, h.home, "messages", toGamma)["message_id"].(string); retryID != sentID {
		t.Fatalf("send retry while rw returned %s, want %s", retryID, sentID)
	}
	grantNamed(t, h.s, h.member, h.repos["gamma"], "ro")
	refused(toGamma)
	revoke("gamma")
	refused(toGamma)

	// 2. Reply to a message from gamma addressed to alpha (which stays rw): retry succeeds while
	// gamma is ro, and fails once gamma access is revoked.
	fromGamma := call(t, h.s, "messages", sendTo(h.office["gamma"], "origin-gamma", "question", agentOf(home)))["message_id"].(string)
	grantNamed(t, h.s, h.member, h.repos["gamma"], "ro")
	replyToAlpha := sendTo(home, "reply-via-gamma", "forwarding thread", agentOf(h.office["alpha"]))
	replyToAlpha.ReplyTo = fromGamma
	replyID := machineTestCall(t, h.s, h.home, "messages", replyToAlpha)["message_id"].(string)
	if retryReply := machineTestCall(t, h.s, h.home, "messages", replyToAlpha)["message_id"].(string); retryReply != replyID {
		t.Fatalf("reply retry while ro on reply_to returned %s, want %s", retryReply, replyID)
	}
	revoke("gamma")
	refused(replyToAlpha)
}

// Read-only vote views (ui_votes and ui_thread) evaluate voter liveness against stored lease
// deadlines so an expired voter session is reported unreachable even on an idle hub (#864, point 50).
func TestReadOnlyVoteViewsReportExpiredVotersUnreachable(t *testing.T) {
	s, clock, _ := testStore(t)
	operator := readConsolePrincipal(t, s, createTestConsoleAccount(t, s, "operator", "operator"))
	opener, _ := session(t, s, 1)
	voter, voterOut := session(t, s, 2)
	voterName := agentName(voterOut)
	voterLease := time.Duration(voterOut["lease_ms"].(int64)) * time.Millisecond

	ask := sendTo(opener, "idle-lease", "Still there?", voterName)
	ask.Subject, ask.Options = "Idle lease check", []string{"yes", "no"}
	voteID := call(t, s, "vote_open", ask)["vote_id"].(string)

	ballotOf := func(v map[string]any) map[string]any {
		t.Helper()
		for _, b := range v["ballots"].([]map[string]any) {
			if b["voter"] == voterName {
				return b
			}
		}
		t.Fatalf("voter %s missing from %v", voterName, v["ballots"])
		return nil
	}

	// While the voter's lease is fresh, read-only views report it reachable (no unreachable flag).
	before := ballotOf(onlyVote(t, accountRead(t, s, operator, "ui_votes", Request{VoteID: voteID})))
	expectNone(t, before, "unreachable")

	// Advance past the voter's lease without running any write transaction (Execution.state stays 'active').
	clock.advance(voterLease + time.Second)
	var state string
	if err := s.db.QueryRow("SELECT state FROM Execution WHERE id=?", voter.ExecutionID).Scan(&state); err != nil || state != "active" {
		t.Fatalf("Execution state=%q err=%v, want un-swept active row", state, err)
	}
	afterVotes := ballotOf(onlyVote(t, accountRead(t, s, operator, "ui_votes", Request{VoteID: voteID})))
	expectFields(t, afterVotes, map[string]any{"unreachable": true})
	afterThread := ballotOf(accountRead(t, s, operator, "ui_thread", Request{Key: voteID})["vote"].(map[string]any))
	expectFields(t, afterThread, map[string]any{"unreachable": true})
}

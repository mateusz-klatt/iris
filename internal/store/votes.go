package store

import (
	"database/sql"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"slices"
	"strings"
	"time"
	"unicode"
)

// The limits of a vote (ADR 052).
const (
	maxVoters        = 20
	minVoteOptions   = 2
	maxVoteOptions   = 6
	maxVoteOption    = 200
	minVoteMinutes   = 5
	maxVoteMinutes   = 7 * 24 * 60
	usualVoteMinutes = 24 * 60
)

// openVote sends a question with a short list of options. Every agent that gets it has one ballot, and
// so has the opener if it gives its own choice here. Iris counts the ballots and decides nothing.
func (t *transaction) openVote(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if r.ClosesInMinutes == 0 {
		r.ClosesInMinutes = usualVoteMinutes
	}
	if err = validVote(r); err != nil {
		return nil, err
	}
	first, err := t.asFirstSent(e, r)
	if err != nil {
		return nil, err
	}
	out, found, err := t.cached(e, r.Key, "vote_open", first)
	if err != nil {
		return nil, err
	}
	if found {
		return out, t.replayDeliveries(out, "unknown vote")
	}
	voters, err := t.recipients(e, r.To)
	if err != nil {
		return nil, err
	}
	if slices.ContainsFunc(voters, func(a recipient) bool { return a.id == e.AgentID }) {
		return nil, fail("bad_request", "you open this vote: give your own choice with it instead of naming yourself as a voter")
	}
	if err = t.limitCross(e, voters); err != nil {
		return nil, err
	}
	if out, err = t.deliver(e, r, "", "", voters); err != nil {
		return nil, err
	}
	now := t.s.clock.Now()
	closes := now.Add(time.Duration(r.ClosesInMinutes) * time.Minute).UnixMilli()
	options, _ := json.Marshal(r.Options) // strings always encode
	if _, err = t.exec("INSERT INTO Vote(message_id,opener_id,options,closes_ms) VALUES(?,?,?,?)", out["message_id"], e.AgentID, string(options), closes); err != nil {
		return nil, err
	}
	for _, a := range voters {
		if _, err = t.exec("INSERT INTO VoteBallot(vote_id,agent_id) VALUES(?,?)", out["message_id"], a.id); err != nil {
			return nil, err
		}
	}
	if r.Choice != 0 {
		if _, err = t.exec("INSERT INTO VoteBallot(vote_id,agent_id,choice) VALUES(?,?,?)", out["message_id"], e.AgentID, r.Choice); err != nil {
			return nil, err
		}
	}
	out["vote_id"], out["closes_at"] = out["message_id"], time.UnixMilli(closes).UTC().Format(time.RFC3339Nano)
	return out, t.remember(e, r.Key, "vote_open", r, out)
}

func validVote(r Request) error {
	if err := mailFits(r); err != nil {
		return err
	}
	if len(r.To) == 0 || len(r.To) > maxVoters {
		return fail("bad_request", fmt.Sprintf("name 1 to %d agents as voters", maxVoters))
	}
	for _, address := range r.To {
		if address == "human" || strings.HasPrefix(address, "human:") || strings.HasPrefix(address, "repo:") {
			return fail("bad_request", "only agents vote: name each one, not a person or a repository")
		}
	}
	if len(r.Options) < minVoteOptions || len(r.Options) > maxVoteOptions {
		return fail("bad_request", fmt.Sprintf("give %d to %d options", minVoteOptions, maxVoteOptions))
	}
	directs := func(c rune) bool { return unicode.Is(unicode.Bidi_Control, c) }
	for i, option := range r.Options {
		if strings.TrimSpace(option) == "" || !connectorText(option, maxVoteOption) || strings.IndexFunc(option, directs) >= 0 {
			return fail("bad_request", fmt.Sprintf("option %d must be 1 to %d bytes of text without control or direction characters", i+1, maxVoteOption))
		}
		if slices.Contains(r.Options[:i], option) {
			return fail("bad_request", fmt.Sprintf("option %d repeats an earlier one", i+1))
		}
	}
	if r.ClosesInMinutes < minVoteMinutes || r.ClosesInMinutes > maxVoteMinutes {
		return fail("bad_request", fmt.Sprintf("closes_in_minutes must be %d to %d", minVoteMinutes, maxVoteMinutes))
	}
	if r.Choice < 0 || r.Choice > len(r.Options) {
		return noSuchOption(len(r.Options))
	}
	return nil
}

func noSuchOption(options int) error {
	return fail("bad_request", fmt.Sprintf("choice must be the number of an option, 1 to %d", options))
}

// vote is one agent's place in a vote.
type vote struct {
	id, thread, opener string
	// openerName and subject are for showing the vote.
	openerName, subject string
	options             []string
	asked, closes       int64
	// voter is whether this agent has a ballot, and own is its choice, or 0 before it votes.
	voter bool
	own   int
	// missing is how many voters have not voted.
	missing int
}

// closed is whether v takes no more ballots at now. A vote whose last missing voter was forgotten or
// handed over is closed too, so nothing has to run when that happens or at the deadline.
func (v vote) closed(now time.Time) bool { return v.missing == 0 || now.UnixMilli() >= v.closes }

// replayDeliveries refuses a saved mail or vote answer that delivered to a repository where a member's
// token may no longer write (ADR 051).
func (t *transaction) replayDeliveries(out map[string]any, gone string) error {
	deliveries, _ := out["deliveries"].([]any)
	for _, raw := range deliveries {
		d, _ := raw.(map[string]any)
		if repo, _ := d["repository_id"].(string); t.scope != nil && !t.scope[repo] {
			return fail("not_found", gone)
		}
	}
	return nil
}

// voteOf finds a vote in which the agent takes part, as opener or voter. To anyone else it does not
// exist, and neither does one whose question a member's token may not see (ADR 051).
func (t *transaction) voteOf(agent, id string) (vote, error) {
	visible, args := t.scope.sql("m.repository_id", false)
	opener, openerArgs := t.scope.sql("a.repository_id", false)
	return t.loadVote(agent, id, opener, openerArgs, "(b.agent_id IS NOT NULL OR v.opener_id=?) AND "+visible, append([]any{agent}, args...))
}

// loadVote reads the vote id if it meets the condition, with the place that agent has in it. The
// opener's name is read when openerVisible lets the reader see that agent's repository, or when the
// opener is still the agent that sent the question.
func (t *transaction) loadVote(agent, id, openerVisible string, openerArgs []any, condition string, args []any) (vote, error) {
	v := vote{id: id}
	var options string
	queryArgs := append(append([]any{}, openerArgs...), agent, id)
	err := t.row(`SELECT m.thread_id,m.subject,m.created_ms,v.opener_id,CASE WHEN v.opener_id=x.agent_id OR `+openerVisible+` THEN `+mailAgentLabel+` ELSE '' END,v.options,v.closes_ms,b.agent_id IS NOT NULL,COALESCE(b.choice,0),
 (SELECT COUNT(*) FROM VoteBallot WHERE vote_id=v.message_id AND choice IS NULL)
 FROM Vote v JOIN Message m ON m.id=v.message_id JOIN Execution x ON x.id=m.sender_execution_id JOIN Agent a ON a.id=v.opener_id LEFT JOIN VoteBallot b ON b.vote_id=v.message_id AND b.agent_id=?
 WHERE v.message_id=? AND `+condition,
		append(queryArgs, args...)...).Scan(&v.thread, &v.subject, &v.asked, &v.opener, &v.openerName, &options, &v.closes, &v.voter, &v.own, &v.missing)
	if err != nil {
		return v, missing(err, "unknown vote")
	}
	return v, json.Unmarshal([]byte(options), &v.options)
}

// castBallot stores an agent's choice together with a reply that tells the opener. A later ballot
// replaces an earlier one until the vote closes. Only the opener's own ballot stays as it is, because
// the voters have seen it.
func (t *transaction) castBallot(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if err = mailFits(r); err != nil {
		return nil, err
	}
	first, err := t.asFirstSent(e, r)
	if err != nil {
		return nil, err
	}
	out, found, err := t.cached(e, r.Key, "vote_cast", first)
	if err != nil {
		return nil, err
	}
	if found {
		if err = t.replayDeliveries(out, "unknown vote"); err != nil {
			return nil, err
		}
		out["vote"], err = t.voteResult(e.AgentID, r.VoteID, t.s.clock.Now())
		return out, err
	}
	v, err := t.voteOf(e.AgentID, r.VoteID)
	if err != nil {
		return nil, err
	}
	if out, err = t.repeatedBallot(e, v, r); err != nil {
		return nil, err
	}
	if out == nil {
		if out, err = t.newBallot(e, v, r); err != nil {
			return nil, err
		}
	}
	if out["vote"], err = t.voteResult(e.AgentID, v.id, t.s.clock.Now()); err != nil {
		return nil, err
	}
	return out, t.remember(e, r.Key, "vote_cast", r, out)
}

// repeatedBallot answers a voter whose ballot already says what r says, or returns nil. Nothing is sent
// again, and it works in a closed vote too: a voter that lost the answer to the ballot that closed it
// asks again, with a key of its own.
func (t *transaction) repeatedBallot(e execution, v vote, r Request) (map[string]any, error) {
	var reply string
	err := t.row("SELECT m.id FROM VoteBallot b JOIN Message m ON m.id=b.reply_id WHERE b.vote_id=? AND b.agent_id=? AND b.choice=? AND m.body=?", v.id, e.AgentID, r.Choice, r.Body).Scan(&reply)
	if errors.Is(err, sql.ErrNoRows) {
		return nil, nil
	}
	return map[string]any{"message_id": reply, "thread_id": v.thread, "deliveries": []map[string]any{}}, err
}

// newBallot counts r in place of the voter's earlier ballot, if it has one, and tells the opener.
func (t *transaction) newBallot(e execution, v vote, r Request) (map[string]any, error) {
	if v.closed(t.s.clock.Now()) {
		return nil, fail("conflict", "this vote is closed")
	}
	if r.Choice < 1 || r.Choice > len(v.options) {
		return nil, noSuchOption(len(v.options))
	}
	if !v.voter {
		return nil, fail("forbidden", "you opened this vote without a choice of your own, so you have no ballot in it")
	}
	if v.opener == e.AgentID && v.own != 0 {
		return nil, fail("conflict", "the opener's own ballot can't be changed")
	}
	opener, err := t.resolve(e, v.opener)
	if err != nil {
		return nil, err
	}
	if err = t.limitCross(e, []recipient{opener}); err != nil {
		return nil, err
	}
	reply := r
	reply.Subject = fmt.Sprintf("Vote %d: %s", r.Choice, v.options[r.Choice-1])
	out, err := t.deliver(e, reply, v.thread, v.id, []recipient{opener})
	if err != nil {
		return nil, err
	}
	_, err = t.exec("UPDATE VoteBallot SET choice=?,reply_id=?,cast_ms=? WHERE vote_id=? AND agent_id=?", r.Choice, out["message_id"], t.s.clock.Now().UnixMilli(), v.id, e.AgentID)
	return out, err
}

// voteCursor names the last vote of a page. Closed says in which part of the list it stood.
type voteCursor struct {
	// View is whose list it is and how it is filtered.
	View   string
	Closed bool
	At     int64
	ID     string
}

// votes lists the votes in which an agent takes part, or gives the one that r names.
func (t *transaction) votes(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	visible, args := t.scope.sql("m.repository_id", false)
	return t.votePage(r, e.AgentID, "v.message_id IN (SELECT message_id FROM Vote WHERE opener_id=? UNION SELECT vote_id FROM VoteBallot WHERE agent_id=?) AND "+visible,
		append([]any{e.AgentID, e.AgentID}, args...), func(id string, now time.Time) (map[string]any, error) { return t.voteResult(e.AgentID, id, now) })
}

// consoleVotes lists the votes whose question an account may read, or gives the one that r names. A
// person sees each voter's choice, but learns of a voter only with access to that one's repository.
func (t *transaction) consoleVotes(r Request) (map[string]any, error) {
	if r.VoteState != "" && r.VoteState != "open" && r.VoteState != "closed" {
		return nil, fail("bad_request", "state must be open or closed")
	}
	visible, args := t.visibleIn("m", r.RepositoryID)
	return t.votePage(r, strings.Join([]string{t.console.ID, r.RepositoryID, r.VoteState}, " "), visible, args, func(id string, now time.Time) (map[string]any, error) {
		return t.consoleVote(id, visible, args, now)
	})
}

// openVotes counts the votes that consoleVotes would list as open. CROSS JOIN makes SQLite start at the
// votes, which are few, and not at the messages.
func (t *transaction) openVotes() (int, error) {
	visible, args := t.visibleIn("m", "")
	var open int
	err := t.row(`SELECT COUNT(*) FROM Vote v CROSS JOIN Message m ON m.id=v.message_id
 WHERE v.closes_ms>? AND EXISTS(SELECT 1 FROM VoteBallot WHERE vote_id=v.message_id AND choice IS NULL) AND `+visible,
		append([]any{t.s.clock.Now().UnixMilli()}, args...)...).Scan(&open)
	return open, err
}

// consoleVote is what a person may see of the vote id, whose question must meet the condition.
func (t *transaction) consoleVote(id, visible string, args []any, now time.Time) (map[string]any, error) {
	agents, agentArgs := t.repositoryVisibleSQL("a.repository_id")
	v, err := t.loadVote("", id, agents, agentArgs, visible, args)
	if err != nil {
		return nil, err
	}
	seen, err := t.countBallots(v, agents, agentArgs)
	if err != nil {
		return nil, err
	}
	out := seen.show(v, now)
	out["ballots"], out["counts"] = seen.ballots, seen.counts
	// The question can be readable because of its recipients alone.
	origin, originArgs := t.repositoryVisibleSQL("m.repository_id")
	var repo string
	if err = t.row("SELECT CASE WHEN "+origin+" THEN m.repository_id ELSE '' END FROM Message m WHERE m.id=?", append(originArgs, id)...).Scan(&repo); err != nil {
		return nil, err
	}
	putText(out, "repository_id", repo)
	return out, nil
}

// showVote adds to a person's view of a thread the vote that its first message opened, if there is
// one and they may read the question. A vote always begins a thread, so their IDs are the same.
func (t *transaction) showVote(thread map[string]any, id, visible string, args []any) error {
	one, err := t.consoleVote(id, visible, args, t.s.clock.Now())
	var domain *Error
	if errors.As(err, &domain) {
		return nil
	}
	if err != nil {
		return err
	}
	thread["vote"] = one
	return nil
}

// votePage lists the votes that meet the condition: the open ones first, and the newest first among
// the open and among the closed ones. A vote that closes between two pages can appear on both, but
// none is left out. If r names a vote, the page has that one alone. One reading of the clock decides for
// the whole page which votes are closed, so that none is chosen as open and then shown as closed.
func (t *transaction) votePage(r Request, view, condition string, args []any, show func(string, time.Time) (map[string]any, error)) (map[string]any, error) {
	now := t.s.clock.Now()
	if r.VoteID != "" {
		one, err := show(r.VoteID, now)
		return map[string]any{"votes": []map[string]any{one}, "next": ""}, err
	}
	q := `SELECT id,closed,at FROM (SELECT m.id,m.created_ms AS at,
 v.closes_ms<=? OR NOT EXISTS(SELECT 1 FROM VoteBallot WHERE vote_id=v.message_id AND choice IS NULL) AS closed
 FROM Vote v JOIN Message m ON m.id=v.message_id WHERE ` + condition + `) WHERE (?='' OR closed=(?='closed'))`
	args = append(append([]any{now.UnixMilli()}, args...), r.VoteState, r.VoteState)
	if r.Before != "" {
		var last voteCursor
		raw, err := base64.RawURLEncoding.DecodeString(r.Before)
		if err != nil || json.Unmarshal(raw, &last) != nil || last.View != view {
			return nil, fail("bad_request", "invalid cursor: pass next from the previous page, with the same filters")
		}
		q += " AND (closed>? OR (closed=? AND (at<? OR (at=? AND id<?))))"
		args = append(args, last.Closed, last.Closed, last.At, last.At, last.ID)
	}
	limit := boundedLimit(r.Limit, 20, 50)
	rows, err := t.rows(q+" ORDER BY closed,at DESC,id DESC LIMIT ?", append(args, limit+1)...)
	if err != nil {
		return nil, err
	}
	var page []voteCursor
	for rows.Next() {
		c := voteCursor{View: view}
		rows.Scan(&c.ID, &c.Closed, &c.At)
		page = append(page, c)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return nil, err
	}
	next := ""
	if len(page) > limit {
		page = page[:limit]
		raw, _ := json.Marshal(page[limit-1]) // strings, a number and a bool always encode
		next = base64.RawURLEncoding.EncodeToString(raw)
	}
	list := []map[string]any{}
	for _, c := range page {
		one, err := show(c.ID, now)
		if err != nil {
			return nil, err
		}
		list = append(list, one)
	}
	return map[string]any{"votes": list, "next": next}, nil
}

// byMessage names the items of a list of mail by their messages' IDs.
func byMessage(items []map[string]any) map[string]map[string]any {
	out := map[string]map[string]any{}
	for _, item := range items {
		out[item["message_id"].(string)] = item
	}
	return out
}

// markVotes adds to messages what makes them a question or a ballot. Whoever may read a ballot's
// message already knows the choice: it goes only from the voter to the opener. A ballot that a later
// one replaced has no mark, because it doesn't count. The messages are named by their IDs.
func (t *transaction) markVotes(messages map[string]map[string]any) error {
	list, _ := json.Marshal(slices.Collect(maps.Keys(messages))) // strings always encode
	rows, err := t.rows(`SELECT message_id,message_id,options,closes_ms,0 FROM Vote WHERE message_id IN (SELECT value FROM json_each(?1))
 UNION ALL SELECT reply_id,vote_id,'',0,choice FROM VoteBallot WHERE reply_id IN (SELECT value FROM json_each(?1))`, string(list))
	if err != nil {
		return err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var id, vote, options string
		var closes int64
		var choice int
		rows.Scan(&id, &vote, &options, &closes, &choice)
		m := messages[id]
		m["vote_id"] = vote
		if choice != 0 {
			m["choice"] = choice
			continue
		}
		m["options"], m["closes_at"] = json.RawMessage(options), time.UnixMilli(closes).UTC().Format(time.RFC3339Nano)
	}
	return rows.Err()
}

// voteResult is what the agent may see of a vote in which it takes part. The opener sees each voter's
// choice. A voter sees the numbers for each option only after its own ballot or when the vote is
// closed, so that the first ballots don't pull the others along. Before that it sees the opener's
// ballot, which came with the question.
func (t *transaction) voteResult(agent, id string, now time.Time) (map[string]any, error) {
	v, err := t.voteOf(agent, id)
	if err != nil {
		return nil, err
	}
	visible, args := t.scope.sql("a.repository_id", false)
	seen, err := t.countBallots(v, visible, args)
	if err != nil {
		return nil, err
	}
	out := seen.show(v, now)
	if v.own != 0 {
		out["your_choice"] = v.own
	}
	if v.opener == agent {
		out["ballots"] = seen.ballots
	}
	if v.closed(now) || v.own != 0 || v.opener == agent {
		out["counts"] = seen.counts
	}
	return out, nil
}

// ballotCount is what a reader may know of a vote's ballots.
type ballotCount struct {
	ballots []map[string]any
	counts  []int
	voted   int
	// opener is the choice that came with the question, or 0.
	opener int
	// partial says that a voter is left out, because the reader may not read its repository.
	partial bool
}

// countBallots counts the ballots of the voters that meet the condition on their Agent, a.
func (t *transaction) countBallots(v vote, visible string, args []any) (ballotCount, error) {
	out := ballotCount{ballots: []map[string]any{}, counts: make([]int, len(v.options))}
	queryArgs := append(append(t.connectorLiveArgs(), args...), v.id)
	rows, err := t.rows(`SELECT a.id,`+mailAgentLabel+`,a.repository_id,COALESCE(b.choice,0),b.cast_ms IS NULL,
 b.choice IS NULL AND NOT EXISTS(SELECT 1 FROM Execution e WHERE e.agent_id=a.id AND `+connectorLiveSQL+`),`+visible+`
 FROM VoteBallot b JOIN Agent a ON a.id=b.agent_id WHERE b.vote_id=? ORDER BY a.name`, queryArgs...)
	if err != nil {
		return out, err
	}
	defer func() { _ = rows.Close() }()
	for rows.Next() {
		var voter, name, repo string
		var choice int
		var withQuestion, unreachable, seen bool
		rows.Scan(&voter, &name, &repo, &choice, &withQuestion, &unreachable, &seen)
		if !seen {
			out.partial = true
			continue
		}
		ballot := map[string]any{"voter": name, "repository_id": repo}
		if choice != 0 {
			out.voted++
			out.counts[choice-1]++
			ballot["choice"] = choice
			if withQuestion {
				out.opener = choice
			}
		}
		if unreachable {
			ballot["unreachable"] = true
		}
		out.ballots = append(out.ballots, ballot)
	}
	return out, rows.Err()
}

// show is what every reader of the vote may see. When a voter is left out, the numbers don't show
// the whole vote, so partial says so and no option leads.
func (c ballotCount) show(v vote, now time.Time) map[string]any {
	closed := v.closed(now)
	out := map[string]any{"vote_id": v.id, "thread_id": v.thread, "subject": v.subject,
		"asked_at": time.UnixMilli(v.asked).UTC().Format(time.RFC3339Nano), "options": v.options, "closes_at": time.UnixMilli(v.closes).UTC().Format(time.RFC3339Nano),
		"closed": closed, "voters": len(c.ballots), "voted": c.voted, "missing": len(c.ballots) - c.voted}
	putText(out, "opener", v.openerName)
	if c.opener != 0 {
		out["opener_choice"] = c.opener
	}
	if c.partial {
		out["partial"] = true
	}
	if most := slices.Max(c.counts); closed && !c.partial && most > 0 {
		leading := []int{}
		for i, n := range c.counts {
			if n == most {
				leading = append(leading, i+1)
			}
		}
		out["leading"] = leading
	}
	return out
}

// handOverVotes moves an agent's place in every vote, as opener and as voter, to the agent that gets
// its mail. Otherwise the one that reads the question couldn't answer it or look up the result. If both
// are voters in an open vote, one place is left: if from opened the vote with a choice, that choice
// stays, because the voters have seen it; otherwise to's own ballot stays if it has voted, and otherwise
// the one of from. In a closed vote both stay, because its numbers don't change any more.
func (t *transaction) handOverVotes(from, to string) error {
	// The list is fixed first, because a place that goes can close its vote.
	open := `SELECT v.message_id FROM Vote v WHERE v.closes_ms>?
 AND v.message_id IN (SELECT message_id FROM Vote WHERE opener_id=? UNION SELECT vote_id FROM VoteBallot WHERE agent_id=?)
 AND EXISTS(SELECT 1 FROM VoteBallot WHERE vote_id=v.message_id AND choice IS NULL)`
	rows, err := t.rows(open, t.s.clock.Now().UnixMilli(), from, from)
	if err != nil {
		return err
	}
	votes := []string{}
	for rows.Next() {
		var id string
		rows.Scan(&id)
		votes = append(votes, id)
	}
	err = rows.Err()
	_ = rows.Close()
	if err != nil {
		return err
	}
	list, _ := json.Marshal(votes) // strings always encode
	const these = "vote_id IN (SELECT value FROM json_each(?))"
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE Vote SET opener_id=? WHERE opener_id=?", []any{to, from}},
		{"DELETE FROM VoteBallot WHERE agent_id=? AND " + these + " AND EXISTS(SELECT 1 FROM VoteBallot o WHERE o.vote_id=VoteBallot.vote_id AND o.agent_id=? AND (VoteBallot.choice IS NULL OR (o.choice IS NOT NULL AND o.cast_ms IS NULL)))", []any{to, string(list), from}},
		{"DELETE FROM VoteBallot WHERE agent_id=? AND " + these + " AND EXISTS(SELECT 1 FROM VoteBallot o WHERE o.vote_id=VoteBallot.vote_id AND o.agent_id=?)", []any{from, string(list), to}},
		{"UPDATE VoteBallot SET agent_id=? WHERE agent_id=? AND NOT EXISTS(SELECT 1 FROM VoteBallot o WHERE o.vote_id=VoteBallot.vote_id AND o.agent_id=?)", []any{to, from, to}},
	} {
		if _, err = t.exec(q.sql, q.args...); err != nil {
			return err
		}
	}
	return nil
}

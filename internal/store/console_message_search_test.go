package store

import (
	"slices"
	"strings"
	"testing"
	"time"
	"unicode/utf8"
)

func TestConsoleMessageSearchFiltersEnvelopesBeforePagingAndDoesNotAcknowledge(t *testing.T) {
	s, a, ao, b, bo := crossRepo(t)
	c, co := thirdReadRepository(t, s, "third")
	repo := ao["repository_id"].(string)
	member := createTestConsoleAccount(t, s, "Message search reader", "member")
	giveReadGrant(t, s, member, repo, "ro")
	principal := readConsolePrincipal(t, s, member)
	operator := readConsolePrincipal(t, s, createTestConsoleAccount(t, s, "Message search operator", "operator"))

	first := sendTo(a, "first", "needle first visible body", agentName(bo), "human")
	first.Subject = "First visible subject"
	fromA := call(t, s, "messages", first)
	clock := s.clock.(*fakeClock)
	clock.advance(time.Millisecond)
	middle := sendTo(b, "middle", "needle hiddenneedle private hidden body", agentName(co))
	middle.ReplyTo = fromA["message_id"].(string)
	hidden := call(t, s, "messages", middle)
	clock.advance(time.Millisecond)
	last := sendTo(c, "last", "needle last visible body", agentName(ao))
	last.Subject, last.ReplyTo = "Last visible subject", hidden["message_id"].(string)
	fromC := call(t, s, "messages", last)
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	before := databaseState(t, s)

	request := Request{Q: "needle", RepositoryID: repo, Agent: "human", Limit: 1}
	page := accountRead(t, s, principal, "ui_message_search", request)
	results := page["results"].([]map[string]any)
	if len(results) != 1 || results[0]["message_id"] != fromC["message_id"] ||
		results[0]["thread_id"] != fromA["thread_id"] || results[0]["subject"] != last.Subject ||
		!strings.Contains(results[0]["snippet"].(string), "last visible body") {
		t.Fatalf("unexpected first hit: %v", page)
	}
	next, ok := page["next"].(string)
	if !ok || next == "" {
		t.Fatalf("first page has no continuation: %v", page)
	}
	request.Before = next
	page = accountRead(t, s, principal, "ui_message_search", request)
	results = page["results"].([]map[string]any)
	if len(results) != 1 || results[0]["message_id"] != fromA["message_id"] ||
		!strings.Contains(results[0]["snippet"].(string), "first visible body") || page["next"] != nil {
		t.Fatalf("second page skipped the visible hit or counted the hidden one: %v", page)
	}
	for _, q := range []string{"hiddenneedle", "needle OR missing", " \t"} {
		page = accountRead(t, s, principal, "ui_message_search", Request{Q: q})
		if got := page["results"].([]map[string]any); len(got) != 0 || page["next"] != nil {
			t.Fatalf("query %q returned unexpected hits: %v", q, page)
		}
	}
	page = accountRead(t, s, operator, "ui_message_search", Request{Q: "hiddenneedle"})
	results = page["results"].([]map[string]any)
	if len(results) != 1 || results[0]["message_id"] != hidden["message_id"] ||
		!strings.Contains(results[0]["snippet"].(string), "private hidden body") {
		t.Fatalf("operator lost an authorized hit: %v", page)
	}
	if after := databaseState(t, s); after != before {
		t.Fatal("search wrote an acknowledgement or changed hub state")
	}
}

func TestConsoleMessageSearchBindsCursorAndRechecksGrantsAcrossEqualTimestamps(t *testing.T) {
	s, _, _ := testStore(t)
	sender, info := session(t, s, 1)
	repo := info["repository_id"].(string)
	reader := createTestConsoleAccount(t, s, "Paging reader", "member")
	other := createTestConsoleAccount(t, s, "Other paging reader", "member")
	for _, account := range []ConsoleAccount{reader, other} {
		giveReadGrant(t, s, account, repo, "rw")
	}
	p := readConsolePrincipal(t, s, reader)
	otherP := readConsolePrincipal(t, s, other)
	ids := []string{}
	for _, key := range []string{"one", "two"} {
		m := call(t, s, "messages", sendTo(sender, key, "needle", agentName(info)))
		ids = append(ids, m["message_id"].(string))
	}
	slices.Sort(ids)
	slices.Reverse(ids)
	if err := s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}

	paged := Request{Q: "needle", Limit: 1}
	first := accountRead(t, s, p, "ui_message_search", paged)
	before, ok := first["next"].(string)
	if !ok || before == "" {
		t.Fatalf("cursor missing: %v", first)
	}
	paged.Before = before
	second := accountRead(t, s, p, "ui_message_search", paged)
	a, b := first["results"].([]map[string]any), second["results"].([]map[string]any)
	if len(a) != 1 || len(b) != 1 || a[0]["message_id"] != ids[0] || b[0]["message_id"] != ids[1] ||
		a[0]["created_at"] != b[0]["created_at"] || second["next"] != nil {
		t.Fatalf("bad tied-timestamp pagination: %v, %v", first, second)
	}
	for _, tc := range []struct {
		principal Principal
		request   Request
	}{
		{otherP, paged},
		{p, Request{Q: "other", Before: before}},
		{p, Request{Before: before}},
		{p, Request{Q: "needle", Before: before, RepositoryID: repo}},
		{p, Request{Q: "needle", Before: before, Agent: agentName(info)}},
		{p, Request{Q: "needle", Before: "invalid cursor"}},
	} {
		_, err := s.CallConsole(t.Context(), tc.principal, "ui_message_search", tc.request)
		consoleError(t, err, "bad_request")
	}
	_, err := s.CallConsole(t.Context(), p, "ui_message_search", Request{Q: "needle", Agent: "unknown agent"})
	consoleError(t, err, "not_found")
	expectError(t, s, "ui_message_search", Request{Q: "needle"}, "forbidden")
	if _, err := s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=?", reader.ID); err != nil {
		t.Fatal(err)
	}
	after := accountRead(t, s, p, "ui_message_search", paged)
	if len(after["results"].([]map[string]any)) != 0 || after["next"] != nil {
		t.Fatalf("cursor retained a revoked read grant: %v", after)
	}
}

func TestConsoleMessageSearchBoundsSnippetAtACharacterBoundary(t *testing.T) {
	s, _, _ := testStore(t)
	sender, info := session(t, s, 1)
	operator := readConsolePrincipal(t, s, createTestConsoleAccount(t, s, "Snippet operator", "operator"))
	in := sendTo(sender, "long-match", "needle "+strings.Repeat("界", 300), agentName(info))
	in.Subject = "Title outside the match"
	m := call(t, s, "messages", in)
	page := accountRead(t, s, operator, "ui_message_search", Request{Q: "needle"})
	hits := page["results"].([]map[string]any)
	if len(hits) != 1 || hits[0]["message_id"] != m["message_id"] {
		t.Fatalf("missing match: %v", page)
	}
	snippet := hits[0]["snippet"].(string)
	if len(snippet) > consoleMessageSnippetLimit || !utf8.ValidString(snippet) ||
		!strings.Contains(snippet, "needle") || !strings.HasSuffix(snippet, "…") {
		t.Fatalf("invalid snippet of %d bytes: %q", len(snippet), snippet)
	}
}

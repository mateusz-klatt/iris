package store

import (
	"slices"
	"testing"
)

func TestMessageScopeMemberReadsDeduplicateAndFollowLiveGrants(t *testing.T) {
	f := newPersonFixture(t)
	grantNamed(t, f.s, f.writer, f.repoB, "rw")
	principal := readConsolePrincipal(t, f.s, f.writer)

	const term = "scopeboundary"
	sent := f.mail(t, f.operator, Request{
		RepositoryID: f.repoA, Key: "scope-union", To: []string{f.agentB},
		People: []string{f.reader.ID}, Body: term + " cross-repository message",
	})
	if err := f.s.BuildRepositorySearch(t.Context()); err != nil {
		t.Fatal(err)
	}
	messageID := sent["message_id"].(string)
	threadID := sent["thread_id"].(string)
	search := Request{Q: term, Limit: 1}
	openThread := Request{Key: threadID}

	checkVisible := func(stage string, wantPeople []string) {
		t.Helper()
		threads := accountRead(t, f.s, principal, "ui_threads", Request{})["threads"].([]map[string]any)
		if len(threads) != 1 || threads[0]["id"] != threadID || threads[0]["count"] != int64(1) {
			t.Fatalf("%s: expected one thread with one message, got %v", stage, threads)
		}
		messages := accountRead(t, f.s, principal, "ui_thread", openThread)["messages"].([]map[string]any)
		if len(messages) != 1 || messages[0]["id"] != messageID {
			t.Fatalf("%s: expected one open-thread message, got %v", stage, messages)
		}
		page := accountRead(t, f.s, principal, "ui_message_search", search)
		results := page["results"].([]map[string]any)
		if len(results) != 1 || results[0]["message_id"] != messageID || page["next"] != nil {
			t.Fatalf("%s: expected one search match with no continuation, got %v", stage, page)
		}
		recent, _ := accountRead(t, f.s, principal, "ui_overview", Request{})["recent_mail"].([]map[string]any)
		if len(recent) != 1 || recent[0]["id"] != messageID {
			t.Fatalf("%s: expected one recent message, got %v", stage, recent)
		}

		recipientView := Request{RepositoryID: f.repoB}
		rows := accountRead(t, f.s, principal, "ui_threads", recipientView)["threads"].([]map[string]any)
		if len(rows) != 1 || rows[0]["id"] != threadID || !slices.Equal(peopleNames(rows[0]), wantPeople) {
			t.Fatalf("%s: recipient repository view shows %v, want thread %s with people %v", stage, rows, threadID, wantPeople)
		}
	}
	checkVisible("both grants", []string{f.reader.Username})

	revoke := func(repo string) {
		t.Helper()
		if _, err := f.s.db.Exec("DELETE FROM ConsoleRepositoryAccess WHERE account_id=? AND repository_id=?", f.writer.ID, repo); err != nil {
			t.Fatal(err)
		}
	}
	// Keep the same session so every read has to consult the remaining live grant.
	revoke(f.repoA)
	checkVisible("recipient grant only", nil)
	revoke(f.repoB)

	if threads := accountRead(t, f.s, principal, "ui_threads", Request{})["threads"].([]map[string]any); len(threads) != 0 {
		t.Fatalf("revoked grants exposed threads: %v", threads)
	}
	_, err := f.s.CallConsole(t.Context(), principal, "ui_thread", openThread)
	consoleError(t, err, "not_found")
	page := accountRead(t, f.s, principal, "ui_message_search", search)
	if len(page["results"].([]map[string]any)) != 0 || page["next"] != nil {
		t.Fatalf("revoked grants exposed search results: %v", page)
	}
	if _, ok := accountRead(t, f.s, principal, "ui_overview", Request{})["recent_mail"]; ok {
		t.Fatal("revoked grants exposed recent mail")
	}
}

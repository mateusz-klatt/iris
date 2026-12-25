package store

import (
	"encoding/json"
	"fmt"
	"strings"
	"testing"
)

// An inbox page must fit what a client can read. A page of 100 maximal bodies made only of
// characters that JSON escapes six-fold would be about 10 MiB, ten times the client's 1 MiB
// limit, so pages are bounded by their encoded size too, say whether more mail is waiting,
// and continue once the page is acknowledged (gap review A11).
func TestInboxPagesFitTheirByteBudgetAndContinue(t *testing.T) {
	s, _, _ := testStore(t)
	sender, _ := session(t, s, 1)
	reader, out := session(t, s, 2)
	name := out["agent"].(map[string]any)["name"].(string)
	worst := strings.Repeat("\x01", 16384)
	const sent = 30
	for i := range sent {
		call(t, s, "messages", Request{ExecutionID: sender.ExecutionID, Generation: sender.Generation, Key: fmt.Sprint("k", i), To: []string{name}, Subject: fmt.Sprint("s", i), Body: worst})
	}
	seen := map[string]bool{}
	for pages := 0; ; pages++ {
		if pages > sent {
			t.Fatal("the inbox never drained")
		}
		page := call(t, s, "inbox", Request{ExecutionID: reader.ExecutionID, Limit: 100})
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		deliveries := page["deliveries"].([]map[string]any)
		if len(raw) > inboxBudget {
			t.Fatalf("page of %d deliveries is %d bytes, over the %d budget", len(deliveries), len(raw), inboxBudget)
		}
		if len(deliveries) == 0 {
			if page["more"] != false {
				t.Fatalf("an empty page says more: %v", page["more"])
			}
			break
		}
		for _, d := range deliveries {
			id := d["id"].(string)
			if seen[id] {
				t.Fatalf("delivery %s came twice", id)
			}
			seen[id] = true
			call(t, s, "ack", Request{ExecutionID: reader.ExecutionID, Generation: reader.Generation, Attempt: d["attempt"].(int64), Key: id})
		}
		if want := len(seen) < sent; page["more"] != want {
			t.Fatalf("after %d of %d, more is %v", len(seen), sent, page["more"])
		}
	}
	if len(seen) != sent {
		t.Fatalf("read %d of %d", len(seen), sent)
	}
}

// Vote questions carry up to six 200-byte options, which JSON escapes up to six-fold (~7.2 KiB per
// question). Counting vote metadata inside inboxBudget keeps 100-question inbox and history pages
// under the 512 KiB budget without advancing delivery attempts on deferred questions (#864, point 49).
func TestVotePagesFitInboxAndHistoryByteBudgets(t *testing.T) {
	s, _, _ := testStore(t)
	sender, _ := session(t, s, 1)
	reader, out := session(t, s, 2)
	name := out["agent"].(map[string]any)["name"].(string)
	body := strings.Repeat("x", 5000)
	options := make([]string, 6)
	for i := range options {
		options[i] = fmt.Sprintf("%d%s", i, strings.Repeat("<", 199))
	}
	const sent = 100
	for i := range sent {
		call(t, s, "vote_open", Request{
			ExecutionID: sender.ExecutionID, Generation: sender.Generation,
			Key: fmt.Sprint("vq", i), To: []string{name},
			Subject: fmt.Sprint("question-", i), Body: body, Options: options,
		})
	}

	seenInbox := map[string]bool{}
	inboxPages := 0
	for {
		inboxPages++
		if inboxPages > sent {
			t.Fatal("vote inbox never drained")
		}
		page := call(t, s, "inbox", Request{ExecutionID: reader.ExecutionID, Limit: 100})
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > inboxBudget {
			t.Fatalf("vote inbox page %d is %d bytes, over the %d budget", inboxPages, len(raw), inboxBudget)
		}
		deliveries := page["deliveries"].([]map[string]any)
		if len(deliveries) == 0 {
			break
		}
		for _, d := range deliveries {
			id := d["id"].(string)
			if seenInbox[id] {
				t.Fatalf("delivery %s came twice", id)
			}
			if d["attempt"] != int64(1) {
				t.Fatalf("deferred vote delivery %s had attempt=%v on first view, want 1", id, d["attempt"])
			}
			if d["vote_id"] == nil || d["options"] == nil || d["closes_at"] == nil {
				t.Fatalf("vote fields missing on delivery: %v", d)
			}
			seenInbox[id] = true
			call(t, s, "ack", Request{ExecutionID: reader.ExecutionID, Generation: reader.Generation, Attempt: 1, Key: id})
		}
	}
	if len(seenInbox) != sent || inboxPages < 3 {
		t.Fatalf("drained %d of %d across %d pages, want 100 across multiple budget-bounded pages", len(seenInbox), sent, inboxPages)
	}

	seenHistory := map[string]bool{}
	historyPages := 0
	req := Request{ExecutionID: reader.ExecutionID, Limit: 100}
	for {
		historyPages++
		page := call(t, s, "history", req)
		raw, err := json.Marshal(page)
		if err != nil {
			t.Fatal(err)
		}
		if len(raw) > inboxBudget {
			t.Fatalf("vote history page %d is %d bytes, over the %d budget", historyPages, len(raw), inboxBudget)
		}
		items := page["messages"].([]map[string]any)
		if len(items) == 0 || len(items) >= sent {
			t.Fatalf("unexpected history page length %d", len(items))
		}
		for _, m := range items {
			id := m["message_id"].(string)
			if seenHistory[id] || m["options"] == nil {
				t.Fatalf("duplicate or unmarked vote in history: %v", m)
			}
			seenHistory[id] = true
		}
		req.Before = page["next"].(string)
		if req.Before == "" {
			break
		}
	}
	if len(seenHistory) != sent || historyPages < 2 {
		t.Fatalf("read %d of %d in history across %d pages", len(seenHistory), sent, historyPages)
	}
}

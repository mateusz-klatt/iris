package store

import (
	"slices"
	"testing"
)

// A fetch quiets a delivery but leaves it unread. Acknowledging the first
// page must advance the member's inbox without counting the hidden sender.
func TestScopedShellUnreadFollowsInboxPages(t *testing.T) {
	h := newMemberHub(t)
	reader := h.open(t, "alpha")
	_, ids := h.memberMail(t, reader)
	// All three messages have the same timestamp. Delivery ID breaks the tie.
	visible := []string{ids["alpha"], ids["beta"]}
	slices.Sort(visible)

	shell := reduced(projectCheckout(memberHost, "alpha"), "before", map[string]string{}, "lib")
	shell.SuccessionProof, shell.OmitSessionLists = true, true
	shell.Generation = reader.Generation
	check := func(unread, pending int) {
		t.Helper()
		out := machineTestCall(t, h.s, h.home, "reconcile_scoped", shell)
		session := out["session"].(map[string]any)
		if got := session["unread"]; got != unread {
			t.Fatalf("member's session counts %v unread, want %d", got, unread)
		}
		if got := out["attention"].(map[string]any)["unread"]; got != pending {
			t.Fatalf("member's session needs attention for %v, want %d", got, pending)
		}
		reset := reader
		reset.Stream = "another"
		all := call(t, h.s, "events", reset)["snapshot"].(map[string]any)
		if got := all["unread"]; got != unread+1 {
			t.Fatalf("unrestricted snapshot counts %v unread, want %d including gamma", got, unread+1)
		}
	}

	pageRequest := reader
	pageRequest.Limit = 1
	check(2, 2)
	for i, id := range visible {
		page := machineTestCall(t, h.s, h.home, "inbox", pageRequest)
		items := page["deliveries"].([]map[string]any)
		if len(items) != 1 || items[0]["id"] != id || page["more"] != (i == 0) {
			t.Fatalf("member's page %d = %v, want only %s, more=%t", i+1, page, id, i == 0)
		}
		check(2-i, 1-i)
		ack := reader
		ack.Key, ack.Attempt, ack.Handled = id, items[0]["attempt"].(int64), i == 1
		machineTestCall(t, h.s, h.home, "ack", ack)
		check(1-i, 1-i)
	}
	if got := ackOnly(t, h.s, reader); got.Key != ids["gamma"] || got.Attempt != 1 {
		t.Fatalf("unrestricted first fetch of gamma = %s attempt %d", got.Key, got.Attempt)
	}
}

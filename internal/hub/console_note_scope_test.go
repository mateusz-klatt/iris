package hub

import "testing"

func TestConsoleNoteScopeHandoffs(t *testing.T) {
	n := storeNotesSetup(t, true)
	_, operator := n.person(t, "Operator", "operator", "")
	_, writer := n.person(t, "Writer", "member", "rw")
	saved := n.createHandoff(t, writer, "release", "working")
	repo := n.inRepository(nil)
	change := n.inRepository(map[string]any{"stream": saved["stream"], "sharing": "read"})
	n.refuse(t, writer, "handoffs/sharing", change, 403, "forbidden")
	updated := n.ask(t, operator, "handoffs/sharing", change)
	if len(updated) != 2 || updated["stream"] != saved["stream"] || updated["creation_generation"] == saved["creation_generation"] || n.listHandoffs(t, writer)["sharing"] != "read" {
		t.Fatal("sharing answer disagrees with list", updated)
	}
	stale := n.inRepository(map[string]any{"stream": saved["stream"], "creation_generation": saved["creation_generation"]})
	n.refuse(t, operator, "handoffs/purge", stale, 409, "stale_generation")
	n.refuse(t, writer, "handoffs/purge/preview", repo, 403, "forbidden")
	p := n.ask(t, operator, "handoffs/purge/preview", repo)
	if len(p) != 3 || p["count"] != 1.0 || p["stream"] != updated["stream"] || p["creation_generation"] != updated["creation_generation"] {
		t.Fatal("purge preview", p)
	}
	req := n.inRepository(map[string]any{"stream": p["stream"], "creation_generation": p["creation_generation"]})
	n.refuse(t, writer, "handoffs/purge", req, 403, "forbidden")
	if done := n.ask(t, operator, "handoffs/purge", req); len(done) != 1 || done["stream"] != p["stream"] {
		t.Fatal("confirmation", done)
	}
	n.refuse(t, operator, "handoffs/purge", req, 409, "scope_closed")
	n.refuse(t, writer, "handoffs/list", repo, 409, "scope_closed")
}

func TestConsoleNoteScopeOff(t *testing.T) {
	n := storeNotesSetup(t, false)
	_, member := n.person(t, "Member", "member", "")
	_, op := n.person(t, "Operator", "operator", "")
	for _, personal := range []bool{false, true} {
		who, scope, body := op, "handoffs", n.inRepository(nil)
		if personal {
			who, scope, body = member, "preferences", map[string]any{}
		}
		p := n.ask(t, who, scope+"/purge/preview", body)
		if len(p) != 3 || p["count"] != 0.0 {
			t.Fatal(p)
		}
		body["stream"], body["creation_generation"] = p["stream"], p["creation_generation"]
		if personal {
			n.refuse(t, op, "preferences/purge", body, 409, "stale_generation")
		}
		n.ask(t, who, scope+"/purge", body)
		n.refuse(t, who, scope+"/purge", body, 409, "scope_closed")
	}
}

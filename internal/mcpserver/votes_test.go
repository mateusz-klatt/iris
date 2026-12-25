package mcpserver

import (
	"fmt"
	"net/http"
	"path/filepath"
	"reflect"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/store"
)

// Two sessions settle a question with the tools alone, on a real hub.
func TestAgentsSettleAQuestionWithTheTools(t *testing.T) {
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	h := hub.New(s, "token", []string{"iris.test"})
	wire := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		r.Host = "iris.test"
		h.ServeHTTP(w, r)
	})
	join := func(name string) (mailbox string, tool func(string, map[string]any) map[string]any) {
		t.Helper()
		out, err := s.Call(t.Context(), "sessions", store.Request{Client: "codex", Host: "h", Cwd: "/w/" + name, SessionID: name, Source: "hook"})
		if err != nil {
			t.Fatal(err)
		}
		session, _ := lostSession(t, wire, "codex", map[string]string{"IRIS_EXECUTION": out["execution_id"].(string)})
		return out["agent"].(map[string]any)["name"].(string), func(tool string, args map[string]any) map[string]any {
			t.Helper()
			out, failed := use(t, session, tool, args)
			if failed {
				t.Fatalf("%s: %v", tool, out)
			}
			return out
		}
	}
	_, opener := join("opener")
	name, voter := join("voter")
	third, _ := join("third")

	options := []any{"red", "green"}
	question := map[string]any{"to": []string{name}, "subject": "Colour", "body": "Red or green?", "options": options, "choice": 1}
	opened := opener("open_vote", question)
	if again := opener("open_vote", question); again["vote_id"] != opened["vote_id"] || again["key"] != opened["key"] {
		t.Fatalf("the repeated call opened another vote: %v and %v", opened, again)
	}
	mail := voter("inbox", nil)["deliveries"].([]any)[0].(map[string]any)
	if _, plain := mail["options"]; plain || mail["vote_id"] != opened["vote_id"] || !reflect.DeepEqual(mail["untrusted_data"].(map[string]any)["options"], options) {
		t.Fatalf("the question arrives as %v", mail)
	}
	read := voter("read", map[string]any{"message_id": opened["vote_id"]})
	if _, plain := read["options"]; plain || !reflect.DeepEqual(read["untrusted_data"].(map[string]any)["options"], options) {
		t.Fatalf("read shows %v", read)
	}

	// A voter may go back to its first choice at once, and a repeated call sends nothing again.
	open := opener("open_vote", map[string]any{"to": []string{name, third}, "subject": "Size", "body": "Big?", "options": options})
	replies := map[any]bool{}
	for _, choice := range []int{1, 2, 1, 1} {
		out := voter("vote", map[string]any{"vote_id": open["vote_id"], "choice": choice})
		replies[out["message_id"]] = true
		if now := opener("votes", map[string]any{"vote_id": open["vote_id"]})["votes"].([]any)[0].(map[string]any); fmt.Sprint(now["counts"]) != map[int]string{1: "[1 0]", 2: "[0 1]"}[choice] {
			t.Fatalf("after the choice %d the hub counts %v", choice, now)
		}
	}
	if len(replies) != 3 {
		t.Fatalf("the opener has %d replies, want 3", len(replies))
	}
	for _, d := range opener("inbox", nil)["deliveries"].([]any) {
		opener("ack", map[string]any{"delivery_id": d.(map[string]any)["id"], "attempt": d.(map[string]any)["attempt"]})
	}

	cast := voter("vote", map[string]any{"vote_id": mail["vote_id"], "choice": 2, "reason": "it is calmer"})
	if cast["notice"] != voteNotice || cast["key"] == nil {
		t.Fatalf("a ballot answers %v", cast)
	}
	seen := opener("votes", map[string]any{"vote_id": opened["vote_id"]})
	if seen["notice"] != voteNotice {
		t.Fatalf("a result comes without the notice: %v", seen)
	}
	for who, vote := range map[string]map[string]any{"voter": cast["vote"].(map[string]any), "opener": seen["votes"].([]any)[0].(map[string]any)} {
		if vote["closed"] != true || fmt.Sprint(vote["counts"], vote["leading"]) != "[1 1] [1 2]" {
			t.Fatalf("the %s sees %v", who, vote)
		}
		if want := map[string]any{"subject": "Colour", "options": options}; !reflect.DeepEqual(vote["untrusted_data"], want) || vote["subject"] != nil || vote["options"] != nil {
			t.Fatalf("the opener's text is not set apart for the %s: %v", who, vote)
		}
	}
	reply := opener("inbox", nil)["deliveries"].([]any)[0].(map[string]any)
	if reply["choice"] != float64(2) || reply["vote_id"] != opened["vote_id"] || reply["untrusted_data"].(map[string]any)["body"] != "it is calmer" {
		t.Fatalf("the ballot arrives as %v", reply)
	}
}

func TestAnOlderHubHasNoVotes(t *testing.T) {
	for tool, args := range map[string]map[string]any{
		"open_vote": {"to": []string{"a"}, "body": "b", "options": []string{"x", "y"}},
		"vote":      {"vote_id": "ms_1", "choice": 1},
		"votes":     nil,
	} {
		f := &fakeHub{status: 404, reply: `{"error":{"code":"not_found","message":"unknown API route"}}`}
		out, failed := use(t, connect(t, f), tool, args)
		if text := fmt.Sprint(out); !failed || !strings.Contains(text, "unsupported") || !strings.Contains(text, "ordinary message") {
			t.Fatalf("%s on an older hub: %v", tool, out)
		}
	}
}

func TestABallotNeedsItsVote(t *testing.T) {
	f := &fakeHub{}
	out, failed := use(t, connect(t, f), "vote", map[string]any{"vote_id": " ", "choice": 1})
	if !failed || !strings.Contains(fmt.Sprint(out), "vote_id is required") {
		t.Fatal(out)
	}
}

func TestVoteResultIgnoresNonObjectEntries(t *testing.T) {
	f := &fakeHub{status: 200, reply: `{"votes":[null,"bad",{"vote_id":"ms_1","subject":"Pick","options":["a","b"]}],"vote":null}`}
	out, failed := use(t, connect(t, f), "votes", nil)
	if failed || out["notice"] != voteNotice {
		t.Fatalf("votes: failed=%v out=%v", failed, out)
	}
	entry := out["votes"].([]any)[2].(map[string]any)
	want := map[string]any{"subject": "Pick", "options": []any{"a", "b"}}
	if !reflect.DeepEqual(entry["untrusted_data"], want) || entry["subject"] != nil || entry["options"] != nil {
		t.Fatalf("valid entry not wrapped: %v", entry)
	}
}

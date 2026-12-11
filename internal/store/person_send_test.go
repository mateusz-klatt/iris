package store

import (
	"encoding/json"
	"errors"
	"fmt"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func (f *personFixture) mail(t *testing.T, account ConsoleAccount, r Request) map[string]any {
	t.Helper()
	return consoleCall(t, f.s, readConsolePrincipal(t, f.s, account), "ui_mail", r)
}

func (f *personFixture) refuse(t *testing.T, account ConsoleAccount, operation string, r Request) error {
	t.Helper()
	principal := readConsolePrincipal(t, f.s, account)
	before := databaseState(t, f.s)
	_, err := f.s.CallConsole(t.Context(), principal, operation, r)
	if err == nil {
		t.Fatalf("%s accepted %+v", operation, r)
	}
	if databaseState(t, f.s) != before {
		t.Fatalf("a refused %s changed the store", operation)
	}
	return err
}

// personDeliveries is who a message names and whether each has read it.
func personDeliveries(t *testing.T, s *Store, message any) string {
	t.Helper()
	var out string
	if err := s.db.QueryRow(`SELECT COALESCE(group_concat(name||CASE WHEN read_ms IS NULL THEN '' ELSE '+' END,','),'') FROM
 (SELECT a.username name,p.read_ms FROM PersonDelivery p JOIN ConsoleAccount a ON a.id=p.account_id WHERE p.message_id=? ORDER BY a.login_key)`, message).Scan(&out); err != nil {
		t.Fatal(err)
	}
	return out
}

func TestMailToPeopleDeliversOnceToEachNamedPerson(t *testing.T) {
	f := newPersonFixture(t)
	out := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "people", People: []string{f.reader.ID, f.writer.ID, f.reader.ID}, Subject: "Hello", Body: "for two"})
	if personDeliveries(t, f.s, out["message_id"]) != "Robert,Wanda" || rowCount(t, f.s, "SELECT COUNT(*) FROM Delivery") != 0 {
		t.Fatal("people-only mail was not one delivery each, with none to an agent")
	}
	if !slices.Equal(peopleNames(out), []string{"Robert", "Wanda"}) || !reflect.DeepEqual(out["to_you"], map[string]any{"read_at": nil}) ||
		len(out["deliveries"].([]map[string]any)) != 0 || out["sender_account_id"] != f.writer.ID {
		t.Fatalf("send result: %v", out)
	}
	mixed := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "mixed", To: []string{f.agentA}, People: []string{f.operator.ID}, Body: "for both"})
	if personDeliveries(t, f.s, mixed["message_id"]) != "Olga" || len(mixed["deliveries"].([]map[string]any)) != 1 || mixed["to_you"] != nil {
		t.Fatalf("mixed send result: %v", mixed)
	}
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Event WHERE agent_id=? AND kind='inbox_changed'", f.agentA) != 1 {
		t.Fatal("the agent of the mixed message was not woken once")
	}
	// An operator may name the person too, and reach agents alone on this route.
	f.mail(t, f.operator, Request{RepositoryID: f.repoA, Key: "agents", To: []string{f.agentA}, Body: "agents alone"})
}

func TestMailToPeopleChecksSenderRepositoryRecipientsAndBounds(t *testing.T) {
	f := newPersonFixture(t)
	to := []string{f.operator.ID}
	for _, tc := range []struct {
		name    string
		account ConsoleAccount
		r       Request
		code    string
	}{
		{"read-only sender", f.reader, Request{RepositoryID: f.repoA, People: to}, "forbidden"},
		{"another repository", f.writer, Request{RepositoryID: f.repoB, People: to}, "not_found"},
		{"no repository, member", f.writer, Request{People: to}, "bad_request"},
		{"no repository, operator", f.operator, Request{People: to}, "bad_request"},
		// The agent's own repository is not an origin the sender chose.
		{"inferred repository", f.operator, Request{To: []string{f.agentA}, People: to}, "bad_request"},
		{"nobody", f.writer, Request{RepositoryID: f.repoA}, "bad_request"},
		{"too many together", f.writer, Request{RepositoryID: f.repoA, To: slices.Repeat([]string{f.agentA}, 50), People: slices.Repeat(to, 51)}, "bad_request"},
		{"an agent outside", f.writer, Request{RepositoryID: f.repoA, To: []string{f.agentB}, People: to}, "not_found"},
		{"a hidden parent", f.writer, Request{RepositoryID: f.repoA, People: to, ReplyTo: "ms_missing"}, "not_found"},
		{"no retry key", f.writer, Request{RepositoryID: f.repoA, People: to, Key: "-"}, "bad_request"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := tc.r
			r.Key, r.Body = strings.TrimSuffix("key"+r.Key, "key-"), "refused"
			consoleError(t, f.refuse(t, tc.account, "ui_mail", r), tc.code)
		})
	}
	expectError(t, f.s, "ui_mail", Request{RepositoryID: f.repoA, Key: "machine", People: to}, "forbidden")
	f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "hundred", To: slices.Repeat([]string{f.agentA}, 50), People: slices.Repeat(to, 50), Body: "at the limit"})
}

func TestRefusedPeopleLookAlikeAndNameNoAccount(t *testing.T) {
	f := newPersonFixture(t)
	none := createTestConsoleAccount(t, f.s, "Nadia", "none")
	var want error
	for _, id := range []string{"ca_missing", "", f.disabled.ID, f.outside.ID, none.ID} {
		for _, agents := range [][]string{nil, {f.agentA}} {
			err := f.refuse(t, f.writer, "ui_mail", Request{RepositoryID: f.repoA, Key: "probe", To: agents, People: []string{f.reader.ID, id}, Body: "probe"})
			consoleError(t, err, "not_found")
			if want == nil {
				want = err
			}
			if !reflect.DeepEqual(err, want) {
				t.Fatalf("%q is refused as %v, another as %v", id, err, want)
			}
		}
	}
	// Someone who may not write there learns nothing from a real ID either.
	if known, unknown := f.refuse(t, f.outside, "ui_mail", Request{RepositoryID: f.repoA, Key: "k", People: []string{f.reader.ID}}),
		f.refuse(t, f.outside, "ui_mail", Request{RepositoryID: f.repoA, Key: "k", People: []string{"ca_missing"}}); !reflect.DeepEqual(known, unknown) {
		t.Fatalf("a sender outside told accounts apart: %v, %v", known, unknown)
	}
	// An account is not an address: neither an agent nor the older route can write to one.
	for _, id := range []string{f.reader.ID, "ca_missing"} {
		refusedWith(t, f.s, "messages", sendTo(f.asA, "agent-"+id, "to a person", id), "not_found")
		for _, account := range []ConsoleAccount{f.writer, f.operator} {
			consoleError(t, f.refuse(t, account, "ui_messages", Request{RepositoryID: f.repoA, Key: "old", To: []string{id}, Body: "to a person"}), "not_found")
		}
	}
}

func TestMailRetriesNeverSendTwiceOrLosePeople(t *testing.T) {
	for _, agents := range []bool{false, true} {
		t.Run(fmt.Sprintf("mixed=%t", agents), func(t *testing.T) {
			f := newPersonFixture(t)
			r := Request{RepositoryID: f.repoA, Key: "same", People: []string{f.reader.ID, f.operator.ID}, Subject: "s", Body: "once"}
			if agents {
				r.To = []string{f.agentA}
			}
			first := f.mail(t, f.writer, r)
			again := func() {
				t.Helper()
				if out := f.mail(t, f.writer, r); !reflect.DeepEqual(out, first) {
					t.Fatalf("a retry answered %v, first %v", out, first)
				}
				if rowCount(t, f.s, "SELECT COUNT(*) FROM Message") != 1 || personDeliveries(t, f.s, first["message_id"]) != "Olga,Robert" {
					t.Fatal("a retry sent again or lost a person")
				}
			}
			again() // a lost response
			changed := map[string]func(*Request){
				"fewer people":  func(r *Request) { r.People = r.People[:1] },
				"other people":  func(r *Request) { r.People = []string{f.reader.ID, f.writer.ID} },
				"no people":     func(r *Request) { r.People, r.To = nil, []string{f.agentA} },
				"another agent": func(r *Request) { r.To = []string{f.agentB} },
				"another body":  func(r *Request) { r.Body = "twice" },
				"a reply":       func(r *Request) { r.ReplyTo = first["message_id"].(string) },
				"a repository":  func(r *Request) { r.RepositoryID = f.repoB },
				// The people's IDs moved into the agents' list.
				"moved lists": func(r *Request) { r.To, r.People = append(slices.Clone(r.To), r.People...), nil },
			}
			for name, change := range changed {
				other := r
				change(&other)
				for _, operation := range []string{"ui_mail", "ui_messages"} {
					if operation == "ui_messages" && other.People != nil {
						other.People = nil // that route cannot carry them
					}
					if err := f.refuse(t, f.writer, operation, other); err != nil {
						var domain *Error
						if !errors.As(err, &domain) || domain.Code != "key_reused" {
							t.Fatalf("%s on %s: %v", name, operation, err)
						}
					}
				}
			}
			again()
			// A named person who loses access stops the replay, and one who regains it allows it.
			if _, err := f.s.db.Exec("UPDATE ConsoleAccount SET disabled=1 WHERE id=?", f.reader.ID); err != nil {
				t.Fatal(err)
			}
			if err := f.refuse(t, f.writer, "ui_mail", r); !reflect.DeepEqual(err, unknownPerson()) {
				t.Fatal("a replay to a disabled person:", err)
			}
			if _, err := f.s.db.Exec("UPDATE ConsoleAccount SET disabled=0 WHERE id=?", f.reader.ID); err != nil {
				t.Fatal(err)
			}
			again()
			// So does a sender who loses the right to write.
			grantNamed(t, f.s, f.writer, f.repoA, "ro")
			consoleError(t, f.refuse(t, f.writer, "ui_mail", r), "forbidden")
			grantNamed(t, f.s, f.writer, f.repoB, "rw")
			consoleError(t, f.refuse(t, f.writer, "ui_mail", r), "not_found")
			grantNamed(t, f.s, f.writer, f.repoA, "rw")
			again()
		})
	}
}

func TestBothSendRoutesShareOneSetOfRetryKeys(t *testing.T) {
	f := newPersonFixture(t)
	old := Request{RepositoryID: f.repoA, Key: "shared", To: []string{f.agentA}, Body: "from an older tab"}
	first := consoleCall(t, f.s, readConsolePrincipal(t, f.s, f.writer), "ui_messages", old)
	// The same request on the other route is the same send.
	if out := f.mail(t, f.writer, old); !reflect.DeepEqual(out, first) {
		t.Fatalf("the routes answered differently: %v, %v", out, first)
	}
	mixed := old
	mixed.People = []string{f.reader.ID}
	consoleError(t, f.refuse(t, f.writer, "ui_mail", mixed), "key_reused")
	// The other way round: the older route cannot replay or repeat the agents' half.
	mixed.Key = "mixed"
	f.mail(t, f.writer, mixed)
	half := mixed
	half.People = nil
	consoleError(t, f.refuse(t, f.writer, "ui_messages", half), "key_reused")
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Message") != 2 || rowCount(t, f.s, "SELECT COUNT(*) FROM Delivery") != 2 {
		t.Fatal("one key sent twice")
	}
	// The hash a send to agents had before this feature still matches, so a retry across the
	// upgrade is not refused.
	legacy, _ := json.Marshal(consoleMessageRequest{RepositoryID: f.repoA, To: []string{f.agentA}})
	if strings.Contains(string(legacy), "people") {
		t.Fatalf("a send to agents hashes people: %s", legacy)
	}
}

func TestMailStorageFailuresCommitNothingAndRetryOnce(t *testing.T) {
	for _, mode := range []string{"people", "mixed", "reply", "people-replay", "mixed-replay"} {
		t.Run(mode, func(t *testing.T) {
			s, _, file := testStore(t)
			_, out := session(t, s, 1)
			repo, agent := out["repository_id"].(string), out["agent"].(map[string]any)["id"].(string)
			writer, reader := createTestConsoleAccount(t, s, "Wanda", "member"), createTestConsoleAccount(t, s, "Robert", "member")
			grantNamed(t, s, writer, repo, "rw")
			grantNamed(t, s, reader, repo, "ro")
			r := Request{RepositoryID: repo, Key: "fault", People: []string{reader.ID}, Body: "atomic"}
			sent := 1
			switch mode {
			case "mixed", "mixed-replay":
				r.To = []string{agent}
			case "reply":
				r.ReplyTo = mustNamedSend(t, s, writer, r)["message_id"].(string)
				r.Key, r.To = "reply", []string{agent}
				sent = 2
			}
			if strings.HasSuffix(mode, "replay") {
				mustNamedSend(t, s, writer, r)
			}
			fault := installFaultDriver(t, s, file)
			before := databaseState(t, s)
			everyStorageFault(t, fault, func() error { _, err := namedSend(s, writer, r); return err }, func() {
				if databaseState(t, s) != before {
					t.Fatal("a failed send left something behind")
				}
			})
			mustNamedSend(t, s, writer, r)
			mustNamedSend(t, s, writer, r)
			if rowCount(t, s, "SELECT COUNT(*) FROM Message") != sent || rowCount(t, s, "SELECT COUNT(*) FROM PersonDelivery") != sent {
				t.Fatal("the retry did not send exactly once")
			}
		})
	}
}

// agentView is everything an agent can be told, as JSON.
func agentView(t *testing.T, f *personFixture, as Request, sent ...map[string]any) string {
	t.Helper()
	var out []any
	ask := func(operation string, r Request) map[string]any {
		t.Helper()
		r.ExecutionID, r.Generation = as.ExecutionID, as.Generation
		result := call(t, f.s, operation, r)
		out = append(out, result)
		return result
	}
	ask("history", Request{Limit: 100})
	ask("history", Request{Q: "needle", Limit: 100})
	ask("agents", Request{})
	ask("agents", Request{All: true})
	ask("claims", Request{})
	ask("events", Request{Attention: true})
	ask("events", Request{Stream: "an-old-stream"})
	for _, item := range ask("inbox", Request{Limit: 100})["deliveries"].([]map[string]any) {
		ask("read_body", Request{Key: item["id"].(string)})
		ask("read_message_body", Request{Key: item["message_id"].(string)})
		ask("thread", Request{Key: item["thread_id"].(string), Limit: 100})
	}
	for _, m := range sent {
		ask("receipts", Request{Key: m["message_id"].(string)})
	}
	raw, err := json.Marshal(out)
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

func TestAgentsLearnNothingOfMailToPeople(t *testing.T) {
	f := newPersonFixture(t)
	operator := readConsolePrincipal(t, f.s, f.operator)
	eventsBefore := rowCount(t, f.s, "SELECT COUNT(*) FROM Event")
	secret := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "secret", People: []string{f.reader.ID, f.operator.ID}, Subject: "needle secretsubject", Body: "needle secretbody"})
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Event") != eventsBefore {
		t.Fatal("mail to people recorded an event an agent can read")
	}
	secretID := secret["message_id"].(string)

	// A conversation that began with agents, whose later reply went only to people.
	ask := call(t, f.s, "messages", sendTo(f.asA, "ask", "needle question", "human"))
	aside := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "aside", People: []string{f.operator.ID}, Subject: "needle asidesubject", Body: "needle asidebody", ReplyTo: ask["message_id"].(string)})
	if aside["thread_id"] != ask["thread_id"] {
		t.Fatal("a reply to people left its thread")
	}
	asideID := aside["message_id"].(string)

	// A mixed message: the agent sees its author and nothing about Robert.
	mixed := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "mixed", To: []string{f.agentA}, People: []string{f.reader.ID}, Body: "needle mixedbody"})
	// Its agent answers it, and a person answers the mixed message for people alone.
	answer := sendTo(f.asA, "answer", "needle answer", "human")
	answer.ReplyTo = mixed["message_id"].(string)
	answered := call(t, f.s, "messages", answer)
	private := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "private", People: []string{f.operator.ID}, Body: "needle privatebody", ReplyTo: answered["message_id"].(string)})

	// Replies to people-only mail that bring in an agent, or the shared address, by every way
	// the console or the store can send.
	var opened []map[string]any
	parents := []string{secretID, asideID, private["message_id"].(string)}
	for i, parent := range parents {
		for route, send := range map[string]func(Request) map[string]any{
			"mail":     func(r Request) map[string]any { return f.mail(t, f.writer, r) },
			"messages": func(r Request) map[string]any { return consoleCall(t, f.s, operator, "ui_messages", r) },
			"legacy":   func(r Request) map[string]any { return call(t, f.s, "ui_messages", r) },
		} {
			r := Request{RepositoryID: f.repoA, Key: fmt.Sprint(route, i), To: []string{f.agentA}, Body: "needle joined by an agent", ReplyTo: parent}
			if route == "mail" {
				r.People = []string{f.reader.ID}
			}
			out := send(r)
			opened = append(opened, out)
			var replyTo any
			if err := f.s.db.QueryRow("SELECT reply_to FROM Message WHERE id=?", out["message_id"]).Scan(&replyTo); err != nil {
				t.Fatal(err)
			}
			if out["thread_id"] != out["message_id"] || replyTo != nil {
				t.Fatalf("%s kept the conversation between people: %v, reply_to %v", route, out, replyTo)
			}
			if !reflect.DeepEqual(fmt.Sprint(send(r)["thread_id"]), out["thread_id"]) {
				t.Fatalf("%s: a retry changed the thread", route)
			}
		}
		shared := consoleCall(t, f.s, operator, "ui_messages", Request{RepositoryID: f.repoA, Key: fmt.Sprint("shared", i), To: []string{"human"}, Body: "to the shared address", ReplyTo: parent})
		if shared["thread_id"] != shared["message_id"] {
			t.Fatal("the shared address joined a conversation between people")
		}
		// People alone stay in it.
		if out := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: fmt.Sprint("people", i), People: []string{f.operator.ID}, Body: "still between people", ReplyTo: parent}); out["thread_id"] == out["message_id"] {
			t.Fatal("a reply to people alone left its conversation")
		}
	}
	// A reply to mail that did reach the agent keeps its thread.
	if out := f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "joined", To: []string{f.agentA}, People: []string{f.reader.ID}, Body: "kept", ReplyTo: mixed["message_id"].(string)}); out["thread_id"] != mixed["thread_id"] {
		t.Fatal("a reply to a mixed message left its thread")
	}

	hidden := []string{secretID, asideID, private["message_id"].(string), "secretsubject", "secretbody", "asidesubject", "asidebody", "privatebody", "between people",
		f.reader.ID, "Robert", f.operator.ID + `","to`, `"people"`, "to_you", "read_at", "ca_"}
	for name, as := range map[string]Request{"A": f.asA, "B": f.asB} {
		var own []map[string]any
		if name == "A" {
			own = []map[string]any{ask, answered}
		}
		view := agentView(t, f, as, own...)
		if name == "A" && (!strings.Contains(view, "needle mixedbody") || strings.Count(view, "needle joined by an agent") < len(opened)) {
			t.Fatal("the agent did not receive its own mail", view)
		}
		for _, text := range hidden {
			// The authors' own account IDs are shown, as ADR 014 does.
			shown := view
			if text == "ca_" {
				shown = strings.NewReplacer(f.writer.ID, "", f.operator.ID, "").Replace(view)
			}
			if strings.Contains(shown, text) {
				t.Errorf("agent %s was told %q", name, text)
			}
		}
	}

	// Probing any ID from the conversation answers as for one that does not exist.
	for _, id := range append([]string{secret["thread_id"].(string)}, parents...) {
		for _, probe := range []string{"thread", "read_message_body", "receipts", "read_body", "ack", "messages"} {
			if probe == "thread" && id != secretID {
				continue // the other two are in threads that are not the messages' own IDs
			}
			try := func(target string) error {
				r := f.asA
				r.Key = target
				if probe == "messages" {
					r = sendTo(f.asA, "probe", "probe", "human")
					r.ReplyTo = target
				}
				if probe == "ack" {
					r.Attempt = 1
				}
				_, err := f.s.Call(t.Context(), probe, r)
				return err
			}
			if got, unknown := try(id), try("ms_missing"); got == nil || !reflect.DeepEqual(got, unknown) {
				t.Errorf("%s tells %s from a missing message: %v, %v", probe, id, got, unknown)
			}
		}
	}
	// The agent's thread shows none of the aside, and the mixed message's receipts stay its
	// author's.
	r := f.asA
	r.Key = mixed["message_id"].(string)
	refusedWith(t, f.s, "receipts", r, "not_found")
}

func TestPeopleOnlyMailWakesNoAgentStream(t *testing.T) {
	f := newPersonFixture(t)
	f.s.clock.(*fakeClock).advance(time.Millisecond)
	cursor := func() string {
		r := f.asA
		raw, _ := json.Marshal(call(t, f.s, "events", r))
		return string(raw)
	}
	before := cursor()
	f.mail(t, f.writer, Request{RepositoryID: f.repoA, Key: "quiet", People: []string{f.reader.ID}, Body: "quiet"})
	if after := cursor(); after != before {
		t.Fatalf("an agent's stream moved: %s, then %s", before, after)
	}
}

func TestAConnectorCannotNamePeopleOrBringAnAgentIntoTheirMail(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	private := consoleCall(t, f.s, f.person, "ui_mail", Request{RepositoryID: f.repo, Key: "private", People: []string{f.account.ID}, Body: "a note to self"})
	r := f.mail("an answer for an agent")
	r.ReplyTo = private["message_id"].(string)
	for range 2 { // a send, and its retry
		out := f.send(t, p, r)
		if out["thread_id"] != out["message_id"] {
			t.Fatal("an assistant brought an agent into a conversation between people", out)
		}
	}
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Message WHERE reply_to IS NOT NULL") != 0 || rowCount(t, f.s, "SELECT COUNT(*) FROM Message") != 2 {
		t.Fatal("the new thread points back, or the retry sent again")
	}
	for _, id := range []string{f.account.ID, "ca_missing"} {
		r = f.mail("to an account")
		r.To = []string{id}
		f.sendRefused(t, p, r, "not_found")
	}
	r = f.mail("naming a person")
	r.People = []string{f.account.ID}
	f.sendRefused(t, p, r, "insufficient_scope")
	for _, operation := range []string{"ui_mail", "ui_people"} {
		_, err := f.s.CallAuthorized(t.Context(), p, operation, Request{RepositoryID: f.repo, Key: "k", People: []string{f.account.ID}})
		consoleError(t, err, "insufficient_scope")
	}
}

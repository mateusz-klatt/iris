package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const connectorPeopleScopes = "iris.read iris.send iris.people"

// peopleSender is a connector that its person allowed to write to people.
func (f *connectorFixture) peopleSender(t *testing.T, n byte) Principal {
	t.Helper()
	f.s.EnableConnectorPeople()
	return ConnectorPrincipalFor(f.tokens(t, connectorPeopleScopes, n).AccessToken, connectorTestResource)
}

func TestConnectorHandsMailToThePersonsOtherAssistant(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.peopleSender(t, 1)
	sent, err := f.s.CallAuthorized(t.Context(), p, "ui_mail", Request{RepositoryID: f.repo, People: []string{f.account.ID}, Subject: "handover", Body: "pick this up"})
	if err != nil {
		t.Fatal(err)
	}
	if sent["to_you"] == nil || sent["sender_connector"] != "Claude" || len(sent["deliveries"].([]map[string]any)) != 0 {
		t.Fatal("result", sent)
	}
	// Another assistant of the same person, allowed only to read, finds it.
	reader := ConnectorPrincipalFor(f.anotherAssistant(t).tokens(t, ConnectorScopeRead, 2).AccessToken, connectorTestResource)
	page, err := f.s.CallAuthorized(t.Context(), reader, "ui_threads", Request{ToYou: true})
	if err != nil {
		t.Fatal(err)
	}
	threads := page["threads"].([]map[string]any)
	if len(threads) != 1 || threads[0]["id"] != sent["thread_id"] {
		t.Fatal("the other assistant does not find the mail", threads)
	}
	thread, err := f.s.CallAuthorized(t.Context(), reader, "ui_thread", Request{Key: sent["thread_id"].(string)})
	if err != nil {
		t.Fatal(err)
	}
	if m := thread["messages"].([]map[string]any)[0]; m["body"] != "pick this up" || m["sender_connector"] != "Claude" || m["people"] != nil {
		t.Fatal("message", m)
	}
}

// A connector's threads row names at most 32 people, each thread on its own, and says when it
// omitted some. The console's row names them all.
func TestConnectorThreadSummaryBoundsItsPeople(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.peopleSender(t, 1)
	if _, err := f.s.db.Exec(`WITH RECURSIVE n(i) AS (SELECT 1 UNION ALL SELECT i+1 FROM n WHERE i<40)
 INSERT INTO ConsoleAccount(id,username,login_key,password_hash,role,disabled,created_ms)
 SELECT printf('ca_many%02d',i),printf('many%02d',i),printf('many%02d',i),'x','operator',0,0 FROM n`); err != nil {
		t.Fatal(err)
	}
	many, err := f.s.CallAuthorized(t.Context(), p, "ui_mail", Request{RepositoryID: f.repo, People: []string{f.account.ID}, Body: "to many"})
	if err != nil {
		t.Fatal(err)
	}
	if _, err = f.s.db.Exec("INSERT INTO PersonDelivery(message_id,account_id,thread_id) SELECT ?,id,? FROM ConsoleAccount WHERE id LIKE 'ca_many%'", many["message_id"], many["thread_id"]); err != nil {
		t.Fatal(err)
	}
	few, err := f.s.CallAuthorized(t.Context(), p, "ui_mail", Request{RepositoryID: f.repo, People: []string{f.account.ID, "ca_many40"}, Body: "to two"})
	if err != nil {
		t.Fatal(err)
	}
	people := func(principal Principal, connector bool) map[any][]map[string]any {
		t.Helper()
		page, err := f.s.CallAuthorized(t.Context(), principal, "ui_threads", Request{})
		if err != nil {
			t.Fatal(err)
		}
		rows := map[any][]map[string]any{}
		for _, row := range page["threads"].([]map[string]any) {
			rows[row["id"]] = row["people"].([]map[string]any)
			if (row["truncated"] == true) != (connector && row["id"] == many["thread_id"]) {
				t.Fatal("truncated", row)
			}
		}
		return rows
	}
	bounded := people(p, true)
	if named := bounded[many["thread_id"]]; len(named) != connectorThreadPeopleLimit || named[0]["id"] != f.account.ID || named[1]["id"] != "ca_many01" {
		t.Fatal("the connector's row", len(named), named[:2])
	}
	if named := bounded[few["thread_id"]]; len(named) != 2 {
		t.Fatal("a bound on one thread took people from another", named)
	}
	if named := people(f.person, false)[many["thread_id"]]; len(named) != 41 {
		t.Fatal("the console's row", len(named))
	}
}

func TestConnectorListsAndSeesPeopleOnlyWithTheirConsent(t *testing.T) {
	f := newConnectorFixture(t)
	other := newSessionAccount(t, f.s, "colleague", "operator")
	p := f.peopleSender(t, 1)
	list, err := f.s.CallAuthorized(t.Context(), p, "ui_people", Request{RepositoryID: f.repo})
	if err != nil || !strings.Contains(fmt.Sprint(list["people"]), other.ID) {
		t.Fatal("people", list, err)
	}
	sent, err := f.s.CallAuthorized(t.Context(), p, "ui_mail", Request{RepositoryID: f.repo, People: []string{other.ID}, Body: "hello"})
	if err != nil || !strings.Contains(fmt.Sprint(sent["people"]), other.ID) {
		t.Fatal("the sender is not told whom it reached", sent, err)
	}
	// A grant for sending alone may do none of it, even where the hub allows people.
	sender := f.sender(t, 2)
	for operation, r := range map[string]Request{
		"ui_people":   {RepositoryID: f.repo},
		"ui_mail":     {RepositoryID: f.repo, People: []string{other.ID}, Body: "x"},
		"ui_messages": {RepositoryID: f.repo, To: []string{f.agent}, People: []string{other.ID}, Body: "x"},
	} {
		_, err := f.s.CallAuthorized(t.Context(), sender, operation, r)
		consoleError(t, err, "insufficient_scope")
	}
}

func TestConnectorRecipientLimitCountsPeopleAndAgentsTogether(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.peopleSender(t, 1)
	r := f.mail("x")
	for range connectorSendRecipients {
		r.People = append(r.People, f.account.ID)
	}
	_, err := f.s.CallAuthorized(t.Context(), p, "ui_mail", r)
	consoleError(t, err, "bad_request")
	r.To = nil
	if _, err = f.s.CallAuthorized(t.Context(), p, "ui_mail", r); err != nil {
		t.Fatal(err)
	}
}

func TestConnectorPeopleScopeNeedsSend(t *testing.T) {
	if _, err := connectorScopeSet("iris.read iris.people"); err == nil {
		t.Fatal("iris.people was accepted without iris.send")
	} else {
		consoleError(t, err, "invalid_scope")
	}
	all := connectorPeopleScopes + " offline_access"
	for _, c := range []struct {
		without []string
		want    string
	}{
		{nil, all},
		{[]string{ConnectorScopePeople}, "iris.read iris.send offline_access"},
		{[]string{ConnectorScopeSend}, "iris.read offline_access"},
	} {
		f := newConnectorFixture(t)
		f.s.EnableConnectorPeople()
		approved, err := f.s.ApproveConnectorRequestWithout(t.Context(), connectorTestResource, f.person, f.request(t, all, 1), c.without)
		if err != nil {
			t.Fatal(err)
		}
		verifier, _ := pkcePair(1)
		tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource})
		if err != nil || tokens.Scope != c.want {
			t.Fatal(c.without, tokens.Scope, err)
		}
	}
}

func TestConnectorTokensLeavePeopleOutWhileTheHubDoesNotAllowThem(t *testing.T) {
	f := newConnectorFixture(t)
	f.s.EnableConnectorPeople()
	issued := f.tokens(t, connectorPeopleScopes+" offline_access", 1)
	f.s.connectorPeople = false
	_, err := f.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(issued.AccessToken, connectorTestResource), "ui_mail",
		Request{RepositoryID: f.repo, People: []string{f.account.ID}, Body: "x"})
	consoleError(t, err, "insufficient_scope")
	refreshed, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken))
	if err != nil || refreshed.Scope != "iris.read iris.send offline_access" {
		t.Fatal("a refresh gave people", refreshed.Scope, err)
	}
	f.s.connectorSend, f.s.connectorPeople = false, true
	f.clock.advance(6 * time.Minute)
	refreshed, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(refreshed.RefreshToken))
	if err != nil || refreshed.Scope != "iris.read offline_access" {
		t.Fatal("a refresh gave people without sending", refreshed.Scope, err)
	}
}

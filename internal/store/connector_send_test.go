package store

import (
	"fmt"
	"strings"
	"testing"
	"time"
)

const connectorSendScopes = "iris.read iris.send"

// sender is a connector that its person allowed to send.
func (f *connectorFixture) sender(t *testing.T, n byte) Principal {
	t.Helper()
	return ConnectorPrincipalFor(f.tokens(t, connectorSendScopes, n).AccessToken, connectorTestResource)
}

func (f *connectorFixture) mail(body string) Request {
	return Request{RepositoryID: f.repo, To: []string{f.agent}, Subject: "from an assistant", Body: body}
}

func (f *connectorFixture) send(t *testing.T, p Principal, r Request) map[string]any {
	t.Helper()
	out, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", r)
	if err != nil {
		t.Fatal(err)
	}
	return out
}

func (f *connectorFixture) sendRefused(t *testing.T, p Principal, r Request, code string) {
	t.Helper()
	before := rowCount(t, f.s, "SELECT COUNT(*) FROM Message")
	_, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", r)
	consoleError(t, err, code)
	if rowCount(t, f.s, "SELECT COUNT(*) FROM Message") != before {
		t.Fatal("a refused send stored mail")
	}
}

func TestConnectorMailNamesThePersonAndFreezesTheAssistant(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	sent := f.send(t, p, f.mail("hello"))
	if sent["sender_account_id"] != f.account.ID || sent["sender_connector"] != "Claude" {
		t.Fatal("the result does not name the person and the assistant", sent)
	}
	// Renaming the client later does not rewrite who sent the message.
	if _, err := f.s.db.Exec("UPDATE ConnectorClient SET name='Renamed'"); err != nil {
		t.Fatal(err)
	}
	thread, err := f.s.CallAuthorized(t.Context(), p, "ui_thread", Request{Key: sent["thread_id"].(string)})
	if err != nil {
		t.Fatal(err)
	}
	if m := thread["messages"].([]map[string]any)[0]; m["sender_connector"] != "Claude" || m["sender_account_id"] != f.account.ID {
		t.Fatal("the stored message lost its author", m)
	}
	// Mail the same person sends from the console does not claim an assistant.
	r := f.mail("typed by hand")
	r.Key = "console"
	if out := consoleCall(t, f.s, f.person, "ui_messages", r); out["sender_connector"] != nil {
		t.Fatal("console mail names an assistant", out)
	}
	for _, q := range []string{
		"UPDATE Message SET sender_connector='Other' WHERE sender_connector='Claude'",
		"INSERT INTO Message(id,sender_execution_id,subject,body,created_ms,repository_id,thread_id,sender_connector) SELECT 'x',sender_execution_id,'','',1,repository_id,'x','Claude' FROM Message LIMIT 1",
	} {
		if _, err := f.s.db.Exec(q); err == nil || !strings.Contains(err.Error(), "connector authorship") {
			t.Fatal("the store accepted a changed or anonymous assistant", q, err)
		}
	}
}

func TestConnectorRetryWithinTenMinutesSendsOnce(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	f.clock.advance(9 * time.Minute)
	r := f.mail("once")
	first := f.send(t, p, r)
	// The retry falls in the next ten-minute window, two minutes later.
	f.clock.advance(2 * time.Minute)
	if again := f.send(t, p, r); again["message_id"] != first["message_id"] {
		t.Fatal("a retry across the window's edge sent again")
	}
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != 1 {
		t.Fatal("messages", n)
	}
	// A key from the caller is not a way around it, and another body is another message.
	r.Key = "another"
	if again := f.send(t, p, r); again["message_id"] != first["message_id"] {
		t.Fatal("a caller's key sent the same message again")
	}
	if other := f.send(t, p, f.mail("twice")); other["message_id"] == first["message_id"] {
		t.Fatal("a different message was taken for a retry")
	}
	// Another assistant of the same person is not a retry of this one.
	if other := f.send(t, f.sender(t, 2), f.mail("once")); other["message_id"] == first["message_id"] {
		t.Fatal("another grant's message was taken for a retry")
	}
}

func TestConnectorSendsTheSameWordsAgainAfterTenMinutes(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	first := f.send(t, p, f.mail("daily"))
	f.clock.advance(connectorSendWindow)
	if again := f.send(t, p, f.mail("daily")); again["message_id"] == first["message_id"] {
		t.Fatal("the same words ten minutes later were taken for a retry")
	}
}

func TestConnectorSendTakesOnlyExplicitAgentIDs(t *testing.T) {
	for _, role := range []string{"member", "operator"} {
		t.Run(role, func(t *testing.T) {
			f := newConnectorFixture(t)
			if role == "operator" {
				f.account = newSessionAccount(t, f.s, "an operator", "operator")
				f.person = issueTestSession(t, f.s, f.account, 9)
			}
			p := f.sender(t, 1)
			var name string
			if err := f.s.db.QueryRow("SELECT name FROM Agent WHERE id=?", f.agent).Scan(&name); err != nil {
				t.Fatal(err)
			}
			for _, to := range []string{name, "human", "human:" + f.repo, "repo:" + f.repo, f.account.ID} {
				r := f.mail("x")
				r.To = []string{to}
				f.sendRefused(t, p, r, "not_found")
			}
			r := f.mail("x")
			r.RepositoryID = ""
			f.sendRefused(t, p, r, "bad_request")
			r = f.mail("x")
			r.To = nil
			for i := range connectorSendRecipients + 1 {
				r.To = append(r.To, fmt.Sprint("ag_", i))
			}
			f.sendRefused(t, p, r, "bad_request")
			f.send(t, p, f.mail("x"))
		})
	}
}

func TestConnectorSendNeedsCurrentWriteAccess(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	f.send(t, p, f.mail("while allowed"))
	grantNamed(t, f.s, f.account, f.repo, "ro")
	f.sendRefused(t, p, f.mail("later"), "forbidden")
	// Nor is a retry of accepted mail an answer to someone who may no longer send.
	f.sendRefused(t, p, f.mail("while allowed"), "forbidden")
}

func TestConnectorSendLimitIsPerGrant(t *testing.T) {
	f := newConnectorFixture(t)
	p, other := f.sender(t, 1), f.sender(t, 2)
	var first map[string]any
	for i := range connectorSendLimit {
		out := f.send(t, p, f.mail(fmt.Sprint(i)))
		if i == 0 {
			first = out
		}
	}
	f.sendRefused(t, p, f.mail("one too many"), "rate_limited")
	if again := f.send(t, p, f.mail("0")); again["message_id"] != first["message_id"] {
		t.Fatal("a retry over the limit was not answered")
	}
	f.send(t, other, f.mail("from another assistant"))
	f.clock.advance(time.Minute)
	f.send(t, p, f.mail("one too many"))
}

func TestApprovingWithoutSendLeavesTheScopeOut(t *testing.T) {
	f := newConnectorFixture(t)
	approved, err := f.s.ApproveConnectorRequestWithoutSend(t.Context(), connectorTestResource, f.person, f.request(t, connectorSendScopes+" offline_access", 1))
	if err != nil {
		t.Fatal(err)
	}
	verifier, _ := pkcePair(1)
	tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, ConnectorExchange{Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource})
	if err != nil || tokens.Scope != "iris.read offline_access" {
		t.Fatal("the token does not say that sending was left out", tokens.Scope, err)
	}
	f.sendRefused(t, ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource), f.mail("x"), "insufficient_scope")
	refresh := f.refresh(tokens.RefreshToken)
	refresh.Scope = connectorSendScopes
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, refresh)
	consoleError(t, err, "invalid_scope")
}

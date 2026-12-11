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

// twinSender sends through a second live grant of the same person and client.
func (f *connectorFixture) twinSender(t *testing.T, n byte) Principal {
	t.Helper()
	return ConnectorPrincipalFor(f.legacyTwin(t, connectorSendScopes, n).AccessToken, connectorTestResource)
}

// writer is another person who may write in the repository and uses the same client.
func (f *connectorFixture) writer(t *testing.T, n byte) *connectorFixture {
	t.Helper()
	other := f.anotherPerson(t, n)
	grantNamed(t, f.s, other.account, f.repo, "rw")
	return other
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
	f.clock.advance(2 * time.Minute)
	if again := f.send(t, p, r); again["message_id"] != first["message_id"] {
		t.Fatal("a retry two minutes later sent again")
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
	// Another grant is never a retry of this one: another assistant of the same person, the same
	// assistant of another person, or a second grant that both share.
	for _, other := range []Principal{f.anotherAssistant(t).sender(t, 2), f.writer(t, 3).sender(t, 3), f.twinSender(t, 4)} {
		if again := f.send(t, other, f.mail("once")); again["message_id"] == first["message_id"] {
			t.Fatal("another grant's message was taken for a retry")
		}
	}
}

func TestConnectorRetrySendsOnceAfterTheClockStepsBack(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	first := f.send(t, p, f.mail("once"))
	f.clock.advance(-time.Hour)
	if again := f.send(t, p, f.mail("once")); again["message_id"] != first["message_id"] {
		t.Fatal("a retry after the wall clock stepped back sent again")
	}
}

func TestConnectorTokensLeaveSendOutWhileTheHubDoesNotAllowIt(t *testing.T) {
	f := newConnectorFixture(t)
	issued := f.tokens(t, connectorSendScopes+" offline_access", 1)
	code := f.code(t, connectorSendScopes, 2)
	f.s.connectorSend = false
	p := ConnectorPrincipalFor(issued.AccessToken, connectorTestResource)
	identity, err := f.s.AuthenticateConnectorToken(t.Context(), issued.AccessToken, connectorTestResource)
	if err != nil || strings.Join(identity.Scopes, " ") != "iris.read offline_access" {
		t.Fatal("a token still reports sending", identity.Scopes, err)
	}
	f.sendRefused(t, p, f.mail("x"), "insufficient_scope")
	refreshed, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(issued.RefreshToken))
	if err != nil || refreshed.Scope != "iris.read offline_access" {
		t.Fatal("a refresh gave sending", refreshed.Scope, err)
	}
	exchanged, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, code)
	if err != nil || exchanged.Scope != "iris.read" {
		t.Fatal("a pending code gave sending", exchanged.Scope, err)
	}
}

func TestConnectorSendTellsAHiddenAgentFromNoneNothing(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	hidden := call(t, f.s, "sessions", Request{Client: "codex", Host: "host", Cwd: "/other", Worktree: "/other", RemoteURL: "https://example.com/team/hidden.git", RootCommit: "hidden", SessionID: "hidden", Source: "hook"})
	refusal := func(to string) string {
		r := f.mail("x")
		r.To = []string{to}
		_, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", r)
		consoleError(t, err, "not_found")
		return err.Error()
	}
	if known, unknown := refusal(hidden["agent"].(map[string]any)["id"].(string)), refusal("ag_unknown"); known != unknown {
		t.Fatalf("a hidden agent answers %q and no agent %q", known, unknown)
	}
}

func TestConnectorPastItsLimitLeavesThePersonTheirs(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	for i := range connectorSendLimit {
		f.send(t, p, f.mail(fmt.Sprint(i)))
	}
	for i := range crossLimit {
		f.sendRefused(t, p, f.mail(fmt.Sprint("refused ", i)), "rate_limited")
	}
	r := f.mail("typed by hand")
	r.Key = "console"
	consoleCall(t, f.s, f.person, "ui_messages", r)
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
	p, others := f.sender(t, 1), []Principal{f.anotherAssistant(t).sender(t, 2), f.writer(t, 3).sender(t, 3), f.twinSender(t, 4)}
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
	for _, other := range others {
		f.send(t, other, f.mail("from another grant"))
	}
	f.clock.advance(time.Minute)
	f.send(t, p, f.mail("one too many"))
}

func TestApprovingWithoutSendLeavesTheScopeOut(t *testing.T) {
	f := newConnectorFixture(t)
	approved, err := f.s.ApproveConnectorRequestWithout(t.Context(), connectorTestResource, f.person, f.request(t, connectorSendScopes+" offline_access", 1), []string{ConnectorScopeSend})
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

func TestConnectorSendFailsWhenItsRetryRecordCannotBeRead(t *testing.T) {
	f := newConnectorFixture(t)
	p := f.sender(t, 1)
	if _, err := f.s.db.Exec("ALTER TABLE ConsoleOperation RENAME TO Gone"); err != nil {
		t.Fatal(err)
	}
	// Taking the failure for a first call could send the message twice.
	if _, err := f.s.CallAuthorized(t.Context(), p, "ui_messages", f.mail("x")); err == nil {
		t.Fatal("sent without knowing whether it is a retry")
	}
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM Message"); n != 0 {
		t.Fatal("messages", n)
	}
}

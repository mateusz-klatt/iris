package store

import (
	"errors"
	"reflect"
	"sync"
	"testing"
	"time"
)

// personal is the same person with a client they registered themselves (ADR 050).
func (f *connectorFixture) personal(t *testing.T) *connectorFixture {
	t.Helper()
	client, secret, err := f.s.AddOwnConnectorClient(t.Context(), f.person, f.current(t), "My assistant", connectorTestRedirect, ConnectorSecretPost)
	if err != nil {
		t.Fatal(err)
	}
	own := *f
	own.client, own.auth = client, ConnectorClientAuth{ID: client.ID, Secret: secret, Method: ConnectorSecretPost}
	return &own
}

// audited counts the account's own entries of one action in the audit trail.
func (f *connectorFixture) audited(t *testing.T, action string) int {
	t.Helper()
	return rowCount(t, f.s, "SELECT COUNT(*) FROM ConsoleAction WHERE action=? AND actor_kind='account' AND actor_account_id=?2 AND target_account_id=?2", action, f.account.ID)
}

func TestAPersonRegistersListsAndRemovesTheirOwnClient(t *testing.T) {
	f := newConnectorFixture(t)
	own := f.personal(t)
	want := ConnectorClient{ID: own.client.ID, OwnerAccountID: f.account.ID, Name: "My assistant", AuthMethod: ConnectorSecretPost,
		RedirectURIs: []string{connectorTestRedirect}, CreatedMS: f.clock.Now().UnixMilli()}
	if !reflect.DeepEqual(own.client, want) {
		t.Fatalf("registered %+v, want %+v", own.client, want)
	}
	tokens := own.tokens(t, "iris.read offline_access", 1)
	identity, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	if err != nil || identity.Account.ID != f.account.ID || identity.ClientID != own.client.ID {
		t.Fatalf("the personal client acts as %+v: %v", identity, err)
	}
	if tokens, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, own.auth, own.refresh(tokens.RefreshToken)); err != nil {
		t.Fatal(err)
	}
	want.Grants = 1
	listed, err := f.s.OwnConnectorClients(t.Context(), f.person)
	if err != nil || !reflect.DeepEqual(listed, []ConnectorClient{want}) {
		t.Fatalf("the person's list is %+v, want only %+v: %v", listed, want, err)
	}
	// The hub's owner sees it beside the shared client, and whose it is.
	all, err := f.s.ListConnectorClients(t.Context())
	if err != nil || len(all) != 2 || all[0].ID == all[1].ID {
		t.Fatalf("the hub's owner sees %+v: %v", all, err)
	}
	for _, client := range all {
		if owner := map[string]string{f.client.ID: "", own.client.ID: f.account.ID}[client.ID]; client.OwnerAccountID != owner {
			t.Errorf("the hub's owner sees client %q as %q's, want %q", client.Name, client.OwnerAccountID, owner)
		}
	}

	f.clock.advance(time.Minute)
	if err = f.s.RemoveOwnConnectorClient(t.Context(), f.person, own.client.ID); err != nil {
		t.Fatal(err)
	}
	if left, err := f.s.OwnConnectorClients(t.Context(), f.person); err != nil || left == nil || len(left) != 0 {
		t.Fatalf("after the removal the person's list is %#v: %v", left, err)
	}
	own.gone(t, tokens)
	if f.audited(t, "connector_client_add") != 1 || f.audited(t, "connector_client_remove") != 1 {
		t.Fatal("the registration and the removal are not each audited once")
	}
}

// gone checks that a removed client left no grant and no way in, and that its removal persisted the
// connector clock, from which the next start resumes.
func (f *connectorFixture) gone(t *testing.T, tokens ConnectorTokens) {
	t.Helper()
	if f.s.ConnectorTokenCandidate(tokens.AccessToken, connectorTestResource) != "" {
		t.Error("admission still knows a token of the removed client")
	}
	_, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_client")
	if n := rowCount(t, f.s, `SELECT (SELECT COUNT(*) FROM ConnectorGrant)+(SELECT COUNT(*) FROM ConnectorRefresh)
 +(SELECT COUNT(*) FROM ConnectorCode)+(SELECT COUNT(*) FROM ConnectorAccessHistory)`); n != 0 {
		t.Errorf("the removal kept %d credentials", n)
	}
	if floor, now := rowCount(t, f.s, "SELECT floor_ms FROM ConnectorRequestExpiry"), int(f.clock.Now().UnixMilli()); floor != now {
		t.Errorf("the removal persisted the connector clock at %d, want %d", floor, now)
	}
}

// The hub's owner can remove anyone's client, and that ends its connections in the same way.
func TestTheHubsOwnerRemovesAPersonalClient(t *testing.T) {
	own := newConnectorFixture(t).personal(t)
	tokens := own.tokens(t, "iris.read offline_access", 1)
	own.clock.advance(time.Minute)
	if err := own.s.RemoveConnectorClient(t.Context(), own.client.ID); err != nil {
		t.Fatal(err)
	}
	own.gone(t, tokens)
	if listed, err := own.s.OwnConnectorClients(t.Context(), own.person); err != nil || len(listed) != 0 {
		t.Fatalf("the person still lists %+v: %v", listed, err)
	}
}

// To everyone else, an operator included, a personal client does not exist. Nothing they try with
// its owner's consent link shows whose it is, leaves a trace or uses the link up.
func TestAPersonalClientIsUnknownToEveryoneElse(t *testing.T) {
	for _, role := range []string{"member", "operator"} {
		t.Run(role, func(t *testing.T) {
			f := newConnectorFixture(t)
			own := f.personal(t)
			stranger := issueTestSession(t, f.s, newSessionAccount(t, f.s, "stranger", role), 9)
			request := own.request(t, "iris.read offline_access", 1)
			before := databaseState(t, f.s)
			var consent ConnectorConsent
			var redirect ConnectorRedirect
			for name, try := range map[string]func() error{
				"consent": func() (err error) {
					consent, err = f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, stranger, request)
					return err
				},
				"approve": func() (err error) {
					redirect, err = f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, stranger, request)
					return err
				},
				"approve without sending": func() (err error) {
					redirect, err = f.s.ApproveConnectorRequestWithout(t.Context(), connectorTestResource, stranger, request, []string{ConnectorScopeSend})
					return err
				},
				"deny": func() (err error) {
					redirect, err = f.s.DenyConnectorRequest(t.Context(), connectorTestResource, stranger, request)
					return err
				},
			} {
				err := try()
				consoleError(t, err, "not_found")
				// The answer is the one an invented link gets.
				if err.Error() != "unknown or expired connector request" || !reflect.DeepEqual(consent, ConnectorConsent{}) || redirect != (ConnectorRedirect{}) {
					t.Errorf("%s: a stranger learns %q, %+v, %+v", name, err, consent, redirect)
				}
			}
			consoleError(t, f.s.RemoveOwnConnectorClient(t.Context(), stranger, own.client.ID), "not_found")
			if listed, err := f.s.OwnConnectorClients(t.Context(), stranger); err != nil || len(listed) != 0 {
				t.Errorf("a stranger lists %+v: %v", listed, err)
			}
			if databaseState(t, f.s) != before {
				t.Fatal("a refused stranger changed the database")
			}
			if _, err := f.s.ApproveConnectorRequest(t.Context(), connectorTestResource, f.person, request); err != nil {
				t.Fatal("the owner can no longer use their own link", err)
			}
		})
	}
}

// Consent makes a grant of a personal client for its owner only. Should a row in the database say
// otherwise, no credential of that grant works, and the restore check does not count it.
func TestAGrantOfAPersonalClientForAnotherAccountNeverActs(t *testing.T) {
	own := newConnectorFixture(t).personal(t)
	tokens := own.tokens(t, "iris.read offline_access", 1)
	exchange := own.code(t, "iris.read", 2)
	stranger := newSessionAccount(t, own.s, "stranger", "member")
	give := func(account ConsoleAccount) {
		t.Helper()
		if _, err := own.s.db.Exec("UPDATE ConnectorGrant SET account_id=?", account.ID); err != nil {
			t.Fatal(err)
		}
	}
	live := func(want int) {
		t.Helper()
		if n, err := CountCopiedConnectorGrants(t.Context(), own.s.readDB, own.clock.Now()); err != nil || n != want {
			t.Fatalf("the restore check counts %d live grants, want %d: %v", n, want, err)
		}
	}
	live(2)
	give(stranger)
	live(0)
	_, err := own.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
	consoleError(t, err, "unauthorized")
	_, err = own.s.CallAuthorized(t.Context(), ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource), "ui_overview", Request{})
	consoleError(t, err, "unauthorized")
	_, err = own.s.RefreshConnectorToken(t.Context(), connectorTestResource, own.auth, own.refresh(tokens.RefreshToken))
	consoleError(t, err, "invalid_grant")
	_, err = own.s.ExchangeConnectorCode(t.Context(), connectorTestResource, own.auth, exchange)
	consoleError(t, err, "invalid_grant")
	own.rollBack(t, 0)
	if own.s.ConnectorTokenCandidate(tokens.AccessToken, connectorTestResource) != "" {
		t.Fatal("a start admitted the token of another account's grant")
	}

	// The refusals changed nothing: with the owner's account back, every credential works.
	give(own.account)
	live(2)
	own.rollBack(t, 0)
	if own.s.ConnectorTokenCandidate(tokens.AccessToken, connectorTestResource) == "" {
		t.Fatal("a start did not admit the owner's token")
	}
	if _, err = own.s.RefreshConnectorToken(t.Context(), connectorTestResource, own.auth, own.refresh(tokens.RefreshToken)); err != nil {
		t.Fatal(err)
	}
	if _, err = own.s.ExchangeConnectorCode(t.Context(), connectorTestResource, own.auth, exchange); err != nil {
		t.Fatal(err)
	}
}

// Personal clients change nothing for the ones the hub's owner registers.
func TestSharedClientsStayOpenToEveryPerson(t *testing.T) {
	f := newConnectorFixture(t)
	for n, person := range []*connectorFixture{f, f.anotherPerson(t, 1)} {
		person.personal(t)
		tokens := person.tokens(t, "iris.read", byte(n+1))
		if identity, err := f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource); err != nil || identity.Account.ID != person.account.ID {
			t.Fatalf("the shared client acts as %+v for %s: %v", identity, person.account.Username, err)
		}
		listed, err := f.s.OwnConnectorClients(t.Context(), person.person)
		if err != nil || len(listed) != 1 || listed[0].ID == f.client.ID {
			t.Fatalf("%s lists %+v as their own: %v", person.account.Username, listed, err)
		}
		consoleError(t, f.s.RemoveOwnConnectorClient(t.Context(), person.person, f.client.ID), "not_found")
	}
	if connectorRows(t, f.s, "ConnectorGrant") != 2 {
		t.Fatal("a person ended the shared client's connections")
	}
}

// A person without console access has no use of their clients anywhere, and gets them back, without
// the old connections, with the access.
func TestAPersonalClientStopsWithItsOwnersAccess(t *testing.T) {
	for name, tc := range map[string]struct {
		role     string
		disabled bool
	}{"disabled": {"member", true}, "no role": {"none", false}} {
		t.Run(name, func(t *testing.T) {
			f := newConnectorFixture(t)
			own := f.personal(t)
			tokens := own.tokens(t, "iris.read offline_access", 1)
			request := own.request(t, "iris.read", 2)
			verified := f.current(t)
			stranger := f.anotherPerson(t, 1)
			access := func(role string, disabled bool) {
				t.Helper()
				if _, err := f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, f.current(t).EditRevision, role, disabled, nil); err != nil {
					t.Fatal(err)
				}
			}
			access(tc.role, tc.disabled)

			_, _, err := f.s.AddOwnConnectorClient(t.Context(), f.person, verified, "Another", connectorTestRedirect, ConnectorSecretBasic)
			consoleError(t, err, "unauthorized")
			_, err = f.s.OwnConnectorClients(t.Context(), f.person)
			consoleError(t, err, "unauthorized")
			consoleError(t, f.s.RemoveOwnConnectorClient(t.Context(), f.person, own.client.ID), "unauthorized")

			consoleError(t, f.s.CheckConnectorRedirect(t.Context(), own.client.ID, connectorTestRedirect), "invalid_client")
			_, err = f.s.RequestConnectorAuthorization(t.Context(), connectorTestResource, own.authorization("iris.read", 3))
			consoleError(t, err, "invalid_client")
			_, err = f.s.ConnectorConsentRequest(t.Context(), connectorTestResource, stranger.person, request)
			consoleError(t, err, "invalid_client")
			// These would answer invalid_grant, or nothing at all, if only the grants had ended.
			_, err = f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, own.auth, ConnectorExchange{Code: "any"})
			consoleError(t, err, "invalid_client")
			_, err = f.s.RefreshConnectorToken(t.Context(), connectorTestResource, own.auth, own.refresh(tokens.RefreshToken))
			consoleError(t, err, "invalid_client")
			consoleError(t, f.s.RevokeConnectorToken(t.Context(), own.auth, tokens.RefreshToken), "invalid_client")
			_, err = f.s.AuthenticateConnectorToken(t.Context(), tokens.AccessToken, connectorTestResource)
			consoleError(t, err, "unauthorized")
			if listed, err := f.s.ListConnectorClients(t.Context()); err != nil || len(listed) != 2 {
				t.Fatalf("the hub's owner sees %+v: %v", listed, err)
			}

			access("member", false)
			own.person = issueTestSession(t, f.s, f.current(t), 2)
			own.revoked(t, tokens)
			own.tokens(t, "iris.read", 4)
		})
	}
}

func TestAPersonRegistersALimitedNumberOfClients(t *testing.T) {
	f := newConnectorFixture(t)
	add := func() (string, error) {
		client, secret, err := f.s.AddOwnConnectorClient(t.Context(), f.person, f.account, "Mine", connectorTestRedirect, ConnectorSecretBasic)
		if err != nil && (client.ID != "" || secret != "") {
			t.Errorf("a refused registration returned %+v and a secret of %d bytes", client, len(secret))
		}
		return client.ID, err
	}
	full := func(err error) {
		t.Helper()
		consoleError(t, err, "conflict")
		var domain *Error
		if errors.As(err, &domain); !reflect.DeepEqual(domain.Details, map[string]any{"limit": "connector_client_limit"}) {
			t.Fatalf("the refusal carries %+v", domain.Details)
		}
	}
	// Requests that arrive together cannot pass the limit together.
	ids, errs := make([]string, MaxOwnConnectorClients+3), make([]error, MaxOwnConnectorClients+3)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() { ids[i], errs[i] = add() })
	}
	wg.Wait()
	registered := ""
	refused := 0
	for i, err := range errs {
		if err == nil {
			registered = ids[i]
			continue
		}
		full(err)
		refused++
	}
	if refused != 3 || rowCount(t, f.s, "SELECT COUNT(*) FROM ConnectorClient WHERE owner_account_id=?", f.account.ID) != MaxOwnConnectorClients {
		t.Fatalf("%d of %d registrations were refused", refused, len(ids))
	}
	if f.audited(t, "connector_client_add") != MaxOwnConnectorClients {
		t.Fatal("a refused registration was audited")
	}
	// Neither another person nor the hub's owner is held to this person's limit.
	f.anotherPerson(t, 1).personal(t)
	f.anotherAssistant(t)
	if err := f.s.RemoveOwnConnectorClient(t.Context(), f.person, registered); err != nil {
		t.Fatal(err)
	}
	if _, err := add(); err != nil {
		t.Fatal("a removed client still counts", err)
	}
	_, err := add()
	full(err)
}

// The registration belongs to the account whose password was just verified, as it was then.
func TestRegisteringAClientRechecksTheVerifiedAccount(t *testing.T) {
	f := newConnectorFixture(t)
	verified := f.current(t)
	tokens := f.tokens(t, "iris.read", 1)
	try := func(p Principal, before ConsoleAccount, code string) {
		t.Helper()
		_, secret, err := f.s.AddOwnConnectorClient(t.Context(), p, before, "Mine", connectorTestRedirect, ConnectorSecretBasic)
		consoleError(t, err, code)
		if secret != "" {
			t.Fatal("a refused registration returned a secret")
		}
	}
	try(f.person, newSessionAccount(t, f.s, "someone else", "operator"), "forbidden")
	try(ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource), verified, "unauthorized")
	try(Principal{}, verified, "unauthorized")
	if err := f.s.ChangeConsolePassword(t.Context(), f.person, verified, consoleOtherArgonTestHash); err != nil {
		t.Fatal(err)
	}
	try(f.person, verified, "unauthorized")
	try(issueTestSession(t, f.s, f.current(t), 2), verified, "unauthorized")
	if connectorRows(t, f.s, "ConnectorClient") != 1 || f.audited(t, "connector_client_add") != 0 {
		t.Fatal("a refused registration left a client or an audit entry")
	}
}

// A form marks the field that the refusal names, whoever registers the client.
func TestAClientRefusalNamesItsField(t *testing.T) {
	f := newConnectorFixture(t)
	for _, tc := range []struct{ name, redirect, method, field string }{
		{"", connectorTestRedirect, ConnectorSecretBasic, "name"},
		{"Claude\u202e", connectorTestRedirect, ConnectorSecretBasic, "name"},
		{"Claude", "http://example.com/cb", ConnectorSecretBasic, "redirect_uri"},
		{"Claude", "https://example.com/cb?state=1", ConnectorSecretBasic, "redirect_uri"},
		{"Claude", "", ConnectorSecretBasic, "redirect_uri"},
		// A terminal could obey the first, and the second reorders the text around it.
		{"Claude", "https://example.com/\u009b2J", ConnectorSecretBasic, "redirect_uri"},
		{"Claude", "https://example.com/\u202ecb", ConnectorSecretBasic, "redirect_uri"},
		{"Claude", connectorTestRedirect, "private_key_jwt", "auth_method"},
	} {
		_, _, own := f.s.AddOwnConnectorClient(t.Context(), f.person, f.account, tc.name, tc.redirect, tc.method)
		_, _, shared := f.s.AddConnectorClient(t.Context(), tc.name, []string{tc.redirect}, tc.method)
		for _, err := range []error{own, shared} {
			consoleError(t, err, "bad_request")
			var domain *Error
			if errors.As(err, &domain); !reflect.DeepEqual(domain.Details, map[string]any{"field": tc.field}) {
				t.Errorf("%q, %q, %q: the refusal carries %+v, want field %s", tc.name, tc.redirect, tc.method, domain.Details, tc.field)
			}
		}
	}
	// Only the hub's owner may leave the method out: the console always sends one.
	_, _, err := f.s.AddOwnConnectorClient(t.Context(), f.person, f.account, "Claude", connectorTestRedirect, "")
	consoleError(t, err, "bad_request")
	if connectorRows(t, f.s, "ConnectorClient") != 1 {
		t.Fatal("a refused client was stored")
	}
}

// Clients from before the upgrade stay shared, with their connections.
func TestConnectorOwnerMigrationKeepsClientsShared(t *testing.T) {
	f := newConnectorFixture(t)
	tokens := f.tokens(t, "iris.read offline_access", 1)
	if _, err := f.s.db.Exec(removeDuplicateCopySchema + removeHostTokenOwnerSchema + removeConnectorOwnerSchema + "PRAGMA user_version=44"); err != nil {
		t.Fatal(err)
	}
	// restore-check reads a copy as it is, before any upgrade adds the column.
	if n, err := CountCopiedConnectorGrants(t.Context(), f.s.readDB, f.clock.Now()); err != nil || n != 1 {
		t.Fatalf("restore-check counts %d live grants in the copy from schema 44: %v", n, err)
	}
	f.rollBack(t, 0)
	if listed, err := f.s.ListConnectorClients(t.Context()); err != nil || len(listed) != 1 || listed[0].OwnerAccountID != "" || listed[0].Grants != 1 {
		t.Fatalf("the upgraded hub lists %+v: %v", listed, err)
	}
	if _, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken)); err != nil {
		t.Fatal("the upgrade ended a connection", err)
	}
	f.anotherPerson(t, 1).tokens(t, "iris.read", 2)
	// A client can only belong to an account that exists.
	if _, err := f.s.db.Exec("UPDATE ConnectorClient SET owner_account_id='ca_missing'"); err == nil {
		t.Fatal("a client was given to an unknown account")
	}
}

// A restored copy keeps a personal client, and keeps it personal.
func TestARestoreKeepsAPersonalClientItsOwners(t *testing.T) {
	own := newConnectorFixture(t).personal(t)
	tokens := own.tokens(t, "iris.read offline_access", 1)
	if err := own.s.Close(); err != nil {
		t.Fatal(err)
	}
	own.s.lock = nil
	if err := MarkRestored(t.Context(), own.file, own.clock.Now()); err != nil {
		t.Fatal(err)
	}
	restored, err := Open(own.file, own.clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	own.s = restored
	own.revoked(t, tokens)
	own.person = issueTestSession(t, restored, own.account, 2)
	stranger := own.anotherPerson(t, 1)
	request := own.request(t, "iris.read", 2)
	_, err = restored.ApproveConnectorRequest(t.Context(), connectorTestResource, stranger.person, request)
	consoleError(t, err, "not_found")
	if _, err = restored.ApproveConnectorRequest(t.Context(), connectorTestResource, own.person, request); err != nil {
		t.Fatal(err)
	}
}

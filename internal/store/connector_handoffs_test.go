package store

import (
	"strings"
	"testing"
	"time"
)

const connectorHandoffScopes = "iris.read iris.handoffs.read iris.handoffs.update offline_access"

func TestConnectorHandoffRefreshCannotAddConsent(t *testing.T) {
	for _, tc := range []struct {
		name    string
		without []string
		want    string
	}{
		{"declines both", []string{ConnectorScopeHandoffsRead}, "iris.read offline_access"},
		{"read consent only", []string{ConnectorScopeHandoffsUpdate}, "iris.read iris.handoffs.read offline_access"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConnectorFixture(t)
			f.s.EnableConnectorHandoffs(true)
			approved, err := f.s.ApproveConnectorRequestWithout(t.Context(), connectorTestResource, f.person, f.request(t, connectorHandoffScopes, 1), tc.without)
			if err != nil {
				t.Fatal(err)
			}
			verifier, _ := pkcePair(1)
			tokens, err := f.s.ExchangeConnectorCode(t.Context(), connectorTestResource, f.auth, ConnectorExchange{
				Code: approved.Code, CodeVerifier: verifier, RedirectURI: connectorTestRedirect, Resource: connectorTestResource,
			})
			if err != nil || tokens.Scope != tc.want {
				t.Fatalf("scope %q, want %q, err %v", tokens.Scope, tc.want, err)
			}
			for _, scope := range []string{"iris.read iris.handoffs.update offline_access", connectorHandoffScopes} {
				request := f.refresh(tokens.RefreshToken)
				request.Scope = scope
				_, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, request)
				consoleError(t, err, "invalid_scope")
			}
			refreshed, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(tokens.RefreshToken))
			if err != nil || refreshed.Scope != tc.want {
				t.Fatalf("refresh after new scopes enabled: scope %q, want %q, err %v", refreshed.Scope, tc.want, err)
			}
		})
	}
}

func TestConnectorHandoffEffectiveScopesFollowSwitches(t *testing.T) {
	f := newConnectorFixture(t)
	f.s.EnableConnectorHandoffs(true)
	full := f.tokens(t, connectorHandoffScopes, 1)
	if full.Scope != connectorHandoffScopes {
		t.Fatalf("initial scope = %q", full.Scope)
	}

	f.s = restart(t, f.s, f.file, f.clock)
	assertAccess := func(token, want string) {
		t.Helper()
		identity, err := f.s.AuthenticateConnectorToken(t.Context(), token, connectorTestResource)
		if got := strings.Join(identity.Scopes, " "); err != nil || got != want {
			t.Fatalf("effective scope = %q, want %q, err %v", got, want, err)
		}
	}
	const base = "iris.read offline_access"
	const read = "iris.read iris.handoffs.read offline_access"
	assertAccess(full.AccessToken, base)
	f.s.EnableConnectorHandoffs(false)
	assertAccess(full.AccessToken, read)

	reduced, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(full.RefreshToken))
	if err != nil || reduced.Scope != read {
		t.Fatalf("refresh with updates off: scope %q, err %v", reduced.Scope, err)
	}
	f.s.EnableConnectorHandoffs(true)
	assertAccess(reduced.AccessToken, read)
	f.clock.advance(6 * time.Minute)
	restored, err := f.s.RefreshConnectorToken(t.Context(), connectorTestResource, f.auth, f.refresh(reduced.RefreshToken))
	if err != nil || restored.Scope != connectorHandoffScopes {
		t.Fatalf("refresh after re-enabling: scope %q, err %v", restored.Scope, err)
	}
	assertAccess(restored.AccessToken, connectorHandoffScopes)
}

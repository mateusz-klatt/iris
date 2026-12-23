package store

import (
	"encoding/base64"
	"errors"
	"reflect"
	"regexp"
	"sync"
	"testing"
	"time"
)

// enroll asks for a code for a computer of the person's.
func (f *connectorFixture) enroll(t *testing.T, label string) (HostEnrollment, string) {
	t.Helper()
	e, code, err := f.s.CreateHostEnrollment(t.Context(), f.person, f.current(t), label)
	if err != nil {
		t.Fatal(err)
	}
	return e, code
}

// computer adds a computer of the person's and returns its token.
func (f *connectorFixture) computer(t *testing.T, label string) (host, token string) {
	t.Helper()
	_, code := f.enroll(t, label)
	host, token, err := f.s.RedeemHostEnrollment(t.Context(), code)
	if err != nil {
		t.Fatal(err)
	}
	return host, token
}

// hosts is the person's own list.
func (f *connectorFixture) hosts(t *testing.T) ([]OwnHost, []HostEnrollment) {
	t.Helper()
	hosts, pending, err := f.s.OwnHosts(t.Context(), f.person)
	if err != nil || hosts == nil || pending == nil {
		t.Fatalf("the person lists %#v and %#v: %v", hosts, pending, err)
	}
	return hosts, pending
}

// refusedCode checks that a code gets the one answer that every code without a use gets.
func (f *connectorFixture) refusedCode(t *testing.T, name, code string) {
	t.Helper()
	host, token, err := f.s.RedeemHostEnrollment(t.Context(), code)
	want := &Error{Code: "unauthorized", Message: "unknown or expired enrollment code", Details: map[string]any{}}
	if !reflect.DeepEqual(err, error(want)) || host != "" || token != "" {
		t.Fatalf("%s: the computer gets host %q, a token of %d bytes and %v", name, host, len(token), err)
	}
}

func hostPrincipal(token string) Principal {
	return Principal{Kind: HostPrincipal, CredentialDigest: connectorDigest(token)}
}

func TestAPersonAddsListsAndRemovesTheirOwnComputer(t *testing.T) {
	f := newConnectorFixture(t)
	e, code := f.enroll(t, "MacBook")
	made := f.clock.Now().UnixMilli()
	if want := (HostEnrollment{ID: e.ID, HostID: e.HostID, Label: "MacBook", CreatedMS: made, ExpiresMS: made + 5*60*1000}); e != want {
		t.Fatalf("the person gets %+v, want %+v", e, want)
	}
	if raw, err := base64.RawURLEncoding.DecodeString(code); err != nil || len(raw) != 32 {
		t.Fatalf("the code has %d bytes: %v", len(raw), err)
	}
	if !regexp.MustCompile(`^he_[0-9a-f]{32}$`).MatchString(e.ID) || !regexp.MustCompile(`^h_[0-9a-f]{16}$`).MatchString(e.HostID) {
		t.Fatalf("the hub chose the names %q and %q", e.ID, e.HostID)
	}
	if hosts, pending := f.hosts(t); len(hosts) != 0 || !reflect.DeepEqual(pending, []HostEnrollment{e}) {
		t.Fatalf("before a computer uses the code the person lists %+v and %+v", hosts, pending)
	}

	f.clock.advance(time.Minute)
	host, token, err := f.s.RedeemHostEnrollment(t.Context(), code)
	if err != nil || host != e.HostID {
		t.Fatalf("the computer gets the host ID %q, want %q: %v", host, e.HostID, err)
	}
	name, err := f.s.LookupToken(t.Context(), token)
	if err != nil || !regexp.MustCompile(`^ht_[0-9a-f]{16}$`).MatchString(name) {
		t.Fatalf("the computer's token is called %q: %v", name, err)
	}
	want := OwnHost{Name: name, Label: "MacBook", HostID: host, CreatedMS: f.clock.Now().UnixMilli()}
	if hosts, pending := f.hosts(t); !reflect.DeepEqual(hosts, []OwnHost{want}) || len(pending) != 0 {
		t.Fatalf("the person lists %+v and %+v, want only %+v", hosts, pending, want)
	}
	// The token acts for this one computer, where its owner may write.
	f.clock.advance(time.Minute)
	if _, err = f.s.AuthenticateToken(t.Context(), token); err != nil {
		t.Fatal(err)
	}
	registration := Request{Client: "codex", Host: host, Cwd: "/work", Worktree: "/work", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: "mine", Source: "hook"}
	if out := machineTestCall(t, f.s, hostPrincipal(token), "sessions", registration); out["repository_id"] != f.repo {
		t.Fatalf("the computer registered in %v, want %s", out["repository_id"], f.repo)
	}
	registration.Host = "another"
	_, err = f.s.CallAuthorized(t.Context(), hostPrincipal(token), "sessions", registration)
	machineTestError(t, err, "unauthorized", "host_mismatch")
	used := f.clock.Now().UnixMilli()
	want.LastUsedMS, want.Requests = &used, 1
	if hosts, _ := f.hosts(t); !reflect.DeepEqual(hosts, []OwnHost{want}) {
		t.Fatalf("after its first request the person lists %+v, want %+v", hosts, want)
	}

	digest, err := f.s.RevokeOwnHost(t.Context(), f.person, name)
	if err != nil || digest != base64.RawURLEncoding.EncodeToString(connectorDigest(token)) {
		t.Fatalf("the removal names the token by %q: %v", digest, err)
	}
	if f.s.TokenActive(t.Context(), digest) {
		t.Fatal("the removed computer's token still works")
	}
	if hosts, pending := f.hosts(t); len(hosts) != 0 || len(pending) != 0 {
		t.Fatalf("after the removal the person lists %+v and %+v", hosts, pending)
	}
	for _, action := range []string{"host_enroll_create", "host_enroll_complete", "host_revoke"} {
		if n := f.audited(t, action); n != 1 {
			t.Errorf("%s was audited %d times", action, n)
		}
	}
}

// Whatever is wrong with a code, the computer gets the same answer, and nothing else happens.
func TestACodeThatDoesNotWorkGetsOneAnswer(t *testing.T) {
	for name, spoil := range map[string]func(t *testing.T, f *connectorFixture, e HostEnrollment, code string){
		"used": func(t *testing.T, f *connectorFixture, _ HostEnrollment, code string) {
			if _, _, err := f.s.RedeemHostEnrollment(t.Context(), code); err != nil {
				t.Fatal(err)
			}
		},
		"expired": func(_ *testing.T, f *connectorFixture, _ HostEnrollment, _ string) {
			f.clock.advance(HostEnrollmentLifetime)
		},
		"cancelled": func(t *testing.T, f *connectorFixture, e HostEnrollment, _ string) {
			if err := f.s.CancelHostEnrollment(t.Context(), f.person, e.ID); err != nil {
				t.Fatal(err)
			}
		},
		"account disabled": func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) {
			if _, err := f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, f.current(t).EditRevision, "member", true, nil); err != nil {
				t.Fatal(err)
			}
		},
		// The next two change only the account, so the code is still there for the redemption to refuse.
		"account disabled outside the console": func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) {
			retentionWrite(t, f.s, "UPDATE ConsoleAccount SET disabled=1 WHERE id=?", f.account.ID)
		},
		"account without a role": func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) {
			retentionWrite(t, f.s, "UPDATE ConsoleAccount SET role='none',disabled=1 WHERE id=?", f.account.ID)
		},
		"password changed": func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) {
			if err := f.s.ChangeConsolePassword(t.Context(), f.person, f.current(t), consoleOtherArgonTestHash); err != nil {
				t.Fatal(err)
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConnectorFixture(t)
			e, code := f.enroll(t, "Laptop")
			spoil(t, f, e, code)
			tokens, before := rowCount(t, f.s, "SELECT COUNT(*) FROM HostToken"), databaseState(t, f.s)
			f.refusedCode(t, name, code)
			f.refusedCode(t, "a code that never existed", "never issued")
			f.refusedCode(t, "no code", "")
			if databaseState(t, f.s) != before || rowCount(t, f.s, "SELECT COUNT(*) FROM HostToken") != tokens {
				t.Fatal("a refused code changed the database")
			}
		})
	}
}

func TestAPersonAddsALimitedNumberOfComputers(t *testing.T) {
	f := newConnectorFixture(t)
	add := func() (string, string, error) {
		e, code, err := f.s.CreateHostEnrollment(t.Context(), f.person, f.account, "Mine")
		if err != nil && (e != HostEnrollment{} || code != "") {
			t.Errorf("a refused code came back as %+v and %d bytes", e, len(code))
		}
		return e.ID, code, err
	}
	full := func(err error) {
		t.Helper()
		consoleError(t, err, "conflict")
		var domain *Error
		if errors.As(err, &domain); !reflect.DeepEqual(domain.Details, map[string]any{"limit": "host_token_limit"}) {
			t.Fatalf("the refusal carries %+v", domain.Details)
		}
	}
	// Requests that arrive together cannot pass the limit together.
	const asked = MaxOwnHostTokens + 3
	ids, codes, errs := make([]string, asked), make([]string, asked), make([]error, asked)
	var wg sync.WaitGroup
	for i := range ids {
		wg.Go(func() { ids[i], codes[i], errs[i] = add() })
	}
	wg.Wait()
	var made []int
	for i, err := range errs {
		if err != nil {
			full(err)
			continue
		}
		made = append(made, i)
	}
	if len(made) != MaxOwnHostTokens || f.audited(t, "host_enroll_create") != MaxOwnHostTokens {
		t.Fatalf("%d of %d codes were made, and %d audited", len(made), asked, f.audited(t, "host_enroll_create"))
	}
	// A computer takes the place of its code.
	for _, i := range made[:3] {
		if _, _, err := f.s.RedeemHostEnrollment(t.Context(), codes[i]); err != nil {
			t.Fatal(err)
		}
	}
	refill := func(by string) {
		t.Helper()
		if _, _, err := add(); err != nil {
			t.Fatalf("%s frees no place: %v", by, err)
		}
		_, _, err := add()
		full(err)
	}
	_, _, err := add()
	full(err)
	if err := f.s.CancelHostEnrollment(t.Context(), f.person, ids[made[9]]); err != nil {
		t.Fatal(err)
	}
	refill("a cancelled code")
	hosts, _ := f.hosts(t)
	if _, err := f.s.RevokeOwnHost(t.Context(), f.person, hosts[0].Name); err != nil {
		t.Fatal(err)
	}
	refill("a removed computer")
	if _, err := f.s.RevokeToken(t.Context(), hosts[1].Name); err != nil {
		t.Fatal(err)
	}
	refill("a computer that the hub's owner removed")
	// Neither another person's computers nor those of the hub's owner count.
	f.anotherPerson(t, 1).computer(t, "Theirs")
	if _, err := f.s.AddHostToken(t.Context(), "server", "server"); err != nil {
		t.Fatal(err)
	}
	// Expired codes give their places back. The one computer that is left keeps its own.
	f.clock.advance(HostEnrollmentLifetime)
	for range MaxOwnHostTokens - 1 {
		if _, _, err := add(); err != nil {
			t.Fatal("an expired code still counts", err)
		}
	}
	_, _, err = add()
	full(err)
}

// The code belongs to the account whose password was just verified, as it was then.
func TestAddingAComputerRechecksTheVerifiedAccount(t *testing.T) {
	f := newConnectorFixture(t)
	verified := f.current(t)
	try := func(p Principal, before ConsoleAccount, want string) {
		t.Helper()
		e, code, err := f.s.CreateHostEnrollment(t.Context(), p, before, "Mine")
		consoleError(t, err, want)
		if (e != HostEnrollment{}) || code != "" {
			t.Fatalf("a refused person gets %+v and a code of %d bytes", e, len(code))
		}
	}
	try(f.person, newSessionAccount(t, f.s, "someone else", "operator"), "forbidden")
	if err := f.s.ChangeConsolePassword(t.Context(), f.person, verified, consoleOtherArgonTestHash); err != nil {
		t.Fatal(err)
	}
	try(f.person, verified, "unauthorized")
	f.person = issueTestSession(t, f.s, f.current(t), 2)
	try(f.person, verified, "unauthorized")
	verified = f.current(t)
	if _, err := f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, verified.EditRevision, "operator", false, nil); err != nil {
		t.Fatal(err)
	}
	try(f.person, verified, "unauthorized")
	f.person = issueTestSession(t, f.s, f.current(t), 3)
	try(f.person, verified, "unauthorized")
	if rowCount(t, f.s, "SELECT COUNT(*) FROM HostEnrollment") != 0 || f.audited(t, "host_enroll_create") != 0 {
		t.Fatal("a refused person left a code or an audit entry")
	}
	f.enroll(t, "Mine")
}

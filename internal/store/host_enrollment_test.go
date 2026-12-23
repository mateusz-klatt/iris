package store

import (
	"bytes"
	"context"
	"encoding/base64"
	"errors"
	"os"
	"reflect"
	"regexp"
	"strings"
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

// ownComputer is a computer of the person's with its token.
type ownComputer struct{ name, host, token string }

func (c ownComputer) principal() Principal {
	return Principal{Kind: HostPrincipal, CredentialDigest: connectorDigest(c.token)}
}

func (f *connectorFixture) redeem(t *testing.T, code string) ownComputer {
	t.Helper()
	host, token, err := f.s.RedeemHostEnrollment(t.Context(), code)
	if err != nil {
		t.Fatal(err)
	}
	name, err := f.s.LookupToken(t.Context(), token)
	if err != nil {
		t.Fatal("the new token does not work", err)
	}
	return ownComputer{name, host, token}
}

func (f *connectorFixture) addComputer(t *testing.T, label string) ownComputer {
	t.Helper()
	_, code := f.enroll(t, label)
	return f.redeem(t, code)
}

// work has the computer register a session in the person's repository and claim a file there.
func (f *connectorFixture) work(t *testing.T, c ownComputer) Request {
	t.Helper()
	out := machineTestCall(t, f.s, c.principal(), "sessions", Request{Client: "codex", Host: c.host, Cwd: "/work", Worktree: "/work",
		RemoteURL: "https://example.com/team/project.git", RootCommit: "root", SessionID: c.host, Source: "hook"})
	if out["repository_id"] != f.repo {
		t.Fatalf("the computer works in %v, want %s", out["repository_id"], f.repo)
	}
	r := Request{ExecutionID: out["execution_id"].(string), Generation: out["generation"].(int64)}
	machineTestCall(t, f.s, c.principal(), "claim", claimRequest(r, "claim", c.host+".go", "exact"))
	return r
}

// lists checks what the person's own list holds.
func (f *connectorFixture) lists(t *testing.T, hosts []OwnHost, pending []HostEnrollment) {
	t.Helper()
	gotHosts, gotPending, err := f.s.OwnHosts(t.Context(), f.person)
	if err != nil || !reflect.DeepEqual(gotHosts, hosts) || !reflect.DeepEqual(gotPending, pending) {
		t.Fatalf("the person lists %+v and %+v, want %+v and %+v: %v", gotHosts, gotPending, hosts, pending, err)
	}
}

// refused checks that a code gets the one answer that every code which doesn't work gets.
func (f *connectorFixture) refused(t *testing.T, ctx context.Context, name, code string) {
	t.Helper()
	host, token, err := f.s.RedeemHostEnrollment(ctx, code)
	want := &Error{Code: "unauthorized", Message: "unknown or expired enrollment code", Details: map[string]any{"reason": "enrollment_code"}}
	if !reflect.DeepEqual(err, error(want)) || host != "" || token != "" {
		t.Fatalf("%s: the computer gets host %q, a token of %d bytes and %v", name, host, len(token), err)
	}
}

func TestAPersonAddsListsAndRemovesTheirOwnComputer(t *testing.T) {
	for _, role := range []string{"member", "operator"} {
		t.Run(role, func(t *testing.T) {
			f := newConnectorFixture(t)
			if role == "operator" {
				f.account = newSessionAccount(t, f.s, "operator", "operator")
				f.person = issueTestSession(t, f.s, f.account, 2)
			}
			f.lists(t, []OwnHost{}, []HostEnrollment{})
			e, code := f.enroll(t, "MacBook")
			now := f.clock.Now().UnixMilli()
			if want := (HostEnrollment{ID: e.ID, HostID: e.HostID, Label: "MacBook", CreatedMS: now, ExpiresMS: now + 5*60*1000}); e != want {
				t.Fatalf("the person gets %+v, want %+v", e, want)
			}
			if raw, err := base64.RawURLEncoding.DecodeString(code); err != nil || len(raw) != 32 {
				t.Fatalf("the code has %d bytes: %v", len(raw), err)
			}
			f.lists(t, []OwnHost{}, []HostEnrollment{e})

			f.clock.advance(time.Minute)
			c := f.redeem(t, code)
			for name, pattern := range map[string]string{e.ID: `^he_[0-9a-f]{32}$`, e.HostID: `^h_[0-9a-f]{16}$`, c.name: `^ht_[0-9a-f]{16}$`} {
				if !regexp.MustCompile(pattern).MatchString(name) {
					t.Errorf("the hub chose the name %q, want %s", name, pattern)
				}
			}
			if c.host != e.HostID {
				t.Fatalf("the computer gets the host ID %q, want %q", c.host, e.HostID)
			}
			want := OwnHost{Name: c.name, Label: "MacBook", HostID: c.host, CreatedMS: f.clock.Now().UnixMilli()}
			f.lists(t, []OwnHost{want}, []HostEnrollment{})

			f.clock.advance(time.Minute)
			if _, err := f.s.AuthenticateToken(t.Context(), c.token); err != nil {
				t.Fatal(err)
			}
			used := f.clock.Now().UnixMilli()
			want.LastUsedMS, want.Requests = &used, 1
			f.lists(t, []OwnHost{want}, []HostEnrollment{})
			// The token acts for this computer only.
			f.work(t, c)
			_, err := f.s.CallAuthorized(t.Context(), c.principal(), "sessions", Request{Client: "codex", Host: "another", Cwd: "/work", Worktree: "/work", SessionID: "1", Source: "hook"})
			machineTestError(t, err, "unauthorized", "host_mismatch")

			if _, err = f.s.RevokeOwnHost(t.Context(), f.person, c.name); err != nil {
				t.Fatal(err)
			}
			if _, err = f.s.LookupToken(t.Context(), c.token); err == nil {
				t.Fatal("the removed computer's token still works")
			}
			f.lists(t, []OwnHost{}, []HostEnrollment{})
			second, _ := f.enroll(t, "Second thoughts")
			if err = f.s.CancelHostEnrollment(t.Context(), f.person, second.ID); err != nil {
				t.Fatal(err)
			}
			f.lists(t, []OwnHost{}, []HostEnrollment{})
			for action, want := range map[string]int{"host_enroll_create": 2, "host_enroll_complete": 1, "host_revoke": 2} {
				if n := f.audited(t, action); n != want {
					t.Errorf("%s was audited %d times, want %d", action, n, want)
				}
			}
		})
	}
}

func TestAComputerLabelIsShortPlainText(t *testing.T) {
	for _, label := range []string{"a", "MacBook Pro (praca)", "Żółty", "\u05de\u05d7\u05e9\u05d1", strings.Repeat("a", 64), strings.Repeat("ż", 32)} {
		if err := ValidateHostLabel(label); err != nil {
			t.Errorf("refused %q: %v", label, err)
		}
	}
	f := newConnectorFixture(t)
	for _, label := range []string{"", " ", " Laptop", "Laptop ", "\u00a0Laptop", "Lap\ntop", "Lap\x00top", "Lap\x7ftop", "Lap\u009btop", "Lap\xfftop",
		"Laptop\u202e", "\u2066Laptop", "Lap\u200ftop", strings.Repeat("a", 65), strings.Repeat("ż", 32) + "a"} {
		e, code, err := f.s.CreateHostEnrollment(t.Context(), f.person, f.account, label)
		for _, err := range []error{err, ValidateHostLabel(label)} {
			consoleError(t, err, "bad_request")
			var domain *Error
			if errors.As(err, &domain); !reflect.DeepEqual(domain.Details, map[string]any{"field": "label"}) {
				t.Errorf("%q: the refusal carries %+v", label, domain.Details)
			}
		}
		if (e != HostEnrollment{}) || code != "" {
			t.Errorf("%q: the refusal returned %+v and a code of %d bytes", label, e, len(code))
		}
	}
	f.lists(t, []OwnHost{}, []HostEnrollment{})
}

// Whatever is wrong with a code, the computer gets the same answer and nothing else happens. That
// also holds when the code stops working after the first look at it and before the transaction.
func TestACodeThatDoesNotWorkGetsOneAnswer(t *testing.T) {
	access := func(t *testing.T, f *connectorFixture, role string, disabled bool) {
		t.Helper()
		if _, err := f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, f.current(t).EditRevision, role, disabled, nil); err != nil {
			t.Fatal(err)
		}
	}
	for name, spoil := range map[string]func(t *testing.T, f *connectorFixture, e HostEnrollment, code string){
		"used":                   func(t *testing.T, f *connectorFixture, _ HostEnrollment, code string) { f.redeem(t, code) },
		"expired":                func(_ *testing.T, f *connectorFixture, _ HostEnrollment, _ string) { f.clock.advance(5 * time.Minute) },
		"account disabled":       func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) { access(t, f, "member", true) },
		"account without a role": func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) { access(t, f, "none", true) },
		// The end of the access deletes the code too. This leaves it there, so that only the account
		// can tell.
		"account disabled, code kept": func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) {
			retentionWrite(t, f.s, "UPDATE ConsoleAccount SET disabled=1 WHERE id=?", f.account.ID)
		},
		"cancelled": func(t *testing.T, f *connectorFixture, e HostEnrollment, _ string) {
			if err := f.s.CancelHostEnrollment(t.Context(), f.person, e.ID); err != nil {
				t.Fatal(err)
			}
		},
		"password changed": func(t *testing.T, f *connectorFixture, _ HostEnrollment, _ string) {
			if err := f.s.ChangeConsolePassword(t.Context(), f.person, f.current(t), consoleOtherArgonTestHash); err != nil {
				t.Fatal(err)
			}
		},
	} {
		for _, when := range []string{"before", "meanwhile"} {
			t.Run(name+"/"+when, func(t *testing.T) {
				f := newConnectorFixture(t)
				e, code := f.enroll(t, "Laptop")
				var before string
				stop := func() {
					spoil(t, f, e, code)
					before = databaseState(t, f.s)
				}
				ctx := t.Context()
				if when == "before" {
					stop()
				} else {
					ctx = withLockObserver(ctx, lockObserver{beforeLock: stop, afterUnlock: func(_, _ time.Duration) {}})
				}
				f.refused(t, ctx, name, code)
				f.refused(t, t.Context(), "never issued", "never issued")
				f.refused(t, t.Context(), "empty", "")
				if databaseState(t, f.s) != before {
					t.Fatal("a refused code changed the database")
				}
			})
		}
	}
}

// Anyone who reaches the hub can send a code, so a wrong one must not wait for the writer.
func TestAWrongCodeNeverWaitsForTheWriter(t *testing.T) {
	f := newConnectorFixture(t)
	f.s.mu.Lock()
	defer f.s.mu.Unlock()
	ctx, cancel := context.WithTimeout(t.Context(), time.Second)
	defer cancel()
	f.refused(t, ctx, "never issued", "never issued")
}

func TestTwoComputersWithOneCodeGetOneToken(t *testing.T) {
	f := newConnectorFixture(t)
	_, code := f.enroll(t, "Laptop")
	// Both have found the code good before either can use it.
	var found, done sync.WaitGroup
	found.Add(2)
	ctx := withLockObserver(t.Context(), lockObserver{beforeLock: func() { found.Done(); found.Wait() }, afterUnlock: func(_, _ time.Duration) {}})
	tokens, errs := make([]string, 2), make([]error, 2)
	for i := range tokens {
		done.Go(func() { _, tokens[i], errs[i] = f.s.RedeemHostEnrollment(ctx, code) })
	}
	done.Wait()
	loser := 0
	if errs[0] == nil {
		loser = 1
	}
	consoleError(t, errs[loser], "unauthorized")
	if errs[1-loser] != nil || tokens[loser] != "" {
		t.Fatalf("the computers get %v and %v, and the refused one a token of %d bytes", errs[0], errs[1], len(tokens[loser]))
	}
	if _, err := f.s.LookupToken(t.Context(), tokens[1-loser]); err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM HostToken"); n != 1 || f.audited(t, "host_enroll_complete") != 1 {
		t.Fatalf("one code made %d tokens and %d audit entries", n, f.audited(t, "host_enroll_complete"))
	}
}

// A code dies after five minutes. No step of the wall clock brings it back, while the hub runs or
// across a clean restart.
func TestAnExpiredCodeStaysDeadWhenTheClockIsSetBack(t *testing.T) {
	f := newConnectorFixture(t)
	_, inTime := f.enroll(t, "In time")
	_, late := f.enroll(t, "Too late")
	f.clock.advance(5*time.Minute - time.Millisecond)
	f.redeem(t, inTime)
	f.clock.advance(time.Millisecond)
	f.refused(t, t.Context(), "expired", late)
	stillDead := func(name string, n byte) {
		t.Helper()
		f.refused(t, t.Context(), name, late)
		// A session counts on the wall clock, so the step back ended it.
		f.person = issueTestSession(t, f.s, f.current(t), n)
		if _, pending, err := f.s.OwnHosts(t.Context(), f.person); err != nil || len(pending) != 0 {
			t.Fatalf("%s: the person lists %+v: %v", name, pending, err)
		}
	}
	f.clock.wall = f.clock.wall.Add(-time.Hour)
	stillDead("the clock set back", 2)
	if err := f.s.SaveClocks(t.Context()); err != nil {
		t.Fatal(err)
	}
	f.rollBack(t, time.Hour)
	stillDead("the clock set back and the hub restarted", 3)
	// A new code counts from the clock that the hub resumed, so it isn't born expired.
	f.addComputer(t, "New")
}

// A hub that crashes resumes the connector clock from the last write that saved it. Making a code and
// using one both do, so the codes don't gain the time from before them.
func TestCodesSaveTheClockTheyLiveOn(t *testing.T) {
	f := newConnectorFixture(t)
	f.clock.advance(time.Hour)
	_, first := f.enroll(t, "First")
	f.rollBack(t, 24*time.Hour)
	f.clock.advance(5 * time.Minute)
	f.refused(t, t.Context(), "five minutes after the crash", first)

	f.person = issueTestSession(t, f.s, f.current(t), 2)
	_, second := f.enroll(t, "Second")
	_, third := f.enroll(t, "Third")
	f.clock.advance(4 * time.Minute)
	f.redeem(t, second)
	f.rollBack(t, 24*time.Hour)
	f.clock.advance(time.Minute)
	f.refused(t, t.Context(), "a minute after the crash", third)
}

func TestAPersonAddsALimitedNumberOfComputers(t *testing.T) {
	f := newConnectorFixture(t)
	add := func() (string, string, error) {
		e, code, err := f.s.CreateHostEnrollment(t.Context(), f.person, f.account, "Mine")
		if err != nil && ((e != HostEnrollment{}) || code != "") {
			t.Errorf("the refusal returned %+v and a code of %d bytes", e, len(code))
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
		if err == nil {
			made = append(made, i)
			continue
		}
		full(err)
	}
	if audited := f.audited(t, "host_enroll_create"); len(made) != MaxOwnHostTokens || audited != MaxOwnHostTokens {
		t.Fatalf("%d of %d codes were made and %d audited", len(made), asked, audited)
	}
	// A computer takes over the place of its code.
	computers := []ownComputer{f.redeem(t, codes[made[0]]), f.redeem(t, codes[made[1]]), f.redeem(t, codes[made[2]])}
	_, _, err := add()
	full(err)
	for name, remove := range map[string]func() error{
		"a cancelled code": func() error { return f.s.CancelHostEnrollment(t.Context(), f.person, ids[made[3]]) },
		"a removed computer": func() error {
			_, err := f.s.RevokeOwnHost(t.Context(), f.person, computers[0].name)
			return err
		},
		"a computer that the hub's owner removed": func() error {
			_, err := f.s.RevokeToken(t.Context(), computers[1].name)
			return err
		},
	} {
		if err := remove(); err != nil {
			t.Fatal(err)
		}
		if _, _, err := add(); err != nil {
			t.Fatalf("%s still counts: %v", name, err)
		}
		_, _, err := add()
		full(err)
	}
	// Other people have their own limit, and the tokens of the hub's owner count for nobody.
	f.anotherPerson(t, 1).addComputer(t, "Theirs")
	if _, err := f.s.AddHostToken(t.Context(), "server", "server"); err != nil {
		t.Fatal(err)
	}
	// Expired codes no longer count. The one computer that is left still does.
	f.clock.advance(5 * time.Minute)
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
	refused := func(before ConsoleAccount, want string) {
		t.Helper()
		e, code, err := f.s.CreateHostEnrollment(t.Context(), f.person, before, "Mine")
		consoleError(t, err, want)
		if (e != HostEnrollment{}) || code != "" {
			t.Fatalf("the refusal returned %+v and a code of %d bytes", e, len(code))
		}
	}
	refused(newSessionAccount(t, f.s, "someone else", "operator"), "forbidden")
	for i, change := range []func(verified ConsoleAccount) error{
		func(verified ConsoleAccount) error {
			return f.s.ChangeConsolePassword(t.Context(), f.person, verified, consoleOtherArgonTestHash)
		},
		func(verified ConsoleAccount) error {
			_, err := f.s.ReplaceConsoleAccess(t.Context(), f.account.ID, verified.EditRevision, "operator", false, nil)
			return err
		},
	} {
		verified := f.current(t)
		if err := change(verified); err != nil {
			t.Fatal(err)
		}
		refused(verified, "unauthorized")
		// Signing in again doesn't help: the password was checked before the change.
		f.person = issueTestSession(t, f.s, f.current(t), byte(2+i))
		refused(verified, "unauthorized")
	}
	f.lists(t, []OwnHost{}, []HostEnrollment{})
	if f.audited(t, "host_enroll_create") != 0 {
		t.Fatal("a refused code was audited")
	}
}

// A person manages their computers in the console. No bearer does it for them, not even the token of
// one of the computers.
func TestOnlyASignedInPersonManagesTheirComputers(t *testing.T) {
	f := newConnectorFixture(t)
	verified := f.current(t)
	c := f.addComputer(t, "Mine")
	e, _ := f.enroll(t, "Pending")
	tokens := f.tokens(t, "iris.read", 1)
	before := databaseState(t, f.s)
	for name, p := range map[string]Principal{
		"nobody":              {},
		"the hub's owner":     {Kind: OwnerPrincipal},
		"the computer itself": c.principal(),
		"an assistant":        ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource),
		"an ended session":    {Kind: ConsolePrincipal, SessionDigest: make([]byte, 32)},
	} {
		_, code, err := f.s.CreateHostEnrollment(t.Context(), p, verified, "Mine")
		if consoleError(t, err, "unauthorized"); code != "" {
			t.Errorf("%s gets a code", name)
		}
		hosts, pending, err := f.s.OwnHosts(t.Context(), p)
		if consoleError(t, err, "unauthorized"); hosts != nil || pending != nil {
			t.Errorf("%s lists %+v and %+v", name, hosts, pending)
		}
		digest, err := f.s.RevokeOwnHost(t.Context(), p, c.name)
		if consoleError(t, err, "unauthorized"); digest != "" {
			t.Errorf("%s gets a digest", name)
		}
		consoleError(t, f.s.CancelHostEnrollment(t.Context(), p, e.ID), "unauthorized")
	}
	f.keeps(t, c, e)
	if databaseState(t, f.s) != before {
		t.Fatal("a refusal changed the database")
	}
}

// keeps checks that the person still has the computer and the code, and nothing else.
func (f *connectorFixture) keeps(t *testing.T, c ownComputer, e HostEnrollment) {
	t.Helper()
	hosts, pending, err := f.s.OwnHosts(t.Context(), f.person)
	if err != nil || len(hosts) != 1 || hosts[0].Name != c.name || !reflect.DeepEqual(pending, []HostEnrollment{e}) {
		t.Fatalf("the person lists %+v and %+v: %v", hosts, pending, err)
	}
}

// What isn't theirs, or no longer is, doesn't exist for a person: they get the answer for a name that
// somebody made up. To an operator, other people's computers are as unknown as to anyone.
func TestAComputerIsUnknownToEveryoneElse(t *testing.T) {
	f := newConnectorFixture(t)
	c := f.addComputer(t, "Mine")
	e, code := f.enroll(t, "Pending")
	old, used := f.enroll(t, "Old")
	removed := f.redeem(t, used)
	if _, err := f.s.RevokeOwnHost(t.Context(), f.person, removed.name); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.AddHostToken(t.Context(), "server", "server"); err != nil {
		t.Fatal(err)
	}
	stranger := f.anotherPerson(t, 1).person
	operator := issueTestSession(t, f.s, newSessionAccount(t, f.s, "operator", "operator"), 9)
	before := databaseState(t, f.s)
	for _, tc := range []struct {
		p                Principal
		computers, codes []string
	}{
		{stranger, []string{c.name}, []string{e.ID}},
		{operator, []string{c.name, "server"}, []string{e.ID}},
		{f.person, []string{"server", removed.name, "made up"}, []string{old.ID, "made up"}},
	} {
		for _, name := range tc.computers {
			digest, err := f.s.RevokeOwnHost(t.Context(), tc.p, name)
			if !reflect.DeepEqual(err, fail("not_found", "unknown computer")) || digest != "" {
				t.Errorf("removing %q: %q, %v", name, digest, err)
			}
		}
		for _, id := range tc.codes {
			if err := f.s.CancelHostEnrollment(t.Context(), tc.p, id); !reflect.DeepEqual(err, fail("not_found", "unknown enrollment code")) {
				t.Errorf("cancelling %q: %v", id, err)
			}
		}
	}
	for _, p := range []Principal{stranger, operator} {
		if hosts, pending, err := f.s.OwnHosts(t.Context(), p); err != nil || len(hosts) != 0 || len(pending) != 0 {
			t.Errorf("someone else lists %+v and %+v: %v", hosts, pending, err)
		}
	}
	if databaseState(t, f.s) != before {
		t.Fatal("a refusal changed the database")
	}
	f.keeps(t, c, e)
	f.redeem(t, code)
}

// A removed computer's work ends with its token, whoever removes it. The person's other computer and
// the hub's other hosts go on.
func TestRemovingAComputerEndsItsWork(t *testing.T) {
	for name, remove := range map[string]func(f *connectorFixture, name string) (string, error){
		"by its person": func(f *connectorFixture, name string) (string, error) {
			return f.s.RevokeOwnHost(t.Context(), f.person, name)
		},
		"by the hub's owner": func(f *connectorFixture, name string) (string, error) {
			return f.s.RevokeToken(t.Context(), name)
		},
	} {
		t.Run(name, func(t *testing.T) {
			f := newConnectorFixture(t)
			lost, kept := f.addComputer(t, "Lost"), f.addComputer(t, "Kept")
			ended := f.work(t, lost)
			other, _ := session(t, f.s, 2)
			call(t, f.s, "claim", claimRequest(other, "claim", "other.go", "exact"))
			running := []Request{f.work(t, kept), other}
			active := func(r Request) int {
				t.Helper()
				return rowCount(t, f.s, "SELECT COUNT(*) FROM Execution e JOIN Claim c ON c.execution_id=e.id WHERE e.id=? AND e.state='active' AND c.revoked_ms IS NULL", r.ExecutionID)
			}
			if active(ended) != 1 {
				t.Fatal("the computer holds no claim")
			}
			digest, err := remove(f, lost.name)
			if err != nil || digest != base64.RawURLEncoding.EncodeToString(connectorDigest(lost.token)) {
				t.Fatalf("the removal names the token %q: %v", digest, err)
			}
			if f.s.TokenActive(t.Context(), digest) {
				t.Error("the token still works")
			}
			if rowCount(t, f.s, "SELECT COUNT(*) FROM Execution WHERE id=? AND state='lost'", ended.ExecutionID) != 1 ||
				rowCount(t, f.s, "SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL", ended.ExecutionID) != 0 {
				t.Error("the removed computer still has its session or its claim")
			}
			for _, r := range running {
				if active(r) != 1 {
					t.Errorf("the removal ended session %s too", r.ExecutionID)
				}
			}
			machineTestCall(t, f.s, kept.principal(), "claim", claimRequest(running[0], "again", lost.host+".go", "exact"))
		})
	}
}

func TestTheSweepDeletesExpiredCodesUsedOrNot(t *testing.T) {
	f := newConnectorFixture(t)
	f.addComputer(t, "Used")
	f.enroll(t, "Expired")
	f.clock.advance(4 * time.Minute)
	e, code := f.enroll(t, "Live")
	f.clock.advance(time.Minute)
	sweep(t, f.s)
	if n := rowCount(t, f.s, "SELECT COUNT(*) FROM HostEnrollment WHERE id<>?", e.ID); n != 0 {
		t.Fatalf("the sweep left %d codes that nobody can use", n)
	}
	f.redeem(t, code)
	if hosts, _, err := f.s.OwnHosts(t.Context(), f.person); err != nil || len(hosts) != 2 {
		t.Fatalf("after the sweep the person lists %+v: %v", hosts, err)
	}
}

// The code and the token exist only in the answer that creates them.
func TestNoCodeOrTokenIsStored(t *testing.T) {
	f := newConnectorFixture(t)
	e, code := f.enroll(t, "MacBook")
	c := f.redeem(t, code)
	cancelled, unused := f.enroll(t, "Never used")
	if err := f.s.CancelHostEnrollment(t.Context(), f.person, cancelled.ID); err != nil {
		t.Fatal(err)
	}
	if _, err := f.s.RevokeOwnHost(t.Context(), f.person, c.name); err != nil {
		t.Fatal(err)
	}
	// Everything that the hub lists or audits comes from these files.
	var stored []byte
	for _, file := range []string{f.file, f.file + "-wal"} {
		raw, err := os.ReadFile(file)
		if err != nil {
			t.Fatal(err)
		}
		stored = append(stored, raw...)
	}
	if !bytes.Contains(stored, []byte(e.ID)) || !bytes.Contains(stored, []byte("host_enroll_complete")) {
		t.Fatal("the files do not show what was stored")
	}
	for name, secret := range map[string]string{"the code": code, "a cancelled code": unused, "the token": c.token} {
		raw, err := base64.RawURLEncoding.DecodeString(secret)
		if err != nil {
			t.Fatal(err)
		}
		if bytes.Contains(stored, []byte(secret)) || bytes.Contains(stored, raw) {
			t.Errorf("the database holds %s", name)
		}
	}
}

func TestAListOfComputersFailsOnARowItCannotRead(t *testing.T) {
	for _, spoil := range []string{"UPDATE HostToken SET requests='many'", "UPDATE HostEnrollment SET created_ms='soon'"} {
		f := newConnectorFixture(t)
		f.addComputer(t, "Mine")
		f.enroll(t, "Pending")
		retentionWrite(t, f.s, spoil)
		if hosts, pending, err := f.s.OwnHosts(t.Context(), f.person); err == nil || errors.As(err, new(*Error)) || hosts != nil || pending != nil {
			t.Errorf("%s: the person lists %+v and %+v: %v", spoil, hosts, pending, err)
		}
	}
}

// A storage failure at any statement leaves nothing half done and returns no secret, and the retry
// works.
func TestComputerStorageFailuresRollBackAndRetry(t *testing.T) {
	for _, operation := range []string{"create", "redeem", "list", "remove", "cancel", "sweep"} {
		t.Run(operation, func(t *testing.T) {
			err := sweepConnectorFaults(t, func(t *testing.T) (*connectorFixture, func() error) {
				f := newConnectorFixture(t)
				c := f.addComputer(t, "Mine")
				f.work(t, c)
				e, code := f.enroll(t, "Pending")
				verified := f.current(t)
				if operation == "sweep" {
					// The sweep saves its clocks in an earlier transaction, which is no partial state.
					// Saved here, they do not change again.
					f.clock.advance(HostEnrollmentLifetime)
					if err := f.s.SaveClocks(t.Context()); err != nil {
						t.Fatal(err)
					}
				}
				return f, func() error {
					var secret string
					var err error
					switch operation {
					case "create":
						_, secret, err = f.s.CreateHostEnrollment(t.Context(), f.person, verified, "Another")
					case "redeem":
						_, secret, err = f.s.RedeemHostEnrollment(t.Context(), code)
					case "list":
						_, _, err = f.s.OwnHosts(t.Context(), f.person)
					case "remove":
						secret, err = f.s.RevokeOwnHost(t.Context(), f.person, c.name)
					case "cancel":
						err = f.s.CancelHostEnrollment(t.Context(), f.person, e.ID)
					case "sweep":
						_, err = f.s.Sweep(t.Context())
					}
					if err != nil && secret != "" {
						t.Errorf("a failed call returned %d bytes", len(secret))
					}
					return err
				}
			})
			if err != nil {
				t.Fatal("retry failed", err)
			}
		})
	}
}

// Nothing in Iris deletes a console account. Were it done by hand, the database would refuse while a
// token or a code names the account: a token without an owner reaches the whole hub.
func TestAnAccountWithAComputerCannotBeDeleted(t *testing.T) {
	f := newConnectorFixture(t)
	gone := func(account ConsoleAccount) error {
		retentionWrite(t, f.s, "DELETE FROM ConsoleAction; DELETE FROM ConsoleSession; DELETE FROM ConsoleRepositoryAccess; DELETE FROM ConsoleRevision")
		_, err := f.s.db.Exec("DELETE FROM ConsoleAccount WHERE id=?", account.ID)
		return err
	}
	pending, computer := f.anotherPerson(t, 1), f.anotherPerson(t, 2)
	pending.enroll(t, "Pending")
	computer.addComputer(t, "Mine")
	retentionWrite(t, f.s, "DELETE FROM HostEnrollment WHERE used_ms IS NOT NULL")
	for name, account := range map[string]ConsoleAccount{"code": pending.account, "computer": computer.account} {
		if err := gone(account); err == nil || !strings.Contains(err.Error(), "FOREIGN KEY") {
			t.Errorf("an account with a %s was deleted: %v", name, err)
		}
	}
	if err := gone(f.account); err != nil {
		t.Fatal("something else keeps the accounts", err)
	}
}

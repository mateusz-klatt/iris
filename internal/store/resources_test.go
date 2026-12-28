package store

import (
	"context"
	"errors"
	"fmt"
	"math"
	"reflect"
	"slices"
	"strings"
	"testing"
	"time"
)

func reserve(r Request, key, name string) Request {
	r.Key, r.Resource = key, name
	return r
}

// makeResource reserves a name that doesn't exist yet.
func makeResource(r Request, key, name string) Request {
	r = reserve(r, key, name)
	r.New = true
	return r
}

// refusal is the details of the error with code that a call has to give.
func refusal(t *testing.T, s *Store, operation string, r Request, code string) map[string]any {
	t.Helper()
	_, err := s.Call(t.Context(), operation, r)
	var refused *Error
	if !errors.As(err, &refused) || refused.Code != code {
		t.Fatalf("%s: got %v, want %s", operation, err, code)
	}
	details, _ := refused.Details.(map[string]any)
	return details
}

// resourcesFor is what the claims tool of a session lists beside the claims.
func resourcesFor(t *testing.T, s *Store, r Request) []map[string]any {
	t.Helper()
	list, _ := call(t, s, "claims", Request{ExecutionID: r.ExecutionID, Generation: r.Generation})["resources"].([]map[string]any)
	return list
}

// resourceRecordID is the record that holds the names, which no list shows.
func resourceRecordID(t *testing.T, s *Store) string {
	t.Helper()
	var repo string
	if err := s.db.QueryRow("SELECT repository_id FROM RepositoryAlias WHERE alias=?", resourcesAlias).Scan(&repo); err != nil {
		t.Fatal(err)
	}
	return repo
}

// pass lets time go by while the sessions keep their leases.
func pass(t *testing.T, s *Store, clock *fakeClock, d time.Duration, sessions ...Request) {
	t.Helper()
	for ; d > 0; d -= 10 * time.Minute {
		clock.advance(min(d, 10*time.Minute))
		for _, r := range sessions {
			call(t, s, "heartbeat", Request{ExecutionID: r.ExecutionID, Generation: r.Generation, Source: "hook"})
		}
	}
}

func at(clock *fakeClock, d time.Duration) string {
	return clock.Now().Add(d).UTC().Format(time.RFC3339Nano)
}

// project registers a session in a project of its own.
func project(t *testing.T, s *Store, name string) (Request, map[string]any) {
	t.Helper()
	out := call(t, s, "sessions", projectCheckout("home", name))
	return sessionIn(out), out
}

// child registers a subagent of the session parent in the project alpha.
func child(t *testing.T, s *Store, parent, name string) Request {
	t.Helper()
	r := projectCheckout("home", "alpha")
	r.SessionID, r.ParentSessionID = name, parent
	return sessionIn(call(t, s, "sessions", r))
}

func TestAResourceIsReservedInEveryProjectAndOutsideGit(t *testing.T) {
	s, clock, _ := testStore(t)
	alpha, registered := project(t, s, "alpha")
	holder := registered["agent"].(map[string]any)["name"].(string)
	outside, _ := outsideSession(t, s, "other", "o", "/tmp/work")
	made := call(t, s, "claim_resource", makeResource(alpha, "k1", "Home/Heavy"))
	fence := number(made["fence"])
	want := map[string]any{"resource": "home/heavy", "new": true, "fence": made["fence"], "token": fmt.Sprintf("%s:%d:%d:%s", s.stream, s.epoch, fence, alpha.ExecutionID), "expires_at": at(clock, time.Hour)}
	if fence == 0 || !reflect.DeepEqual(made, want) {
		t.Fatalf("got %v, want %v", made, want)
	}
	got := refusal(t, s, "claim_resource", reserve(outside, "k1", "home/heavy"), "conflict")
	if want := (map[string]any{"resource": "home/heavy", "holder": holder, "host": "home", "expires_at": at(clock, time.Hour)}); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
	call(t, s, "release", Request{ExecutionID: alpha.ExecutionID, Generation: alpha.Generation, Fence: fence, Token: made["token"].(string)})
	if woken(t, s, outside) != 1 || waiting(t, s) != 0 {
		t.Fatal("the session outside git wasn't woken once")
	}
	taken := reserve(outside, "k2", "home/heavy")
	taken.TTLS = maxResourceSeconds
	out := call(t, s, "claim_resource", taken)
	if out["new"] != nil || out["renewed"] != nil || out["expires_at"] != at(clock, 4*time.Hour) {
		t.Fatal(out)
	}
	pass(t, s, clock, 3*time.Hour, outside, alpha)
	again := call(t, s, "claim_resource", reserve(outside, "k3", "HOME/heavy"))
	if again["renewed"] != true || again["fence"] != out["fence"] || again["token"] != out["token"] || again["expires_at"] != at(clock, time.Hour) {
		t.Fatalf("renewed %v, held %v", again, out)
	}
	call(t, s, "release", releaseAll(outside))
	if held := resourcesFor(t, s, alpha); !reflect.DeepEqual(held, []map[string]any{{"resource": "home/heavy"}}) {
		t.Fatal(held)
	}
}

func TestOnlyOneOfTwoSessionsGetsAResource(t *testing.T) {
	s, _, _ := testStore(t)
	sessions := []Request{}
	for _, name := range []string{"alpha", "beta"} {
		r, _ := project(t, s, name)
		sessions = append(sessions, r)
	}
	type answer struct {
		out map[string]any
		err error
	}
	answers := make(chan answer)
	for _, r := range sessions {
		go func() {
			out, err := s.Call(context.Background(), "claim_resource", makeResource(r, "race", "home/heavy"))
			answers <- answer{out, err}
		}()
	}
	granted, refused := 0, 0
	for range sessions {
		a := <-answers
		var conflict *Error
		switch {
		case a.err == nil && a.out["new"] == true:
			granted++
		case errors.As(a.err, &conflict) && conflict.Code == "conflict":
			refused++
		default:
			t.Fatal(a.out, a.err)
		}
	}
	if granted != 1 || refused != 1 || waiting(t, s) != 1 || count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE alias='resource:home/heavy'") != 1 {
		t.Fatalf("%d granted, %d refused, %d waiting", granted, refused, waiting(t, s))
	}
}

func TestAnUnknownResourceGrantsNothing(t *testing.T) {
	s, _, _ := testStore(t)
	alpha, _ := project(t, s, "alpha")
	if got := refusal(t, s, "claim_resource", reserve(alpha, "k1", "home/heavy"), "unknown_resource"); !reflect.DeepEqual(got, map[string]any{"resource": "home/heavy", "known": []string{}}) {
		t.Fatal(got)
	}
	call(t, s, "claim_resource", makeResource(alpha, "k2", "home/heavy"))
	call(t, s, "claim_resource", makeResource(alpha, "k3", "home/browser-9222"))
	if got := refusal(t, s, "claim_resource", reserve(alpha, "k4", "home/haevy"), "unknown_resource"); !reflect.DeepEqual(got["known"], []string{"home/browser-9222", "home/heavy"}) {
		t.Fatal(got)
	}
	if got := count(t, s, "SELECT COUNT(*) FROM Claim"); got != 2 {
		t.Fatalf("%d claims", got)
	}
	// A name that exists already isn't made again.
	if got := call(t, s, "claim_resource", makeResource(alpha, "k5", "home/heavy")); got["new"] != nil || got["renewed"] != true {
		t.Fatal(got)
	}
}

func TestAResourceNameHoldsNoSentence(t *testing.T) {
	s, _, _ := testStore(t)
	alpha, _ := project(t, s, "alpha")
	for _, name := range []string{"", " ", "home heavy", "home/", "/home", "home//heavy", "-home", "home/.heavy", "zażółć", "\u212aelvin", "a\n", "a:b", "a*", strings.Repeat("a", 65)} {
		refusal(t, s, "claim_resource", makeResource(alpha, "bad", name), "bad_request")
	}
	for i, name := range []string{"a", "0", "home/browser-9222", "a.b_c-d/E.f", strings.Repeat("a", 64)} {
		if got := call(t, s, "claim_resource", makeResource(alpha, fmt.Sprint("good", i), name)); got["resource"] != strings.ToLower(name) {
			t.Fatal(got)
		}
	}
}

func TestAReservationLastsAtMostFourHours(t *testing.T) {
	s, _, _ := testStore(t)
	alpha, _ := project(t, s, "alpha")
	for _, seconds := range []int64{-1, 14401} {
		r := makeResource(alpha, "bad", "home/heavy")
		r.TTLS = seconds
		refusal(t, s, "claim_resource", r, "bad_request")
	}
	if n := count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE alias GLOB 'resource:*'"); n != 0 {
		t.Fatal("a refused call made the name")
	}
}

func TestAtMostAHundredResourcesHaveAName(t *testing.T) {
	s, _, _ := testStore(t)
	alpha, _ := project(t, s, "alpha")
	for i := range maxResources {
		call(t, s, "claim_resource", makeResource(alpha, fmt.Sprint(i), fmt.Sprintf("home/%03d", i)))
	}
	if got := refusal(t, s, "claim_resource", makeResource(alpha, "more", "home/more"), "too_large"); got["limit"] != "resource_limit" {
		t.Fatal(got)
	}
	call(t, s, "claim_resource", makeResource(alpha, "known", "home/042"))
	if list := resourcesFor(t, s, alpha); len(list) != maxResources || list[42]["resource"] != "home/042" {
		t.Fatal(len(list), list[42])
	}
}

// A reservation is one of the 500 claims that a session can have, and a refused one leaves nothing.
func TestAReservationCountsAsAClaimOfTheSession(t *testing.T) {
	s, _, _ := testStore(t)
	alpha, _ := project(t, s, "alpha")
	beta, _ := project(t, s, "beta")
	call(t, s, "claim_resource", makeResource(alpha, "k1", "home/heavy"))
	files := make([]string, maxClaims-1)
	for i := range files {
		files[i] = fmt.Sprintf("file-%03d", i)
	}
	call(t, s, "touch", touchRequest(alpha, "fill", files...))
	expectTooLargeLimit(t, s, "touch", touchRequest(alpha, "over", "one-more"), "claim_limit")
	expectTooLargeLimit(t, s, "claim_resource", makeResource(alpha, "k2", "home/browser-9222"), "claim_limit")
	if got := refusal(t, s, "claim_resource", reserve(beta, "k1", "home/browser-9222"), "unknown_resource"); !reflect.DeepEqual(got["known"], []string{"home/heavy"}) {
		t.Fatalf("the refused call left a name: %v", got)
	}
	// What the session holds already it can still keep, and a wait is no claim.
	if again := call(t, s, "claim_resource", reserve(alpha, "k3", "home/heavy")); again["renewed"] != true {
		t.Fatal(again)
	}
	call(t, s, "claim_resource", makeResource(beta, "k2", "home/browser-9222"))
	refusal(t, s, "claim_resource", reserve(alpha, "k4", "home/browser-9222"), "conflict")
}

func TestASubagentWorksUnderTheReservationOfItsParent(t *testing.T) {
	s, clock, _ := testStore(t)
	parent, registered := project(t, s, "alpha")
	helper := child(t, s, "alpha", "helper")
	nested := child(t, s, "helper", "nested")
	sibling := child(t, s, "alpha", "sibling")
	call(t, s, "claim_resource", makeResource(parent, "k1", "home/heavy"))
	covered := map[string]any{"resource": "home/heavy", "covered_by": registered["agent"].(map[string]any)["name"], "expires_at": at(clock, time.Hour)}
	for _, r := range []Request{helper, nested} {
		if got := call(t, s, "claim_resource", reserve(r, "k1", "home/heavy")); !reflect.DeepEqual(got, covered) {
			t.Fatalf("got %v, want %v", got, covered)
		}
		call(t, s, "release", releaseAll(r))
	}
	if held := resourcesFor(t, s, helper); held[0]["holder"] != covered["covered_by"] || held[0]["fence"] != nil {
		t.Fatalf("a subagent ended the reservation of its parent, or got its fence: %v", held)
	}
	// It is the parent that shares. What a subagent holds is taken for its parent and its siblings.
	call(t, s, "release", releaseAll(parent))
	call(t, s, "claim_resource", reserve(helper, "k2", "home/heavy"))
	for _, r := range []Request{parent, sibling} {
		refusal(t, s, "claim_resource", reserve(r, "k3", "home/heavy"), "conflict")
	}
	// Another name becomes free. Nobody who waits for this one is woken.
	other, _ := project(t, s, "beta")
	call(t, s, "claim_resource", makeResource(other, "k1", "home/browser-9222"))
	call(t, s, "release", releaseAll(other))
	if woken(t, s, parent)+woken(t, s, sibling) != 0 {
		t.Fatal("woken while the subagent still held the resource")
	}
	call(t, s, "release", releaseAll(helper))
	if woken(t, s, parent) != 1 || woken(t, s, sibling) != 1 {
		t.Fatal("the parent and the sibling weren't woken")
	}
}

func TestEveryEndOfAReservationWakesAllWhoWait(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, s *Store, clock *fakeClock, holder Request, fence int64, others ...Request){
		"release": func(t *testing.T, s *Store, _ *fakeClock, holder Request, fence int64, _ ...Request) {
			holder.Fence = fence
			call(t, s, "release", holder)
		},
		"time": func(t *testing.T, s *Store, clock *fakeClock, holder Request, _ int64, others ...Request) {
			pass(t, s, clock, time.Hour, append(others, holder)...)
		},
		"revoke": func(t *testing.T, s *Store, _ *fakeClock, _ Request, fence int64, _ ...Request) {
			call(t, s, "ui_revoke", Request{Fence: fence})
		},
		"end of the session": func(t *testing.T, s *Store, _ *fakeClock, holder Request, _ int64, _ ...Request) {
			call(t, s, "end", holder)
		},
		"lost lease": func(t *testing.T, s *Store, clock *fakeClock, _ Request, _ int64, others ...Request) {
			pass(t, s, clock, 20*time.Minute, others...)
		},
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			holder, _ := project(t, s, "alpha")
			first, _ := project(t, s, "beta")
			second, _ := project(t, s, "gamma")
			bystander, _ := project(t, s, "delta")
			fence := number(call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))["fence"])
			call(t, s, "claim_resource", makeResource(bystander, "k1", "home/browser-9222"))
			for _, r := range []Request{first, second} {
				refusal(t, s, "claim_resource", reserve(r, "k1", "home/heavy"), "conflict")
			}
			if held := resourcesFor(t, s, first); held[1]["waiting"] != 2 || held[0]["waiting"] != nil {
				t.Fatal(held)
			}
			end(t, s, clock, holder, fence, first, second, bystander)
			if woken(t, s, first) != 1 || woken(t, s, second) != 1 || woken(t, s, bystander) != 0 || waiting(t, s) != 0 {
				t.Fatalf("woken %d, %d and %d times, %d left", woken(t, s, first), woken(t, s, second), woken(t, s, bystander), waiting(t, s))
			}
			call(t, s, "claim_resource", reserve(second, "k2", "home/heavy"))
		})
	}
}

// A wait for a file lasts an hour. One for a resource outlives a reservation of four hours, and the
// holder's renewal moves it on.
func TestAWaitOutlivesARenewedReservation(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := project(t, s, "alpha")
	waiter, _ := project(t, s, "beta")
	r := makeResource(holder, "k1", "home/heavy")
	call(t, s, "claim_resource", r)
	refusal(t, s, "claim_resource", reserve(waiter, "k1", "home/heavy"), "conflict")
	call(t, s, "claim_resource", makeResource(holder, "other", "laptop/heavy"))
	refusal(t, s, "claim_resource", reserve(waiter, "other", "laptop/heavy"), "conflict")
	pass(t, s, clock, 50*time.Minute, holder, waiter)
	const others = "SELECT COUNT(*) FROM Waiter WHERE expires_ms=? AND path_key='/laptop/heavy'"
	r.Key, r.TTLS = "k2", 4*3600
	call(t, s, "claim_resource", r)
	if count(t, s, others, clock.Now().Add(70*time.Minute).UnixMilli()) != 1 {
		t.Fatal("the renewal of one resource moved the wait for another")
	}
	other := number(call(t, s, "claim_resource", reserve(holder, "same", "laptop/heavy"))["fence"])
	call(t, s, "release", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, Fence: other})
	before := woken(t, s, waiter)
	// A shorter time doesn't cut the wait again.
	pass(t, s, clock, time.Hour, holder, waiter)
	r.Key, r.TTLS = "k3", 60
	call(t, s, "claim_resource", r)
	r.Key, r.TTLS = "k4", 4*3600
	call(t, s, "claim_resource", r)
	pass(t, s, clock, 4*time.Hour-time.Second, holder, waiter)
	if woken(t, s, waiter) != before || resourcesFor(t, s, waiter)[0]["waiting"] != 1 {
		t.Fatal("the wait ended, or the waiter was woken too early")
	}
	pass(t, s, clock, time.Second, holder, waiter)
	if woken(t, s, waiter) != before+1 {
		t.Fatal("nobody woke the session that waited for almost six hours")
	}
}

func TestAWaitEndsAnHourAfterTheReservation(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := project(t, s, "alpha")
	waiter, _ := project(t, s, "beta")
	call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))
	refusal(t, s, "claim_resource", reserve(waiter, "k1", "home/heavy"), "conflict")
	var until int64
	if err := s.db.QueryRow("SELECT expires_ms FROM Waiter").Scan(&until); err != nil || until != clock.Now().Add(2*time.Hour).UnixMilli() {
		t.Fatal(until, err)
	}
}

func TestAFileAndAResourceOfOneNameDontMeet(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := session(t, s, 1)
	other, _ := session(t, s, 2)
	third, _ := session(t, s, 3)
	file := call(t, s, "claim", claimRequest(holder, "file", "home/heavy", "exact"))
	reserved := call(t, s, "claim_resource", makeResource(other, "resource", "home/heavy"))
	// One session waits for both, and each release wakes it for its own.
	call(t, s, "touch", touchAt(third, "touch", "home/heavy"))
	refusal(t, s, "claim_resource", reserve(third, "resource", "home/heavy"), "conflict")
	if waiting(t, s) != 2 {
		t.Fatalf("%d waits", waiting(t, s))
	}
	holder.Fence, other.Fence = number(file["fence"]), number(reserved["fence"])
	call(t, s, "release", holder)
	if woken(t, s, third) != 1 || waiting(t, s) != 1 {
		t.Fatalf("woken %d times, %d waits left", woken(t, s, third), waiting(t, s))
	}
	// A monitor that connects now learns of the free file, also from an event of an older hub, which
	// doesn't say whose file it is.
	freed := newestAgentEvent(t, s, "claim_available", third)
	for _, older := range []bool{false, true} {
		if older {
			execAll(t, s, "UPDATE Event SET repository_id=NULL WHERE kind='claim_available'")
		}
		if got := number(call(t, s, "monitor_cursor", third)["cursor"]); got != freed-1 {
			t.Fatalf("older %t: the monitor starts at %d, and the file was freed at %d", older, got, freed)
		}
	}
	call(t, s, "release", other)
	if woken(t, s, third) != 2 || waiting(t, s) != 0 {
		t.Fatalf("woken %d times, %d waits left", woken(t, s, third), waiting(t, s))
	}
}

func TestARestartCarriesAReservationOver(t *testing.T) {
	s, clock, file := testStore(t)
	holder, _ := project(t, s, "alpha")
	waiter, _ := project(t, s, "beta")
	first := makeResource(holder, "k1", "home/heavy")
	fence := number(call(t, s, "claim_resource", first)["fence"])
	refusal(t, s, "claim_resource", reserve(waiter, "k1", "home/heavy"), "conflict")
	if err := s.Close(); err != nil {
		t.Fatal(err)
	}
	s, err := Open(file, clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	// Nobody gets it while the holder may still come back. The session that waited doesn't ask again, so
	// what wakes it later is its wait from before the restart.
	call(t, s, "heartbeat", Request{ExecutionID: waiter.ExecutionID, Generation: waiter.Generation, Source: "shim"})
	third, _ := project(t, s, "gamma")
	refusal(t, s, "claim_resource", reserve(third, "k1", "home/heavy"), "conflict")
	call(t, s, "heartbeat", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, Source: "shim"})
	renewed := call(t, s, "claim_resource", reserve(holder, "k2", "home/heavy"))
	if renewed["renewed"] != true || number(renewed["fence"]) == fence {
		t.Fatalf("held with fence %d, then %v", fence, renewed)
	}
	// The answer from before the restart has a fence that is gone.
	refusal(t, s, "claim_resource", first, "lost")
	call(t, s, "release", releaseAll(holder))
	if woken(t, s, waiter) != 1 || woken(t, s, third) != 1 {
		t.Fatalf("the wait from before the restart was woken %d times, the one from after it %d times", woken(t, s, waiter), woken(t, s, third))
	}
}

func TestARepeatedCallForAResourceGetsItsAnswerAgain(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := project(t, s, "alpha")
	r := makeResource(holder, "k1", "home/heavy")
	first := call(t, s, "claim_resource", r)
	clock.advance(time.Minute)
	if again := call(t, s, "claim_resource", r); again["new"] != true || number(again["fence"]) != number(first["fence"]) || again["expires_at"] != first["expires_at"] {
		t.Fatalf("got %v, first %v", again, first)
	}
	// Whoever repeats a call learns when the reservation ends now, not when it would have ended.
	shorter := reserve(holder, "k2", "home/heavy")
	shorter.TTLS = 120
	call(t, s, "claim_resource", shorter)
	if again := call(t, s, "claim_resource", r); again["new"] != true || again["expires_at"] != at(clock, 2*time.Minute) {
		t.Fatal(again)
	}
	for _, other := range []Request{makeResource(holder, "k1", "home/other"), reserve(holder, "k1", "home/heavy"), func() Request { r := r; r.TTLS = 60; return r }()} {
		refusal(t, s, "claim_resource", other, "key_reused")
	}
	refusal(t, s, "claim_resource", makeResource(holder, "", "home/heavy"), "bad_request")
	refusal(t, s, "claim_resource", makeResource(Request{ExecutionID: holder.ExecutionID, Generation: 9}, "k3", "home/heavy"), "lost")
	call(t, s, "release", releaseAll(holder))
	refusal(t, s, "claim_resource", r, "lost")
}

// The record that holds the names is no project, whoever asks and whatever for.
func TestNoListOfProjectsOrClaimsShowsAResource(t *testing.T) {
	f := newConnectorFixture(t)
	s := f.s
	operator := newSessionAccount(t, s, "operator", "operator")
	console := consoleTestPrincipal(t, s, operator)
	holder, registered := project(t, s, "alpha")
	call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))
	record := resourceRecordID(t, s)

	noTrace := func(what string, out map[string]any) {
		t.Helper()
		if text := fmt.Sprint(out); strings.Contains(text, record) || strings.Contains(text, "home/heavy") || strings.Contains(text, resourcesAlias) {
			t.Fatalf("%s shows the record or its claim: %v", what, out)
		}
	}
	mine := call(t, s, "claims", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation})
	delete(mine, "resources")
	noTrace("claims", mine)
	noTrace("claims of the record", map[string]any{"claims": call(t, s, "claims", Request{RepositoryID: record})["claims"]})
	resumed := call(t, s, "sessions", projectCheckout("home", "alpha"))
	noTrace("a registration", resumed)
	noTrace("events", call(t, s, "events", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, After: math.MaxInt64}))
	noTrace("the guard", call(t, s, "check", func() Request {
		r := projectCheckout("home", "alpha")
		r.Paths = []string{"home/heavy"}
		return r
	}()))
	for _, r := range []Request{{}, {Compact: true}} {
		overview := consoleCall(t, s, console, "ui_overview", r)
		delete(overview, "resources")
		noTrace("the overview", overview)
	}
	execAll(t, s, "UPDATE ConsoleAccount SET role='operator' WHERE id='"+f.account.ID+"'")
	reader := ConnectorPrincipalFor(f.tokens(t, "iris.read", 1).AccessToken, connectorTestResource)
	agent := registered["agent"].(map[string]any)["id"].(string)
	for _, r := range []struct {
		operation string
		Request
	}{{"ui_overview", Request{}}, {"ui_overview", Request{ConnectorIdentityOnly: true}}, {"ui_claims", Request{}}, {"ui_agent", Request{ConnectorAgentID: agent}}, {"ui_agents", Request{}}} {
		out, err := s.CallAuthorized(t.Context(), reader, r.operation, r.Request)
		if err != nil {
			t.Fatal(r.operation, err)
		}
		delete(out, "resources")
		noTrace(r.operation, out)
	}
}

// Whoever names the record gets the answer for a repository that doesn't exist.
func TestNoOperationOnAProjectFindsTheRecordOfTheResources(t *testing.T) {
	s, _, _ := testStore(t)
	holder, registered := project(t, s, "alpha")
	member := newSessionAccount(t, s, "member", "member")
	operator := consoleTestPrincipal(t, s, newSessionAccount(t, s, "operator", "operator"))
	fence := call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))["fence"]
	record, own := resourceRecordID(t, s), registered["repository_id"].(string)
	name := registered["agent"].(map[string]any)["name"].(string)
	before := databaseState(t, s)
	owner := func(operation string, r Request) error {
		_, err := s.Call(t.Context(), operation, r)
		return err
	}
	console := func(operation string, r Request) error {
		_, err := s.CallConsole(t.Context(), operator, operation, r)
		return err
	}
	send := func(repo, to string) Request {
		return Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, RepositoryID: repo, Key: "k", To: []string{to}, Body: "text"}
	}
	for name, try := range map[string]func(repo string) error{
		"forget":     func(repo string) error { return owner("forget", Request{RepositoryID: repo}) },
		"merge from": func(repo string) error { return owner("merge", Request{FromRepository: repo, IntoRepository: own}) },
		"merge into": func(repo string) error { return owner("merge", Request{FromRepository: own, IntoRepository: repo}) },
		"merge outside": func(repo string) error {
			return owner("merge_outside", Request{FromRepository: own, IntoRepository: repo})
		},
		"unalias": func(repo string) error {
			return owner("unalias", Request{RepositoryID: repo, Aliases: []string{"resource:home/heavy"}})
		},
		"claim scope": func(repo string) error {
			return owner("policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})
		},
		"policy":            func(repo string) error { return s.SetRepositoryPolicy(t.Context(), repo, "folded", "deny") },
		"contact":           func(repo string) error { return owner("contact", Request{RepositoryID: repo}) },
		"mail of the owner": func(repo string) error { return owner("ui_messages", send(repo, name)) },
		"mail to a person":  func(repo string) error { return owner("messages", send("", "human:"+repo)) },
		"mail to a project": func(repo string) error { return owner("messages", send("", "repo:"+repo)) },
		"console: mail":     func(repo string) error { return console("ui_messages", send(repo, name)) },
		"console: aliases":  func(repo string) error { return console("ui_repo_aliases", Request{RepositoryID: repo}) },
		"console: access": func(repo string) error {
			_, err := s.ReplaceConsoleAccess(t.Context(), member.ID, member.EditRevision, "member", false, []ConsoleGrant{{RepositoryID: repo, Mode: "rw"}})
			return err
		},
	} {
		unknown, got := try("rp_unknown"), try(record)
		if unknown == nil || got == nil || strings.ReplaceAll(got.Error(), record, "rp_unknown") != unknown.Error() {
			t.Errorf("%s: %v, and for an unknown repository %v", name, got, unknown)
		}
	}
	if databaseState(t, s) != before {
		t.Fatal("a refused operation changed the database")
	}
	if again := call(t, s, "claim_resource", reserve(holder, "k2", "home/heavy")); again["renewed"] != true || again["fence"] != fence {
		t.Fatal(again)
	}
}

// Nobody checks the host that a computer with the fleet's token names.
func TestNoHostCanTakeTheRecordOfTheResourcesForItsSessions(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := project(t, s, "alpha")
	call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))
	host := strings.TrimPrefix(resourcesAlias, outsidePrefix)
	refusal(t, s, "sessions_outside", Request{Client: "codex", Host: host, SessionID: "o", Cwd: "/tmp", Source: "hook"}, "bad_request")
	if n := count(t, s, "SELECT COUNT(*) FROM Execution WHERE repository_id=?", resourceRecordID(t, s)); n != 0 {
		t.Fatalf("%d sessions in the record", n)
	}
	// In a project the name is one like any other.
	checkout := projectCheckout(host, "beta")
	call(t, s, "sessions", checkout)
}

func TestAMembersComputerNeitherReservesNorSeesAResource(t *testing.T) {
	h := newMemberHub(t)
	own := h.open(t, "alpha")
	call(t, h.s, "claim_resource", makeResource(h.office["alpha"], "k1", "home/heavy"))
	before := databaseState(t, h.s)
	for _, r := range []Request{reserve(own, "k1", "home/heavy"), makeResource(own, "k2", "home/other")} {
		_, err := h.s.CallAuthorized(t.Context(), h.home, "claim_resource", r)
		machineTestError(t, err, "forbidden", "")
	}
	if databaseState(t, h.s) != before {
		t.Fatal("a refused call changed the database")
	}
	registration := projectCheckout(memberHost, "alpha")
	registration.SuccessionProof = true
	for operation, r := range map[string]Request{"claims": own, "sessions": registration} {
		if out := machineTestCall(t, h.s, h.home, operation, r); out["resources"] != nil || strings.Contains(fmt.Sprint(out), "home/heavy") {
			t.Fatalf("%s shows a member's computer %v", operation, out)
		}
	}
	console := consoleTestPrincipal(t, h.s, h.member)
	if out := consoleCall(t, h.s, console, "ui_overview", Request{}); out["resources"] != nil || strings.Contains(fmt.Sprint(out), "home/heavy") {
		t.Fatalf("a member's console shows %v", out)
	}
	_, err := h.s.CallConsole(t.Context(), console, "ui_resource_remove", Request{Resource: "home/heavy"})
	consoleError(t, err, "forbidden")
}

// The computers of an operator who becomes a member end. What they reserved is free then, and they
// wait for nothing.
func TestAnOperatorWhoBecomesAMemberGivesTheResourcesBack(t *testing.T) {
	h := newMemberHub(t)
	h.access(t, "operator", false, nil)
	own, office := h.open(t, "alpha"), h.office["beta"]
	machineTestCall(t, h.s, h.home, "claim_resource", makeResource(own, "k1", "home/heavy"))
	call(t, h.s, "claim_resource", makeResource(office, "k1", "laptop/heavy"))
	refusal(t, h.s, "claim_resource", reserve(office, "k2", "home/heavy"), "conflict")
	_, err := h.s.CallAuthorized(t.Context(), h.home, "claim_resource", reserve(own, "k2", "laptop/heavy"))
	consoleError(t, err, "conflict")
	h.access(t, "member", false, map[string]string{"alpha": "rw"})
	if n := h.woken(t, office); n != 1 || waiting(t, h.s) != 0 {
		t.Fatalf("woken %d times, %d waits left", n, waiting(t, h.s))
	}
	call(t, h.s, "claim_resource", reserve(office, "k3", "home/heavy"))
	call(t, h.s, "release", releaseAll(office))
	if h.woken(t, own) != 0 {
		t.Fatal("a computer that ended was told of a resource")
	}
}

func TestASessionLearnsTheResourcesWhenItStarts(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, registered := project(t, s, "alpha")
	newer := projectCheckout("home", "beta")
	newer.SuccessionProof = true
	if out := call(t, s, "sessions", newer); out["resources"] != nil {
		t.Fatalf("a hub without names lists %v", out["resources"])
	}
	fence := call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))["fence"]
	call(t, s, "claim_resource", makeResource(holder, "k2", "home/browser-9222"))
	call(t, s, "release", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, Fence: number(call(t, s, "claim_resource", reserve(holder, "k3", "home/browser-9222"))["fence"])})
	held := map[string]any{"resource": "home/heavy", "holder": registered["agent"].(map[string]any)["name"], "host": "home", "expires_at": at(clock, time.Hour)}
	want := []map[string]any{{"resource": "home/browser-9222"}, held}
	if out := call(t, s, "sessions", newer); !reflect.DeepEqual(out["resources"], want) {
		t.Fatalf("got %v, want %v", out["resources"], want)
	}
	// Only a client that asks for the lists of a newer hub gets this one.
	if out := call(t, s, "sessions", projectCheckout("home", "gamma")); out["resources"] != nil {
		t.Fatal(out["resources"])
	}
	newer.OmitSessionLists = true
	if out := call(t, s, "sessions", newer); out["resources"] != nil {
		t.Fatal(out["resources"])
	}
	// The holder sees its fence, so it can release what it reserved.
	held["fence"] = fence
	if got := resourcesFor(t, s, holder); !reflect.DeepEqual(got, want) {
		t.Fatalf("got %v, want %v", got, want)
	}
}

func TestAnOperatorSeesAndEndsReservations(t *testing.T) {
	s, clock, _ := testStore(t)
	operator := newSessionAccount(t, s, "operator", "operator")
	console := consoleTestPrincipal(t, s, operator)
	overview := func() []map[string]any {
		t.Helper()
		return consoleCall(t, s, console, "ui_overview", Request{})["resources"].([]map[string]any)
	}
	if list := overview(); len(list) != 0 {
		t.Fatal(list)
	}
	holder, registered := project(t, s, "alpha")
	waiter, _ := project(t, s, "beta")
	agent := registered["agent"].(map[string]any)
	revision := func() (n int64) {
		t.Helper()
		if err := s.db.QueryRow("SELECT revision FROM ConsoleRevision WHERE account_id=?", operator.ID).Scan(&n); err != nil {
			t.Fatal(err)
		}
		return n
	}
	// The console reloads for each change that it shows.
	refreshed := func(what string, change func()) {
		t.Helper()
		before := revision()
		change()
		if revision() == before {
			t.Fatalf("the console doesn't learn of %s", what)
		}
	}
	var fence int64
	refreshed("a new name", func() {
		fence = number(call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))["fence"])
	})
	want := map[string]any{"resource": "home/heavy", "holder": agent["name"], "holder_id": agent["id"], "repository_id": registered["repository_id"], "host": "home", "expires_at": at(clock, time.Hour), "fence": fence}
	if list := overview(); !reflect.DeepEqual(list, []map[string]any{want}) {
		t.Fatalf("got %v, want %v", list, want)
	}
	refreshed("a session that waits", func() {
		refusal(t, s, "claim_resource", reserve(waiter, "k1", "home/heavy"), "conflict")
	})
	label := "Gate"
	call(t, s, "agent_presence", Request{ExecutionID: holder.ExecutionID, Generation: holder.Generation, Label: &label})
	pass(t, s, clock, 10*time.Minute, holder, waiter)
	refreshed("a renewal", func() { call(t, s, "claim_resource", reserve(holder, "k2", "home/heavy")) })
	// A session that is over waits no more.
	gone, _ := project(t, s, "gamma")
	refusal(t, s, "claim_resource", reserve(gone, "k1", "home/heavy"), "conflict")
	call(t, s, "end", gone)
	want["waiting"], want["holder_label"], want["expires_at"] = 1, label, at(clock, time.Hour)
	if list := overview(); !reflect.DeepEqual(list, []map[string]any{want}) {
		t.Fatalf("got %v, want %v", list, want)
	}

	remove := func(name, code string) map[string]any {
		t.Helper()
		_, err := s.CallConsole(t.Context(), console, "ui_resource_remove", Request{Resource: name})
		consoleError(t, err, code)
		details, _ := err.(*Error).Details.(map[string]any)
		return details
	}
	if got := remove("home/heavy", "conflict"); got["holder"] != agent["name"] || got["expires_at"] != want["expires_at"] {
		t.Fatal(got)
	}
	remove("home/haevy", "unknown_resource")
	remove("home heavy", "bad_request")
	if out := consoleCall(t, s, console, "ui_revoke", Request{Fence: fence}); out["revoked"] != true {
		t.Fatal(out)
	}
	if woken(t, s, waiter) != 1 || !reflect.DeepEqual(overview(), []map[string]any{{"resource": "home/heavy"}}) {
		t.Fatal("the revocation didn't free the resource")
	}
	refreshed("a removed name", func() {
		if out := consoleCall(t, s, console, "ui_resource_remove", Request{Resource: "Home/Heavy"}); !reflect.DeepEqual(out, map[string]any{"resource": "home/heavy"}) {
			t.Fatal(out)
		}
	})
	if list := overview(); len(list) != 0 {
		t.Fatal(list)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM ConsoleAction WHERE action='ui_resource_remove' AND actor_account_id=?", operator.ID); n != 1 {
		t.Fatalf("%d entries in the audit trail", n)
	}
	refusal(t, s, "claim_resource", reserve(waiter, "k2", "home/heavy"), "unknown_resource")
	expectError(t, s, "ui_resource_remove", Request{Resource: "home/heavy"}, "forbidden")
	// The record stays, so the next name goes into the same one.
	call(t, s, "claim_resource", makeResource(waiter, "k3", "home/other"))
	if n := count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE alias=?", resourcesAlias); n != 1 {
		t.Fatalf("%d records", n)
	}
}

// The console and the assistants read without running the expiry, so they decide by the clock.
func TestAReservationThatIsOverReadsAsFree(t *testing.T) {
	for name, times := range map[string]struct {
		seconds int64
		passed  time.Duration
	}{"its time": {60, time.Minute}, "the lease of its session": {4 * 3600, time.Hour}} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			console := consoleTestPrincipal(t, s, newSessionAccount(t, s, "operator", "operator"))
			holder, _ := project(t, s, "alpha")
			r := makeResource(holder, "k1", "home/heavy")
			r.TTLS = times.seconds
			call(t, s, "claim_resource", r)
			clock.advance(times.passed)
			if out := consoleCall(t, s, console, "ui_overview", Request{}); !reflect.DeepEqual(out["resources"], []map[string]any{{"resource": "home/heavy"}}) {
				t.Fatal(out["resources"])
			}
		})
	}
}

func TestAnOperatorsAssistantSeesTheResourcesWithoutFences(t *testing.T) {
	f := newConnectorFixture(t)
	reader := ConnectorPrincipalFor(f.tokens(t, "iris.read iris.operate", 1).AccessToken, connectorTestResource)
	holder, registered := project(t, f.s, "alpha")
	call(t, f.s, "claim_resource", makeResource(holder, "k1", "home/heavy"))
	call(t, f.s, "claim", claimRequest(holder, "a", "a.go", "exact"))
	call(t, f.s, "claim", claimRequest(holder, "b", "b.go", "exact"))
	claims := func(r Request) map[string]any {
		t.Helper()
		out, err := f.s.CallAuthorized(t.Context(), reader, "ui_claims", r)
		if err != nil {
			t.Fatal(err)
		}
		return out
	}
	if out := claims(Request{}); out["resources"] != nil {
		t.Fatalf("a member's assistant sees %v", out["resources"])
	}
	execAll(t, f.s, "UPDATE ConsoleAccount SET role='operator' WHERE id='"+f.account.ID+"'")
	agent := registered["agent"].(map[string]any)
	want := []map[string]any{{"resource": "home/heavy", "holder": agent["name"], "holder_id": agent["id"], "repository_id": registered["repository_id"], "host": "home", "expires_at": at(f.clock, time.Hour)}}
	if out, err := f.s.CallAuthorized(t.Context(), reader, "ui_overview", Request{}); err != nil || out["resources"] != nil {
		t.Fatalf("the fleet of an assistant: %v, %v", out["resources"], err)
	}
	first := claims(Request{Limit: 1, Path: "a.go"})
	if !reflect.DeepEqual(first["resources"], want) {
		t.Fatalf("got %v, want %v", first["resources"], want)
	}
	first = claims(Request{Limit: 1})
	if next := claims(Request{Limit: 1, Before: first["next"].(string)}); next["resources"] != nil || len(next["claims"].([]map[string]any)) != 1 {
		t.Fatal(next)
	}
	_, err := f.s.CallAuthorized(t.Context(), reader, "ui_resource_remove", Request{Resource: "home/heavy"})
	consoleError(t, err, "insufficient_scope")
}

func TestTheSweepKeepsTheNamesOfResources(t *testing.T) {
	s, clock, _ := testStore(t)
	holder, _ := project(t, s, "alpha")
	call(t, s, "claim_resource", makeResource(holder, "k1", "home/heavy"))
	call(t, s, "end", holder)
	for range 3 {
		clock.advance(40 * 24 * time.Hour)
		if _, err := s.Sweep(t.Context()); err != nil {
			t.Fatal(err)
		}
	}
	if n := count(t, s, "SELECT COUNT(*) FROM Claim"); n != 0 {
		t.Fatalf("%d claims outlived the sweep", n)
	}
	if n := count(t, s, "SELECT COUNT(*) FROM Repository"); n != 1 {
		t.Fatalf("%d records, want only the one of the resources", n)
	}
	again, _ := project(t, s, "beta")
	call(t, s, "claim_resource", reserve(again, "k1", "home/heavy"))
}

// A monitor that connects late still learns of a resource that became free before.
func TestALateMonitorLearnsOfAFreedResource(t *testing.T) {
	s, _, _ := testStore(t)
	holder, _ := project(t, s, "alpha")
	waiter, _ := project(t, s, "beta")
	call(t, s, "claim_resource", makeResource(holder, "k1", "home"))
	call(t, s, "claim_resource", makeResource(holder, "k2", "home/heavy"))
	refusal(t, s, "claim_resource", reserve(waiter, "k1", "home"), "conflict")
	holder.Fence = number(call(t, s, "claim_resource", reserve(holder, "k3", "home"))["fence"])
	call(t, s, "release", holder)
	// home/heavy is still held, and it is another resource, not a part of home.
	from := number(call(t, s, "monitor_cursor", waiter)["cursor"])
	kinds := []string{}
	for _, event := range call(t, s, "events", Request{ExecutionID: waiter.ExecutionID, Generation: waiter.Generation, After: from})["events"].([]map[string]any) {
		kinds = append(kinds, event["kind"].(string))
	}
	if !slices.Contains(kinds, "claim_available") {
		t.Fatalf("the monitor starts after the wake: %v", kinds)
	}
	call(t, s, "claim_resource", reserve(holder, "k4", "home"))
	if after := number(call(t, s, "monitor_cursor", waiter)["cursor"]); after <= from {
		t.Fatalf("a monitor would be woken for a resource that is taken again: %d after %d", after, from)
	}
}

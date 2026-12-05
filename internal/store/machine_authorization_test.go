package store

import (
	"context"
	"errors"
	"reflect"
	"strings"
	"testing"
	"time"
)

func TestHostIDValidation(t *testing.T) {
	for _, host := range []string{"WSL-01", "ą.example", "unKnown", strings.Repeat("é", 127) + "x"} {
		if !validHostID(host) {
			t.Errorf("valid host %q refused", host)
		}
	}
	for _, host := range []string{"", strings.Repeat("é", 128), "\xff", "host\x00", "host\u2003id", "host/id", `host\id`, "host:id", "Operator", "UNKNOWN"} {
		if validHostID(host) {
			t.Errorf("invalid host %q accepted", host)
		}
	}
}

func TestMachineCurrentCredentialAndMode(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := context.Background()
	owner := Principal{Kind: OwnerPrincipal}
	legacy := machineTestPrincipal(t, s, "legacy", "")
	bound := machineTestPrincipal(t, s, "host-rotation", "host")
	actor, registered := session(t, s, 1)
	for _, p := range []Principal{owner, legacy, bound} {
		if _, err := s.CallAuthorized(ctx, p, "validate", actor); err != nil {
			t.Fatal("compatible machine session unavailable", err)
		}
	}
	if _, err := s.RevokeToken(ctx, "host-rotation"); err != nil {
		t.Fatal(err)
	}
	replacement := machineTestPrincipal(t, s, "host-rotation", "host")
	for _, p := range []Principal{{Kind: HostPrincipal}, bound} {
		_, err := s.CallAuthorized(ctx, p, "status", Request{})
		consoleError(t, err, "unauthorized")
	}
	if _, err := s.CallAuthorized(ctx, replacement, "validate", actor); err != nil {
		t.Fatal("fresh credential refused", err)
	}
	if _, err := s.db.Exec("UPDATE HostToken SET host_id='unknown' WHERE name='host-rotation'"); err != nil {
		t.Fatal(err)
	}
	_, err := s.CallAuthorized(ctx, replacement, "status", Request{})
	consoleError(t, err, "unauthorized")
	if _, err = s.db.Exec("UPDATE HostToken SET host_id='host' WHERE name='host-rotation'"); err != nil {
		t.Fatal(err)
	}
	// An inadmissible legacy row could survive a faulty import. The request gate
	// checks the mode even though normal enforced startup would refuse the row.
	s.hostTokensEnforced = true
	_, err = s.CallAuthorized(ctx, legacy, "status", Request{})
	consoleError(t, err, "unauthorized")
	_, err = s.CallAuthorized(ctx, owner, "agents", Request{})
	want := &Error{Code: "unauthorized", Message: "A host-bound token is required. Run iris doctor and use the host's owner-issued token.", Details: map[string]any{"reason": "host_binding_required"}}
	if !reflect.DeepEqual(err, want) {
		t.Fatalf("owner coordination error = %#v, want %#v", err, want)
	}
	for _, p := range []Principal{owner, replacement} {
		if _, err := s.CallAuthorized(ctx, p, "status", Request{}); err != nil {
			t.Fatal("authenticated status unavailable", err)
		}
	}
	if _, err := s.CallAuthorized(ctx, replacement, "validate", actor); err != nil {
		t.Fatal("enforced bound session unavailable", err)
	}
	if _, err := s.CallAuthorized(ctx, owner, "contact", Request{RepositoryID: registered["repository_id"].(string)}); err != nil {
		t.Fatal("enforced owner administration unavailable", err)
	}
	for _, op := range []string{"expire", "unlisted"} {
		_, err := s.CallAuthorized(ctx, replacement, op, Request{})
		consoleError(t, err, "forbidden")
	}
}

func TestMachineRegistrationValidatesHostAndClient(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := context.Background()
	legacy := machineTestPrincipal(t, s, "legacy", "")
	bound := machineTestPrincipal(t, s, "bound", "host")
	for _, host := range []string{"", "bad:host"} {
		_, err := s.CallAuthorized(ctx, bound, "sessions", Request{Host: host, Client: "codex"})
		consoleError(t, err, "bad_request")
	}
	for _, principal := range []Principal{legacy, bound} {
		_, err := s.CallAuthorized(ctx, principal, "sessions", Request{Host: "host", Client: "human"})
		consoleError(t, err, "forbidden")
	}
}

func TestMachineMailboxAttributionAndHandover(t *testing.T) {
	s, _, _ := testStore(t)
	ctx := context.Background()
	sender, senderInfo := session(t, s, 9)
	p := machineTestPrincipal(t, s, "sender-host", "host")
	q := machineTestPrincipal(t, s, "recipient-host", "second")
	register := Request{Client: "claude", Host: "second", SessionID: "stray", Cwd: "/repo/w", Worktree: "/repo/w", RemoteURL: "https://example.com/team/project.git", RootCommit: "root", Source: "mcp", ClientPID: 4242, ClientPIDStartMS: 77}
	stray := call(t, s, "sessions", register)
	register.SessionID, register.Source = "hook", "hook"
	hook := call(t, s, "sessions", register)
	mail := sender
	mail.Key, mail.Subject, mail.Body = "one", "Cross-host mail", "for the session"
	mail.To = []string{stray["agent"].(map[string]any)["name"].(string)}
	mail.Source = "operator" // The decoded source never determines a machine sender.
	if _, err := s.CallAuthorized(ctx, p, "messages", mail); err != nil {
		t.Fatal("ordinary cross-host addressing refused", err)
	}
	mail.ExecutionID = ""
	_, err := s.CallAuthorized(ctx, p, "messages", mail)
	consoleError(t, err, "bad_request")
	var count int
	if err = s.db.QueryRow("SELECT count(*) FROM Message WHERE sender_execution_id=?", sender.ExecutionID).Scan(&count); err != nil || count != 1 {
		t.Fatalf("attribution count=%d, err=%v", count, err)
	}
	// The console's terminal human actor belongs to its separate authority.
	humanID := "operator_" + senderInfo["repository_id"].(string)
	if err := s.transact(ctx, func(tx *transaction) error {
		_, err := tx.operatorSender(senderInfo["repository_id"].(string))
		return err
	}); err != nil {
		t.Fatal(err)
	}
	_, err = s.CallAuthorized(ctx, Principal{Kind: OwnerPrincipal}, "end", Request{ExecutionID: humanID, Generation: 1})
	consoleError(t, err, "forbidden")
	end := Request{ExecutionID: stray["execution_id"].(string), Generation: stray["generation"].(int64), HandOver: "unavailable"}
	_, err = s.CallAuthorized(ctx, q, "end", end)
	want := &Error{Code: "unauthorized", Message: "Execution unavailable to this credential. Run iris doctor and check the session binding.", Details: map[string]any{"reason": "execution_unavailable"}}
	if !reflect.DeepEqual(err, want) {
		t.Fatalf("handover error = %#v, want %#v", err, want)
	}
	end.HandOver = hook["execution_id"].(string)
	if _, err := s.CallAuthorized(ctx, q, "end", end); err != nil {
		t.Fatal("same-process handover refused", err)
	}
	end.HandOver = "unavailable"
	if _, err := s.CallAuthorized(ctx, q, "end", end); err != nil {
		t.Fatal("idempotent end tried to select a handover destination", err)
	}
	box, err := s.CallAuthorized(ctx, q, "inbox", Request{ExecutionID: hook["execution_id"].(string), Generation: hook["generation"].(int64)})
	if err != nil {
		t.Fatal(err)
	}
	if deliveries := box["deliveries"].([]map[string]any); len(deliveries) != 1 || deliveries[0]["subject"] != mail.Subject {
		t.Fatalf("handover delivered %d items", len(deliveries))
	}
}

// An unbound credential naming an Execution the hub has never seen is not refused as a machine
// actor: authorization has nothing to attribute, so the operation answers as it would for any
// unknown Execution.
func TestUnboundMachineActorUnknownExecutionFallsThroughToTheOperation(t *testing.T) {
	s, _, _ := testStore(t)
	_, err := s.CallAuthorized(context.Background(), Principal{Kind: OwnerPrincipal}, "inbox", Request{ExecutionID: "ex_unknown", Generation: 1})
	consoleError(t, err, "lost")
}

func TestMachineAuthorizationStorageFailuresPreserveLeases(t *testing.T) {
	s, clock, file := testStore(t)
	ctx := context.Background()
	actor, _ := session(t, s, 1)
	bound := machineTestPrincipal(t, s, "host", "host")
	legacy := machineTestPrincipal(t, s, "legacy", "")
	fault := installFaultDriver(t, s, file)
	clock.advance(time.Hour)
	for _, c := range []struct {
		principal Principal
		failAt    int
	}{{bound, 2}, {bound, 4}, {legacy, 4}} {
		fault.at, fault.count = c.failAt, 0
		_, err := s.CallAuthorized(ctx, c.principal, "validate", actor)
		if !errors.Is(err, errStorageFault) {
			t.Fatalf("lookup failure = %v", err)
		}
	}
	fault.at = 0
	var state string
	if err := s.db.QueryRow("SELECT state FROM Execution WHERE id=?", actor.ExecutionID).Scan(&state); err != nil || state != "active" {
		t.Fatalf("refusal changed lease state=%q, err=%v", state, err)
	}
}

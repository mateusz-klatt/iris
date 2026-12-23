package store

import (
	"encoding/base64"
	"errors"
	"testing"
)

// The tests here end a member's access. What it ends on the member's computers belongs to the same
// transaction as the change of the account (ADR 051, section 6).

// access gives the member a role and grants, as the console's editor does.
func (h *memberHub) access(t *testing.T, role string, disabled bool, modes map[string]string) {
	t.Helper()
	if err := h.replaceAccess(t, role, disabled, modes); err != nil {
		t.Fatal(err)
	}
}

func (h *memberHub) replaceAccess(t *testing.T, role string, disabled bool, modes map[string]string) error {
	t.Helper()
	var grants []ConsoleGrant
	for project, mode := range modes {
		grants = append(grants, ConsoleGrant{h.repos[project], mode})
	}
	changed, err := h.s.ReplaceConsoleAccess(t.Context(), h.member.ID, h.member.EditRevision, role, disabled, grants)
	if err == nil {
		h.member = changed
	}
	return err
}

// work opens the member's sessions in alpha, in beta and outside git. The one in alpha also holds
// b.go in beta and waits for d.go there. The owner's session in beta holds d.go, and waits for b.go
// and for the c.go of the member's session there.
func (h *memberHub) work(t *testing.T) (alpha, beta, outside Request) {
	t.Helper()
	h.grant(t, "beta", "rw")
	alpha, beta = h.open(t, "alpha"), h.open(t, "beta")
	outside = sessionIn(machineTestCall(t, h.s, h.home, "sessions_outside", Request{Client: "claude", Host: memberHost, SessionID: "notes", Source: "hook", Cwd: "/home/u"}))
	inBeta := func(path string) ClaimGroup {
		g := projectGroup("beta")
		g.Paths = []string{path}
		return g
	}
	linked := projectGroup("alpha")
	linked.Paths = []string{"a.go"}
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(alpha, "both", linked, inBeta("b.go")))
	machineTestCall(t, h.s, h.home, "touch", touchRequest(beta, "own", "c.go"))
	call(t, h.s, "touch", touchRequest(h.office["beta"], "own", "d.go"))
	machineTestCall(t, h.s, h.home, "touch_files", filesTouch(alpha, "wait", inBeta("d.go")))
	for _, path := range []string{"b.go", "c.go"} {
		call(t, h.s, "touch", touchRequest(h.office["beta"], "wait for "+path, path))
	}
	if waits := rowCount(t, h.s, "SELECT COUNT(*) FROM Waiter"); waits != 3 {
		t.Fatalf("%d sessions wait for a path, want 3", waits)
	}
	return alpha, beta, outside
}

func (h *memberHub) state(t *testing.T, r Request) string {
	t.Helper()
	return storedExecution(t, h.s, r.ExecutionID).State
}

func (h *memberHub) liveClaims(t *testing.T, project string) int {
	t.Helper()
	return rowCount(t, h.s, "SELECT COUNT(*) FROM Claim WHERE repository_id=? AND revoked_ms IS NULL", h.repos[project])
}

// woken counts the paths that a session was told are free.
func (h *memberHub) woken(t *testing.T, r Request) int {
	t.Helper()
	return rowCount(t, h.s, "SELECT COUNT(*) FROM Event WHERE kind='claim_available' AND execution_id=?", r.ExecutionID)
}

// enrollment stores an unused code of account.
func enrollment(t *testing.T, s *Store, account ConsoleAccount) {
	t.Helper()
	if _, err := s.db.Exec(`INSERT INTO HostEnrollment(id,digest,owner_account_id,host_id,token_name,label,created_ms,expires_ms)
 VALUES(?,randomblob(32),?,?,?,'Laptop',1,9000000000000)`, id("he_"), account.ID, id("h_"), id("ht_")); err != nil {
		t.Fatal(err)
	}
}

func (h *memberHub) tokenActive(t *testing.T, p Principal) bool {
	t.Helper()
	return h.s.TokenActive(t.Context(), base64.RawURLEncoding.EncodeToString(p.CredentialDigest))
}

func TestLosingWriteAccessEndsTheWorkThere(t *testing.T) {
	for name, left := range map[string]map[string]string{
		"lowered": {"alpha": "rw", "beta": "ro"},
		"removed": {"alpha": "rw"},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMemberHub(t)
			alpha, beta, outside := h.work(t)
			sent := call(t, h.s, "messages", sendTo(h.office["beta"], "news", "text", storedExecution(t, h.s, beta.ExecutionID).Name))
			machineTestCall(t, h.s, h.home, "inbox", beta)
			h.access(t, "member", false, left)
			if a, b, o := h.state(t, alpha), h.state(t, beta), h.state(t, outside); a != "active" || b != "lost" || o != "active" {
				t.Fatalf("sessions: alpha %s, beta %s, outside git %s", a, b, o)
			}
			// As after any loss, mail that the session fetched and didn't acknowledge goes to its
			// agent's next one.
			if n := count(t, h.s, "SELECT COUNT(*) FROM Delivery WHERE id=? AND execution_id IS NULL AND attention=1", firstDelivery(sent)["id"]); n != 1 {
				t.Fatal("the mail that the lost session fetched is lost too")
			}
			// In beta only the owner's claim is left, also of those that the session in alpha held.
			if a, b := h.liveClaims(t, "alpha"), h.liveClaims(t, "beta"); a != 1 || b != 1 {
				t.Fatalf("claims: %d in alpha, %d in beta", a, b)
			}
			if n := h.woken(t, h.office["beta"]); n != 2 {
				t.Fatalf("the owner's session was told of %d free paths, want 2", n)
			}
			_, err := h.s.CallAuthorized(t.Context(), h.home, "validate", beta)
			machineTestError(t, err, "lost", "")
			h.refuses(t, "sessions", projectCheckout(memberHost, "beta"))
			for _, r := range []Request{alpha, outside} {
				machineTestCall(t, h.s, h.home, "validate", r)
			}
			// The session that stays waits for nothing in beta any more.
			released := h.office["beta"]
			released.All = true
			call(t, h.s, "release", released)
			if n := h.woken(t, alpha); n != 0 {
				t.Fatal("the member's session was told of a path that it can't claim")
			}
		})
	}
}

func TestAChangeThatKeepsWriteAccessEndsNothing(t *testing.T) {
	for name, change := range map[string]func(t *testing.T, h *memberHub){
		"another grant": func(t *testing.T, h *memberHub) {
			h.access(t, "member", false, map[string]string{"alpha": "rw", "beta": "rw", "gamma": "ro"})
		},
		"operator": func(t *testing.T, h *memberHub) { h.access(t, "operator", false, nil) },
		"another member": func(t *testing.T, h *memberHub) {
			other := *h
			other.member = newSessionAccount(t, h.s, "other", "member")
			personalToken(t, h.s, other.member, "ht_other", "h_00000000000000ff")
			enrollment(t, h.s, h.member)
			other.access(t, "none", true, nil)
			if rowCount(t, h.s, "SELECT COUNT(*) FROM HostEnrollment") != 1 {
				t.Fatal("one account's end cancelled another's code")
			}
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMemberHub(t)
			alpha, beta, outside := h.work(t)
			change(t, h)
			for _, r := range []Request{alpha, beta, outside} {
				machineTestCall(t, h.s, h.home, "validate", r)
			}
			if a, b, waits := h.liveClaims(t, "alpha"), h.liveClaims(t, "beta"), rowCount(t, h.s, "SELECT COUNT(*) FROM Waiter"); a != 1 || b != 3 || waits != 3 {
				t.Fatalf("%d claims in alpha, %d in beta, %d waits", a, b, waits)
			}
		})
	}
}

// Nothing that comes back later, such as the role, brings a token back.
func TestAnAccountThatEndsTakesItsComputersAlong(t *testing.T) {
	both := map[string]string{"alpha": "rw", "beta": "rw"}
	for name, c := range map[string]struct {
		role string
		end  func(t *testing.T, h *memberHub)
	}{
		"disabled":              {"member", func(t *testing.T, h *memberHub) { h.access(t, "member", true, both) }},
		"without a role":        {"member", func(t *testing.T, h *memberHub) { h.access(t, "none", true, nil) }},
		"no longer an operator": {"operator", func(t *testing.T, h *memberHub) { h.access(t, "member", false, both) }},
		// Whoever took the password that is replaced here may have added the computer.
		"recovered by the owner": {"member", func(t *testing.T, h *memberHub) {
			recovered, err := h.s.RecoverConsoleOperator(t.Context(), h.member, consoleOtherArgonTestHash)
			if err != nil {
				t.Fatal(err)
			}
			h.member = recovered
		}},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMemberHub(t)
			alpha, beta, outside := h.work(t)
			if c.role == "operator" {
				h.access(t, "operator", false, nil)
			}
			enrollment(t, h.s, h.member)
			unowned := machineTestPrincipal(t, h.s, "office", "office")
			c.end(t, h)
			for place, r := range map[string]Request{"alpha": alpha, "beta": beta, "outside git": outside} {
				if state := h.state(t, r); state != "lost" {
					t.Errorf("the session in %s is %s", place, state)
				}
			}
			if a, b, codes := h.liveClaims(t, "alpha"), h.liveClaims(t, "beta"), rowCount(t, h.s, "SELECT COUNT(*) FROM HostEnrollment"); a != 0 || b != 1 || codes != 0 {
				t.Errorf("%d claims left in alpha, %d in beta and %d codes", a, b, codes)
			}
			h.access(t, "member", false, both)
			h.access(t, "operator", false, nil)
			if _, err := h.s.CallAuthorized(t.Context(), h.home, "hooks_seen", Request{Host: memberHost}); err == nil || err.Error() != invalidMachineToken || h.tokenActive(t, h.home) {
				t.Errorf("the token came back: %v", err)
			}
			machineTestCall(t, h.s, unowned, "validate", h.office["alpha"])
		})
	}
}

// The owner's own tokens keep ADR 040: another token may be bound to the same host, so revoking one
// leaves its sessions.
func TestRevokingATokenEndsOnlyAPersonalComputersWork(t *testing.T) {
	h := newMemberHub(t)
	alpha, beta, outside := h.work(t)
	office := machineTestPrincipal(t, h.s, "office", "office")
	for _, name := range []string{"ht_home", "office"} {
		if _, err := h.s.RevokeToken(t.Context(), name); err != nil {
			t.Fatal(err)
		}
	}
	if h.tokenActive(t, h.home) || h.tokenActive(t, office) {
		t.Fatal("a revoked token still works")
	}
	for place, r := range map[string]Request{"alpha": alpha, "beta": beta, "outside git": outside} {
		if state := h.state(t, r); state != "lost" {
			t.Errorf("the member's session in %s is %s", place, state)
		}
	}
	if state := h.state(t, h.office["beta"]); state != "active" || h.liveClaims(t, "beta") != 1 {
		t.Errorf("the owner's session is %s with %d claims", state, h.liveClaims(t, "beta"))
	}
	// Its name can be used again, and says nothing about whose it was.
	if _, err := h.s.AddHostToken(t.Context(), "ht_home", "office"); err != nil {
		t.Fatal(err)
	}
	if n := rowCount(t, h.s, "SELECT COUNT(*) FROM HostToken WHERE name='ht_home' AND owner_account_id IS NULL AND label IS NULL"); n != 1 {
		t.Error("a new token took over the earlier one's owner")
	}
}

// A code was asked for with a password, by an account. When either changes, the code ends. The
// computers that are already there stay, also when the owner recovers another account.
func TestAnEnrollmentCodeEndsWithThePasswordThatAskedForIt(t *testing.T) {
	for name, c := range map[string]struct {
		change func(t *testing.T, h *memberHub, operator ConsoleAccount) error
		left   int
	}{
		"password": {func(t *testing.T, h *memberHub, _ ConsoleAccount) error {
			person := issueTestSession(t, h.s, h.member, 1)
			before, err := h.s.ConsoleSessionAccount(t.Context(), person.SessionDigest)
			if err != nil {
				return err
			}
			return h.s.ChangeConsolePassword(t.Context(), person, before, consoleOtherArgonTestHash)
		}, 1},
		"recovery": {func(t *testing.T, h *memberHub, operator ConsoleAccount) error {
			_, err := h.s.RecoverConsoleOperator(t.Context(), operator, consoleOtherArgonTestHash)
			return err
		}, 1},
		"activation": {func(t *testing.T, h *memberHub, operator ConsoleAccount) error {
			_, err := h.s.PrepareConsoleActivation(t.Context(), operator)
			return err
		}, 0},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMemberHub(t)
			operator := newSessionAccount(t, h.s, "operator", "operator")
			enrollment(t, h.s, h.member)
			enrollment(t, h.s, operator)
			if err := c.change(t, h, operator); err != nil {
				t.Fatal(err)
			}
			if n := rowCount(t, h.s, "SELECT COUNT(*) FROM HostEnrollment"); n != c.left {
				t.Errorf("%d codes left, want %d", n, c.left)
			}
			if !h.tokenActive(t, h.home) {
				t.Error("the member's computer lost its token")
			}
		})
	}
}

// A backup can hold a code that was used or cancelled after it was made. Tokens follow ADR 040.
func TestARestoredCopyHasNoEnrollmentCodes(t *testing.T) {
	h := newMemberHub(t)
	enrollment(t, h.s, h.member)
	if err := h.s.Close(); err != nil {
		t.Fatal(err)
	}
	h.s.lock = nil
	strict := h.file + ".strict"
	copyFile(t, h.file, strict)
	if err := MarkRestored(t.Context(), h.file, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	if err := MarkRestoredWithHostTokens(t.Context(), strict, h.clock.Now()); err != nil {
		t.Fatal(err)
	}
	for file, active := range map[string]bool{h.file: true, strict: false} {
		s, err := Open(file, h.clock)
		if err != nil {
			t.Fatal(err)
		}
		restored := memberHub{s: s}
		if n := rowCount(t, s, "SELECT COUNT(*) FROM HostEnrollment"); n != 0 || restored.tokenActive(t, h.home) != active {
			t.Errorf("%d codes left, token active %v, want none and %v", n, !active, active)
		}
		if err = s.Close(); err != nil {
			t.Fatal(err)
		}
	}
}

// A token from before the migration keeps the whole hub, and one with an owner can't lose it.
func TestHostTokenOwnerMigrationKeepsTokensOnTheWholeHub(t *testing.T) {
	h := newMemberHub(t)
	execAll(t, h.s, removeDuplicateCopySchema, removeHostTokenOwnerSchema, "PRAGMA user_version=45")
	if err := h.s.Close(); err != nil {
		t.Fatal(err)
	}
	h.s.lock = nil
	s, err := Open(h.file, h.clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	h.s = s
	for _, project := range []string{"gamma", "delta"} {
		h.open(t, project)
	}
	execAll(t, s, "UPDATE HostToken SET owner_account_id='"+h.member.ID+"'", "DELETE FROM ConsoleRepositoryAccess")
	if _, err = s.db.Exec("DELETE FROM ConsoleAccount WHERE id=?", h.member.ID); err == nil {
		t.Fatal("the account was deleted, and its token would reach the whole hub")
	}
}

// Each statement of a change can fail. Then neither the account nor its computers changed.
func TestEndingAccessIsOneTransaction(t *testing.T) {
	for name, end := range map[string]func(t *testing.T, h *memberHub) error{
		"a grant": func(t *testing.T, h *memberHub) error {
			return h.replaceAccess(t, "member", false, map[string]string{"alpha": "rw"})
		},
		"an account": func(t *testing.T, h *memberHub) error { return h.replaceAccess(t, "none", true, nil) },
		"a token": func(t *testing.T, h *memberHub) error {
			_, err := h.s.RevokeToken(t.Context(), "ht_home")
			return err
		},
	} {
		t.Run(name, func(t *testing.T) {
			h := newMemberHub(t)
			h.work(t)
			enrollment(t, h.s, h.member)
			fault := installFaultDriver(t, h.s, h.file)
			before := databaseState(t, h.s)
			for at := 1; ; at++ {
				fault.at, fault.count, fault.trace = at, 0, nil
				err := end(t, h)
				fault.at = 0
				if err == nil {
					if at < 20 {
						t.Fatalf("only %d steps failed", at-1)
					}
					return
				}
				if !errors.Is(err, errStorageFault) {
					t.Fatalf("step %d (%s): %v", at, fault.trace[len(fault.trace)-1], err)
				}
				if databaseState(t, h.s) != before {
					t.Fatalf("step %d (%s) left something behind", at, fault.trace[len(fault.trace)-1])
				}
			}
		})
	}
}

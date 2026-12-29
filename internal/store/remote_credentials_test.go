package store

import (
	"bytes"
	"database/sql"
	"encoding/json"
	"errors"
	"fmt"
	"slices"
	"strconv"
	"strings"
	"testing"
)

const fakeRemoteAuth = "fake-user:fake-pass"
const cleanPrivateRemote = "https://forge"
const oldPrivateRemote = "https://" + fakeRemoteAuth + "@forge"

func assertCredentialFree(t *testing.T, value any) {
	t.Helper()
	raw, err := json.Marshal(value)
	if err != nil || strings.Contains(string(raw), "fake-user") || strings.Contains(string(raw), "fake-pass") {
		t.Fatal("result contained Git remote credentials or could not be encoded")
	}
}

func oldCheckoutAlias(r Request, remote string) string {
	return fmt.Sprintf("checkout:%q:%q:%q:%q", r.Host, r.Worktree, r.CommonDir, "literal:"+remote)
}

func TestIncomingRemoteCredentialsAreDiscarded(t *testing.T) {
	s, _, _ := testStore(t)
	r := rewriteRegistration("host", "current", "")
	r.RemoteURL, r.WorktreeID = oldPrivateRemote, "directory"
	out := call(t, s, "sessions", r)
	var remote string
	if err := s.db.QueryRow("SELECT remote_url FROM WorktreeAlias WHERE host_id=? AND worktree_id=?", r.Host, r.WorktreeID).Scan(&remote); err != nil || remote != cleanPrivateRemote {
		t.Fatal("registration did not store the credential-free remote")
	}
	assertCredentialFree(t, call(t, s, "ui_overview", Request{}))
	assertCredentialFree(t, call(t, s, "unalias", Request{
		RepositoryID: out["repository_id"].(string),
		Aliases:      []string{oldCheckoutAlias(r, oldPrivateRemote), oldPrivateRemote, oldCheckoutAlias(r, "https://forge/at@sign.git")},
		DryRun:       true,
	}))
	destination := r
	destination.Host = "other-host"
	other := call(t, s, "sessions", destination)
	assertCredentialFree(t, call(t, s, "merge", Request{
		FromRepository: out["repository_id"].(string), IntoRepository: other["repository_id"].(string), DryRun: true,
	}))
}

// storedRemote is a client's remote, what an older hub made of it, and what startup leaves of that.
type storedRemote struct {
	raw         string
	field, name string // in the checkout's alias, and as the name of the repository
	clean, left string // the remote and the name after startup
}

func TestStartupCleansRemoteCredentialsAndKeepsCheckoutClaims(t *testing.T) {
	for name, old := range map[string]storedRemote{
		"userinfo": {oldPrivateRemote,
			"literal:" + oldPrivateRemote, fakeRemoteAuth + "@forge",
			cleanPrivateRemote, "forge"},
		// This name has no @, so nothing shows that it holds a secret. It stays (docs/deploy.md).
		"command": {"ext::sshpass -p fake-pass ssh forge",
			"literal:ext::sshpass -p fake-pass ssh forge", ":sshpass -p fake-pass ssh forge",
			"", ":sshpass -p fake-pass ssh forge"},
		"helper name with an underscore": {"my_helper::" + oldPrivateRemote,
			"literal:my_helper::" + oldPrivateRemote, fakeRemoteAuth + "@forge",
			"", "forge"},
		"helper name as a host": {"my.helper::" + oldPrivateRemote,
			"remote:my.helper/:" + oldPrivateRemote, fakeRemoteAuth + "@forge",
			"", "forge"},
		"quoted with a comment": {`"` + oldPrivateRemote + `" # note`,
			`literal:"` + oldPrivateRemote + `" # note`, fakeRemoteAuth + `@forge" # note`,
			"", `forge" # note`},
		"three slashes": {"https:///" + fakeRemoteAuth + "@forge",
			"literal:https:///" + fakeRemoteAuth + "@forge", "fake-pass@forge",
			"", "forge"},
		// The alias held the mirror's path decoded.
		"encoded behind a mirror": {"https://mirror.example/https%3A%2F%2Ffake-user%3Afake-pass%40forge",
			"remote:mirror.example/https://" + fakeRemoteAuth + "@forge", fakeRemoteAuth + "@forge",
			"", "forge"},
		"encoded twice behind a mirror": {"https://mirror.example/https%253A%252F%252Ffake-user%253Afake-pass%2540forge",
			"remote:mirror.example/https%3A%2F%2Ffake-user%3Afake-pass%40forge", fakeRemoteAuth + "@forge",
			"", "forge"},
	} {
		t.Run(name, func(t *testing.T) { cleansStoredRemote(t, old) })
	}
}

func cleansStoredRemote(t *testing.T, old storedRemote) {
	t.Helper()
	s, clock, file := testStore(t)
	r, first := unknownCheckout(t, s, old.clean)
	r.WorktreeID = "directory"
	r.Generation = first["generation"].(int64)
	call(t, s, "sessions", r)
	repo := first["repository_id"].(string)
	holder := Request{ExecutionID: first["execution_id"].(string), Generation: r.Generation}
	call(t, s, "claim", claimRequest(holder, "held", "held.go", "exact"))
	// Reproduce what the old hub stored.
	clean := oldCheckoutAlias(r, old.clean)
	dirty := strings.TrimSuffix(clean, strconv.Quote("literal:"+old.clean)) + strconv.Quote(old.field)
	for _, q := range []struct {
		sql  string
		args []any
	}{
		{"UPDATE RepositoryAlias SET alias=? WHERE alias=? AND repository_id=?", []any{dirty, clean, repo}},
		{"INSERT INTO RepositoryAlias SELECT ?1,?2 WHERE ?1 GLOB 'remote:*'", []any{old.field, repo}},
		{"UPDATE WorktreeAlias SET remote_url=? WHERE host_id=? AND worktree_id=?", []any{old.raw, r.Host, r.WorktreeID}},
		{"UPDATE Repository SET name=? WHERE id=?", []any{old.name, repo}},
	} {
		if _, err := s.db.Exec(q.sql, q.args...); err != nil {
			t.Fatal("could not seed legacy checkout metadata")
		}
	}
	version := count(t, s, "PRAGMA user_version")
	for boot := range 2 {
		if err := s.Close(); err != nil {
			t.Fatal("could not close the hub database")
		}
		var err error
		s, err = Open(file, clock)
		if err != nil {
			t.Fatal("could not reopen the hub database")
		}
		reopened := s
		t.Cleanup(func() {
			if reopened.lock != nil {
				_ = reopened.Close()
			}
		})
		if count(t, s, "PRAGMA user_version") != version {
			t.Fatal("remote cleanup changed the database schema version")
		}
		if count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE alias=? AND repository_id=?", clean, repo) != 1 {
			t.Fatal("startup lost the checkout's credential-free continuity")
		}
		if count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE alias GLOB 'remote:*'") != 0 {
			t.Fatal("startup kept a shared alias for a remote that counts as absent")
		}
		if count(t, s, `SELECT (SELECT COUNT(*) FROM RepositoryAlias WHERE instr(alias,'fake-')>0)
			+(SELECT COUNT(*) FROM WorktreeAlias WHERE instr(remote_url,'fake-')>0)`) != 0 {
			t.Fatal("startup left a credential in a stored remote")
		}
		if count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND name=?", repo, old.left) != 1 {
			t.Fatal("startup did not leave the expected repository name")
		}
		overview, err := json.Marshal(call(t, s, "ui_overview", Request{}))
		if err != nil {
			t.Fatal(err)
		}
		// Only the name itself may still hold what startup can't recognise.
		assertCredentialFree(t, strings.ReplaceAll(string(overview), old.left, ""))
		for client, remote := range []string{old.raw, old.clean} {
			resume := r
			resume.RemoteURL = remote
			if got := call(t, s, "sessions", resume); got["execution_id"] != holder.ExecutionID || got["repository_id"] != repo {
				t.Fatal("existing session lost its execution or repository")
			}
			guard := r
			guard.Cwd, guard.Worktree = "/bind/iris", "/bind/iris"
			guard.RemoteURL, guard.Paths = remote, []string{"held.go"}
			call(t, s, "check", guard)
			var path, stored string
			if err := s.db.QueryRow("SELECT worktree,remote_url FROM WorktreeAlias WHERE host_id=? AND worktree_id=?", r.Host, r.WorktreeID).Scan(&path, &stored); err != nil || path != r.Worktree || stored != old.clean {
				t.Fatal("the alternate path displaced the canonical checkout")
			}
			contender := resume
			contender.SessionID, contender.Generation = fmt.Sprintf("contender-%d-%d", boot, client), 0
			got := call(t, s, "sessions", contender)
			if got["repository_id"] != repo {
				t.Fatal("a fresh session in the checkout split the repository")
			}
			ex := Request{ExecutionID: got["execution_id"].(string), Generation: got["generation"].(int64)}
			expectError(t, s, "claim", claimRequest(ex, "contend", "held.go", "exact"), "conflict")
		}
	}
}

func TestRemoteCleanupCollisionsPreserveRepositories(t *testing.T) {
	s, clock, file := testStore(t)
	r, a := unknownCheckout(t, s, cleanPrivateRemote)
	first := r
	// Use a quoted path and git directory to make sure the cleanup rewrites
	// only the remote field with the same spelling the old resolver used.
	r.Cwd, r.Worktree, r.CommonDir = `/src/"another:tree"`, `/src/"another:tree"`, `/git/with:colon`
	r.SessionID = "known-checkout"
	b := call(t, s, "sessions", r)
	aID, bID := a["repository_id"].(string), b["repository_id"].(string)
	if aID == bID {
		t.Fatal("fixtures must be distinct repositories")
	}
	claimants := []struct {
		request    Request
		registered map[string]any
	}{
		{first, a},
		{r, b},
	}
	for _, claimant := range claimants {
		holder := Request{ExecutionID: claimant.registered["execution_id"].(string), Generation: claimant.registered["generation"].(int64)}
		call(t, s, "claim", claimRequest(holder, "held", "same.go", "exact"))
	}
	clean := oldCheckoutAlias(r, cleanPrivateRemote)
	dirty := oldCheckoutAlias(r, oldPrivateRemote)
	if _, err := s.db.Exec("INSERT INTO RepositoryAlias VALUES(?,?),(?,?)", dirty, aID, dirty, bID); err != nil {
		t.Fatal("could not seed same-repository and cross-repository collisions")
	}
	if _, err := s.db.Exec("INSERT INTO RepositoryAlias VALUES(?,?)", localRepositoryAliases(r)[0], aID); err != nil {
		t.Fatal("could not seed ambiguous checkout history")
	}
	total := count(t, s, "SELECT COUNT(*) FROM Repository")
	if err := s.Close(); err != nil {
		t.Fatal("could not close the hub database")
	}
	s, err := Open(file, clock)
	if err != nil {
		t.Fatal("could not reopen the hub database")
	}
	t.Cleanup(func() { _ = s.Close() })
	if count(t, s, "SELECT COUNT(*) FROM Repository") != total ||
		count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE alias=?", clean) != 2 ||
		count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE alias=?", dirty) != 0 {
		t.Fatal("cleanup failed to coalesce duplicate spellings while preserving both repository mappings")
	}
	r.RemoteURL = oldPrivateRemote
	expectError(t, s, "check", r, "ambiguous")
	expectError(t, s, "merge", Request{FromRepository: aID, IntoRepository: bID, DryRun: true}, "conflict")
	for i, claimant := range claimants {
		resume := claimant.request
		resume.Generation = claimant.registered["generation"].(int64)
		if i == 0 {
			resume.RemoteURL = oldPrivateRemote
		}
		got := call(t, s, "sessions", resume)
		if got["repository_id"] != claimant.registered["repository_id"] || got["execution_id"] != claimant.registered["execution_id"] ||
			count(t, s, "SELECT COUNT(*) FROM Claim WHERE execution_id=? AND revoked_ms IS NULL AND boot_epoch=?", got["execution_id"], s.epoch) != 1 {
			t.Fatal("the collision displaced an existing repository, execution, or claim")
		}
	}
}

func TestRemoteCleanupRollsBackOnWriteFailure(t *testing.T) {
	s, clock, file := testStore(t)
	r := rewriteRegistration("host", "current", "")
	r.RemoteURL, r.WorktreeID = cleanPrivateRemote, "directory"
	out := call(t, s, "sessions", r)
	repo := out["repository_id"].(string)
	holder := Request{ExecutionID: out["execution_id"].(string), Generation: out["generation"].(int64)}
	call(t, s, "claim", claimRequest(holder, "held", "held.go", "exact"))
	editor, _ := session(t, s, 1)
	denied := call(t, s, "touch_files", filesTouch(editor, "nested-refusal", ClaimGroup{
		Worktree: r.Worktree, WorktreeID: r.WorktreeID, RemoteURL: r.RemoteURL, Paths: []string{"held.go"},
	}))
	message := denied["message"].(string)
	if denied["action"] != "deny" || !strings.Contains(message, " in repository forge ") {
		t.Fatal("could not cache a refusal that names another repository")
	}
	oldMessage := strings.Replace(message, " in repository forge ", " in repository fake-pass@forge ", 1)
	if _, err := s.db.Exec("UPDATE Operation SET result_json=json_set(result_json,'$.message',?) WHERE key=?", oldMessage, "touch_files:nested-refusal"); err != nil {
		t.Fatal("could not seed a legacy cached refusal")
	}
	dirty, shared := oldCheckoutAlias(r, oldPrivateRemote), "remote:my.helper/:"+oldPrivateRemote
	if _, err := s.db.Exec("INSERT INTO RepositoryAlias VALUES(?1,?3),(?2,?3)", dirty, shared, repo); err != nil {
		t.Fatal("could not seed legacy aliases")
	}
	if _, err := s.db.Exec("UPDATE WorktreeAlias SET remote_url=?", oldPrivateRemote); err != nil {
		t.Fatal("could not seed a legacy worktree alias")
	}
	if _, err := s.db.Exec("UPDATE Repository SET name=? WHERE id=?", "fake-pass@forge", repo); err != nil {
		t.Fatal("could not seed a legacy name")
	}
	if err := s.Close(); err != nil {
		t.Fatal("could not close the hub database")
	}
	fault := &storageFault{discover: true}
	driver := registerFaultDriver(fault)
	if opened, err := openDatabase(file, clock, driver); opened != nil || !errors.Is(err, errStorageFault) {
		t.Fatal("injected commit failure did not prevent startup")
	}
	trace := fault.trace
	writes, reads := 0, 0
	for index, query := range trace {
		switch {
		case strings.HasPrefix(query, "UPDATE OR REPLACE RepositoryAlias SET alias="),
			strings.HasPrefix(query, "DELETE FROM RepositoryAlias WHERE rowid="),
			strings.HasPrefix(query, "UPDATE WorktreeAlias SET remote_url="),
			strings.HasPrefix(query, "UPDATE Repository SET name="),
			strings.HasPrefix(query, "UPDATE Operation SET result_json="):
			writes++
		case query == repositoryNameEvidenceSQL,
			strings.HasPrefix(query, "SELECT rowid,result_json FROM Operation WHERE key GLOB 'touch_files:*'"):
			reads++
		default:
			continue
		}
		fault.discover, fault.count, fault.at, fault.trace = false, 0, index+1, nil
		if opened, err := openDatabase(file, clock, driver); opened != nil || !errors.Is(err, errStorageFault) {
			t.Fatal("injected cleanup failure did not prevent startup")
		}
	}
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal("could not read database after failed startup")
	}
	t.Cleanup(func() { _ = db.Close() })
	var intact int
	err = db.QueryRow(`SELECT (SELECT COUNT(*) FROM RepositoryAlias WHERE alias IN (?,?))
	    +(SELECT COUNT(*) FROM WorktreeAlias WHERE remote_url=?)
	    +(SELECT COUNT(*) FROM Repository WHERE name=?)
	    +(SELECT COUNT(*) FROM Operation WHERE key='touch_files:nested-refusal' AND json_extract(result_json,'$.message')=?)`,
		dirty, shared, oldPrivateRemote, "fake-pass@forge", oldMessage).Scan(&intact)
	if err != nil || intact != 5 || writes != 5 || reads != 2 {
		t.Fatal("failed startup left partly cleaned metadata")
	}
}

func TestGroupedClaimsReplayWithOldAndCleanRemoteSpellings(t *testing.T) {
	s, _, file := testStore(t)
	e, out := session(t, s, 1)
	first := ClaimGroup{Worktree: "/repo/sub", WorktreeID: "sub", CommonDir: "/repo/sub/.git", RemoteURL: oldPrivateRemote, Paths: []string{"a.go"}}
	second := ClaimGroup{Worktree: "/repo/other", WorktreeID: "other", RemoteURL: oldPrivateRemote + "/other.git", Paths: []string{"b.go"}}
	r := filesTouch(e, "remote-retry", first, second)
	granted := call(t, s, "touch_files", r)
	if granted["action"] != "allow" || len(granted["granted"].([]map[string]any)) != 2 {
		t.Fatal("could not establish claims for both checkouts")
	}
	r.Groups[0].Worktree = "/bind/sub"
	r.Groups[0].RemoteURL, r.Groups[1].RemoteURL = cleanPrivateRemote, cleanPrivateRemote+"/other.git"
	assertReplay := func(r Request) {
		t.Helper()
		got := call(t, s, "touch_files", r)
		replayed := got["granted"].([]any)
		if got["action"] != "allow" || len(replayed) != 2 {
			t.Fatal("the alternate remote spelling did not replay both grouped claims")
		}
		for i, claim := range granted["granted"].([]map[string]any) {
			saved := replayed[i].(map[string]any)
			if number(saved["fence"]) != number(claim["fence"]) || saved["repository_id"] != claim["repository_id"] {
				t.Fatal("the alternate remote spelling changed the grouped claim")
			}
		}
	}
	assertReplay(r)
	// Exercise historical digests made either with or without a canonical
	// checkout path. The current hub can still check them for an older client.
	raw := filesTouch(e, "remote-retry", first, second)
	digests := [][]byte{legacyOperationHash("touch_files", raw)}
	if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		ex, err := tx.live(e.ExecutionID, e.Generation)
		if err != nil {
			return err
		}
		hash, err := tx.operationHash(ex, "touch_files", raw)
		digests = append(digests, hash)
		return err
	}); err != nil {
		t.Fatal("could not reproduce the old grouped fingerprint")
	}
	if bytes.Equal(digests[0], digests[1]) {
		t.Fatal("the legacy fallback must exercise both historical fingerprint forms")
	}
	for _, hash := range digests {
		if _, err := s.db.Exec("UPDATE Operation SET request_hash=? WHERE principal_agent_id=? AND key=?", hash, out["agent"].(map[string]any)["id"], "touch_files:remote-retry"); err != nil {
			t.Fatal("could not seed the old grouped fingerprint")
		}
		assertReplay(raw)
	}
	fault := installFaultDriver(t, s, file)
	assertReplay(raw)
	var lookup int
	for index, query := range fault.trace {
		if strings.HasPrefix(query, "SELECT worktree,remote_url,root_commit FROM WorktreeAlias") {
			lookup = index + 1
		}
	}
	if lookup == 0 {
		t.Fatal("legacy digest replay did not check the established checkout")
	}
	fault.count, fault.at = 0, lookup
	if out, err := s.Call(t.Context(), "touch_files", raw); out != nil || !errors.Is(err, errStorageFault) {
		t.Fatal("legacy digest replay did not propagate a failed checkout lookup")
	}
	fault.at = 0
	assertReplay(raw)
	raw.Groups[0].Paths = []string{"different.go"}
	expectError(t, s, "touch_files", raw, "key_reused")
}

func TestExplicitClaimCheckoutDiscardsRemoteCredentials(t *testing.T) {
	s, _, _ := testStore(t)
	e, _ := session(t, s, 1)
	g := ClaimGroup{Worktree: "/repo/w1/child", WorktreeID: "child", RemoteURL: oldPrivateRemote, Prefix: "child"}
	r := claimRequest(e, "nested", "child/a.go", "exact")
	r.Checkout = &g
	granted := call(t, s, "claim_files", r)
	if g.RemoteURL != oldPrivateRemote {
		t.Fatal("claim changed the caller's checkout metadata")
	}
	g.RemoteURL = cleanPrivateRemote
	if got := call(t, s, "claim_files", r); got["token"] != granted["token"] {
		t.Fatal("credential-free checkout did not replay the explicit claim")
	}
	assertCredentialFree(t, call(t, s, "ui_overview", Request{}))
}

func TestConnectorReadUsesCleanedLegacyRepositoryName(t *testing.T) {
	f := newConnectorFixture(t)
	if _, err := f.s.db.Exec("UPDATE Repository SET name=? WHERE id=?", "fake-user@forge", f.repo); err != nil {
		t.Fatal("could not seed a legacy repository name")
	}
	r := Request{Host: "host", Worktree: "/repo/w1"}
	old := "https://" + "fake-user" + "@forge"
	if _, err := f.s.db.Exec("INSERT INTO RepositoryAlias VALUES(?,?)", oldCheckoutAlias(r, old), f.repo); err != nil {
		t.Fatal("could not seed a remote that used its username as a token")
	}
	f.s = restart(t, f.s, f.file, f.clock)
	tokens := f.tokens(t, ConnectorScopeRead, 0)
	principal := ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource)
	out, err := f.s.CallAuthorized(t.Context(), principal, "ui_overview", Request{ConnectorIdentityOnly: true})
	if err != nil {
		t.Fatal("connector could not read repository identity")
	}
	assertCredentialFree(t, out)
	if repositories := out["repositories"].([]map[string]any); len(repositories) != 1 || repositories[0]["name"] != "forge" {
		t.Fatal("connector did not retain the safe repository name")
	}
}

func TestStartupCleansRepositoryNamesInCachedRefusals(t *testing.T) {
	t.Run("short path", func(t *testing.T) { cleansCachedRefusal(t, "a.go") })
	// Releases before the limit on quoted names wrote the whole path into the message.
	t.Run("path longer than a message quotes", func(t *testing.T) { cleansCachedRefusal(t, strings.Repeat("p", 300)+".go") })
}

func cleansCachedRefusal(t *testing.T, path string) {
	t.Helper()
	s, clock, file := testStore(t)
	editor, _ := session(t, s, 1)
	holder, repo := register(t, s, "holder", "/repo/child", cleanPrivateRemote, "")
	call(t, s, "claim", claimRequest(holder, "hold", path, "exact"))
	r := filesTouch(editor, "nested-refusal", ClaimGroup{Worktree: "/repo/child", RemoteURL: cleanPrivateRemote, Paths: []string{path}})
	denied := call(t, s, "touch_files", r)
	message := strings.Replace(denied["message"].(string), inlineShort(path), path, 1)
	if denied["action"] != "deny" || !strings.Contains(message, " in repository forge ") {
		t.Fatal("could not cache a refusal that names another repository")
	}
	old := strings.Replace(message, " in repository forge ", " in repository fake-pass@forge ", 1)
	if _, err := s.db.Exec("UPDATE Operation SET result_json=json_set(result_json,'$.message',?) WHERE key=?", old, "touch_files:nested-refusal"); err != nil {
		t.Fatal("could not seed a legacy cached refusal")
	}
	if _, err := s.db.Exec("UPDATE Repository SET name=? WHERE id=?", "fake-pass@forge", repo); err != nil {
		t.Fatal("could not seed the same legacy name on the repository")
	}
	if err := s.Close(); err != nil {
		t.Fatal("could not close the hub database")
	}
	s, err := Open(file, clock)
	if err != nil {
		t.Fatal("could not reopen the hub database")
	}
	t.Cleanup(func() { _ = s.Close() })
	var saved string
	if err := s.db.QueryRow("SELECT json_extract(result_json,'$.message') FROM Operation WHERE key=?", "touch_files:nested-refusal").Scan(&saved); err != nil || saved != message {
		t.Fatal("the cached refusal retained a credential or lost its message")
	}
}

func TestCachedRefusalCleanupPreservesUnrelatedMessages(t *testing.T) {
	renamed := map[string]repositoryRename{"rp_changed": {from: "old@forge", to: "forge"}}
	for _, raw := range []string{
		`{"message":"invalid JSON in repository name@forge"`,
		`{"message":"a message in repository name@forge","conflicts":[]}`,
		`{"message":"a conflict with no path in repository old@forge","conflicts":[{"repository_id":"rp_changed"}]}`,
		`{"message":"Iris: a@b.go is held by holder in repository forge (explicit claim). The claim has no fixed expiry and may end if the holder stops renewing. Message them with the send tool, or work on something else.","conflicts":[{"repository_id":"rp_changed","path":"a@b.go","claimed_path":"a@b.go","holder":"holder","origin":"explicit","fence":3}]}`,
		`{"message":"Iris: a.go is held by holder in repository old@forge (explicit claim). The claim has no fixed expiry and may end if the holder stops renewing. Message them with the send tool, or work on something else.","conflicts":[{"repository_id":"rp_kept","path":"a.go","claimed_path":"a.go","holder":"holder","origin":"explicit","fence":3}]}`,
	} {
		if cleanCachedGroupedRefusal(raw, renamed) != raw {
			t.Fatal("remote cleanup altered an unrelated cached result")
		}
	}
}

func TestUnaliasRepeatsNoCredential(t *testing.T) {
	s, _, _ := testStore(t)
	_, repo := register(t, s, "one", "/work/a@corp", "", "")
	for _, host := range []string{"other", "me@laptop"} {
		call(t, s, "sessions", Request{Client: "codex", Host: host, SessionID: host, Cwd: "/work/two", Worktree: "/work/two", CommonDir: "/work/two/.git"})
	}
	const paths = `checkout:"other":"/work/a@corp":"C:/work/a@corp/.git":`
	// An alias that can't be repeated is named by its number in the request.
	const malformed, malformedClone = "checkout:(malformed, alias %d)", "clone:(malformed, alias %d)"
	var typed, want []string
	for i, alias := range []struct{ typed, shown string }{
		// Paths and addresses are repeated as they are, also with an @.
		{"local", "local"},
		{"local:other:/work/a@corp", "local:other:/work/a@corp"},
		{"gitdir:other:C:/work/a@corp/.git", "gitdir:other:C:/work/a@corp/.git"},
		{"local:other://server/share/a@corp", "local:other://server/share/a@corp"},
		// Windows names a share like this when it reaches the server over HTTPS or another port.
		{"local:other://server@SSL/DavWWWRoot/a@corp", "local:other://server@SSL/DavWWWRoot/a@corp"},
		{"gitdir:me@laptop://server@ssl@8443/share/.git", "gitdir:me@laptop://server@ssl@8443/share/.git"},
		{"local:other://server@8080", "local:other://server@8080"},
		// Behind a host that the hub doesn't know, the server can be a login name.
		{"local:stranger://server@SSL/DavWWWRoot/a@corp", "local:stranger://SSL/DavWWWRoot/a@corp"},
		{"remote:forge.example:8443/team/repo@old", "remote:forge.example:8443/team/repo@old"},
		{paths + `"literal:https://forge/at@sign.git"`, paths + `"literal:https://forge/at@sign.git"`},
		{paths + `"remote:forge.example/repo@old"`, paths + `"remote:forge.example/repo@old"`},
		{`checkout:"me@laptop":"/work/one":"//server@SSL/share/.git":"literal:"`, `checkout:"me@laptop":"/work/one":"//server@SSL/share/.git":"literal:"`},
		{"remote:" + oldPrivateRemote + "/repo.git", "remote:" + cleanPrivateRemote + "/repo.git"},
		{"local:" + oldPrivateRemote, "local:" + cleanPrivateRemote},
		// An address in place of a path can end like the name of a share.
		{"local:https://fake-token@forge.example/repo.git", "local:https://forge.example/repo.git"},
		{"local:https://fake-token@ssl/team/repo.git", "local:https://ssl/team/repo.git"},
		{"gitdir:HTTP://fake-token@SSL@8443/repo.git", "gitdir:HTTP://8443/repo.git"},
		{"local:sftp://fake-token@8443/repo.git", "local:sftp://8443/repo.git"},
		{"local: https://fake-token@ssl/team/repo.git", "local:https://ssl/team/repo.git"},
		{`local:"https://fake-token@ssl/team/repo.git"`, "local:"},
		{"local:url=https://fake-token@8443/repo.git", "local:"},
		{"local:other://fake-token@forge.example/repo.git", "local:other://forge.example/repo.git"},
		{"remote:other://fake-token@ssl/team/repo.git", "remote:other://ssl/team/repo.git"},
		{"root:other://fake-token@8443/repo.git", "root:other://8443/repo.git"},
		{"local:other://server@SSL/" + oldPrivateRemote, "local:"},
		{"gitdir:other:" + oldPrivateRemote, "gitdir:"},
		{"root:" + fakeRemoteAuth + "@forge", "root:"},
		{oldPrivateRemote + "/repo.git", cleanPrivateRemote + "/repo.git"},
		{"checkout:broken", malformed},
		{"checkout:broken:" + oldPrivateRemote, malformed},
		{"checkout:broken:ext::sshpass -p fake-pass ssh forge", malformed},
		{paths + oldPrivateRemote, malformed},
		{paths + `"` + fakeRemoteAuth + `@forge"`, malformed},
		{`checkout:"` + fakeRemoteAuth + `@forge":"/work/one":"":"literal:"`, malformed},
		{`checkout:"fake-user\:fake-token@forge":"/work/one":"":"literal:"`, malformed},
		{`checkout:"other":"/work/one":"` + fakeRemoteAuth + `@forge":"literal:"`, malformed},
		{`clone:"other":"/work/a@corp":"/src/shop@old"`, `clone:"other":"/work/a@corp":"/src/shop@old"`},
		{`clone:"me@laptop":"C:/work/one/.git":"D:\\src\\shop"`, `clone:"me@laptop":"C:/work/one/.git":"D:\\src\\shop"`},
		{"clone:broken", malformedClone},
		{`clone:"other":"/work/one":"` + fakeRemoteAuth + `@forge"`, malformedClone},
		{`clone:"other":"` + fakeRemoteAuth + `@forge":"/src/shop"`, malformedClone},
		{`clone:"` + fakeRemoteAuth + `@forge":"/work/one":"/src/shop"`, malformedClone},
		{`clone:"other":"/work/one":"/src/shop":` + oldPrivateRemote, malformedClone},
	} {
		if strings.HasSuffix(alias.shown, "%d)") {
			alias.shown = fmt.Sprintf(alias.shown, i+1)
		}
		typed, want = append(typed, alias.typed), append(want, alias.shown)
	}
	unalias := func(answer string, dryRun bool) {
		t.Helper()
		out := call(t, s, "unalias", Request{RepositoryID: repo, DryRun: dryRun, Aliases: typed})
		if got := out[answer].([]string); !slices.Equal(got, want) {
			t.Fatalf("%s =\n%s\nwant\n%s", answer, strings.Join(got, "\n"), strings.Join(want, "\n"))
		}
	}
	unalias("absent", true)
	own := count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE repository_id=?", repo)
	for _, alias := range typed {
		if _, err := s.db.Exec("INSERT INTO RepositoryAlias VALUES(?,?)", alias, repo); err != nil {
			t.Fatal(err)
		}
	}
	unalias("removed", true)
	unalias("removed", false)
	if count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE repository_id=?", repo) != own {
		t.Fatal("unalias left an alias that it named as removed")
	}
}

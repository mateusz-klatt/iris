package store

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func stoppedNoteAccessFixture(t *testing.T) *Store {
	t.Helper()
	s, _, _ := testStore(t)
	execAll(t, s,
		`INSERT INTO Repository(id,root_commit) VALUES
 ('rp_review','review-root'),('rp_second','second-root'),('rp_other','other-root')`,
		`INSERT INTO RepositoryAlias(alias,repository_id) VALUES
 ('remote:https://review-user:private-password@project.example/team/shared?token=private-query','rp_review'),
 ('remote:https://review-user:private-password@project.example/team/shared?token=private-query','rp_other'),
 ('remote:mirror.example:443/team/second','rp_second'),('remote:unrelated.example/team/hidden','rp_other'),
 ('local:desk:/Users/private-checkout','rp_second'),('gitdir:desk:/Users/private-gitdir','rp_second'),
 ('checkout:"desk":"/Users/private-worktree":"/Users/private-gitdir":"remote:project.example/team/shared"','rp_second'),
 ('clone:"desk":"/Users/private-clone":"/Users/private-origin"','rp_second'),
 ('remote:file:///Users/private-path','rp_second'),('private-type:untrusted-alias','rp_second')`,
		`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,role,disabled,display_name,created_ms) VALUES
 ('ca_operator','operator-login','op','private-password','operator',0,'private-operator',1),
 ('ca_project','project-login','project','private-password','member',0,'private-member',1),
 ('ca_personal','personal-login','personal','private-password','member',0,'private-personal',1),
 ('ca_other','unrelated-login','other','private-password','member',0,'private-other',1)`,
		`INSERT INTO ConsoleRepositoryAccess(account_id,repository_id,mode) VALUES
 ('ca_project','rp_review','rw'),('ca_personal','rp_other','rw'),('ca_other','rp_other','rw')`,
		`INSERT INTO HostToken(name,digest,created_ms,host_id,owner_account_id,label) VALUES
 ('fleet-token',X'1111111111111111111111111111111111111111111111111111111111111111',1,'private-host',NULL,'private-label'),
 ('project-token',randomblob(32),1,'project-host','ca_project','private-label'),
 ('unrelated-token',randomblob(32),1,'other-host','ca_other','private-label'),
 ('unbound-token',randomblob(32),1,NULL,NULL,'private-label')`,
		`INSERT INTO ConnectorClient(id,name,secret_digest,auth_method,redirect_uris,created_ms) VALUES
 ('cc_fixture','private-connector',randomblob(32),'client_secret_basic','[]',1)`,
		`INSERT INTO ConnectorGrant(id,client_id,account_id,scopes,resource,created_ms) VALUES
 ('cg_project','cc_fixture','ca_project','iris.read iris.handoffs.read iris.handoffs.update','https://private-origin.invalid/mcp',1),
 ('cg_operator','cc_fixture','ca_operator','iris.read iris.handoffs.read','https://private-origin.invalid/mcp',1),
 ('cg_other','cc_fixture','ca_other','iris.read iris.handoffs.read','https://private-origin.invalid/mcp',1),
 ('cg_mail','cc_fixture','ca_project','iris.read','https://private-origin.invalid/mcp',1)`)
	return s
}

func readStoppedNoteAccess(t *testing.T, s *Store, repos, accounts []string) stoppedNoteAccessReview {
	t.Helper()
	var review stoppedNoteAccessReview
	if err := s.readTransact(t.Context(), func(tx *transaction) error {
		var err error
		review, err = tx.stoppedNoteAccess(repos, accounts)
		return err
	}); err != nil {
		t.Fatal(err)
	}
	return review
}

func TestStoppedNoteAccessReviewUsesOpaqueIDs(t *testing.T) {
	s := stoppedNoteAccessFixture(t)
	review := readStoppedNoteAccess(t, s, []string{"rp_second", "rp_review"}, []string{"ca_personal"})
	again := readStoppedNoteAccess(t, s, []string{"rp_review", "rp_second", "rp_review"}, []string{"ca_personal", "ca_personal"})
	if !reflect.DeepEqual(review, again) {
		t.Fatalf("reordering or repeating selected IDs changed the review: %+v -> %+v", review, again)
	}
	if raw, err := hex.DecodeString(review.Fingerprint); err != nil || len(raw) != 32 {
		t.Fatalf("invalid access fingerprint %q", review.Fingerprint)
	}
	for _, want := range []StoppedNoteRight{
		{Kind: "repository", ID: "rp_review", Access: "handoff"},
		{Kind: "repository", ID: "rp_second", Access: "handoff"},
		{Kind: "alias", ID: "rp_review", Access: "remote:project.example/team/shared"},
		{Kind: "alias", ID: "rp_other", Access: "remote:project.example/team/shared"},
		{Kind: "alias", ID: "rp_second", Access: "remote:mirror.example:443/team/second"},
		{Kind: "repository_grant", ID: "ca_project", Access: "rw rp_review"},
		{Kind: "account", ID: "ca_operator", Access: "operator", Name: "operator-login"},
		{Kind: "account", ID: "ca_project", Access: "member", Name: "project-login"},
		{Kind: "account", ID: "ca_personal", Access: "member", Name: "personal-login"},
		{Kind: "connector_grant", ID: "cg_operator", Access: "handoff read consent ca_operator"},
		{Kind: "connector_grant", ID: "cg_project", Access: "handoff update consent ca_project"},
	} {
		if !slices.Contains(review.Rights, want) {
			t.Errorf("missing right %+v in %+v", want, review.Rights)
		}
	}
	var hosts []string
	privateKinds := map[string]bool{}
	for _, right := range review.Rights {
		if right.Kind == "alias" {
			kind, ref, private := strings.Cut(right.Access, " ref ")
			if private {
				privateKinds[kind] = true
				if raw, err := hex.DecodeString(ref); err != nil || len(raw) != 32 || right.ID != "rp_second" {
					t.Errorf("private alias did not show an opaque reference and repository: %+v", right)
				}
			}
		}
		if right.Kind == "host_token" {
			hosts = append(hosts, right.Name)
			if raw, err := hex.DecodeString(right.ID); err != nil || len(raw) != 32 {
				t.Errorf("host credential identifier is not opaque: %+v", right)
			}
		}
	}
	slices.Sort(hosts)
	if !slices.Equal(hosts, []string{"fleet-token", "project-token"}) {
		t.Fatalf("expected fleet and project credentials, got %+v", review.Rights)
	}
	for _, kind := range []string{"checkout", "clone", "gitdir", "local", "other", "remote"} {
		if !privateKinds[kind] {
			t.Errorf("preview omitted the %s alias reference", kind)
		}
	}
	serialized, err := json.Marshal(review.Rights)
	if err != nil {
		t.Fatal(err)
	}
	for _, hidden := range []string{"private-", "review-user", "token=", "/Users/", "untrusted-alias", "unrelated.example", "ca_other", "cg_other", "cg_mail", "unrelated-login", "unrelated-token", "unbound-token", strings.Repeat("11", 32)} {
		if strings.Contains(string(serialized), hidden) {
			t.Errorf("access review exposed %q: %s", hidden, serialized)
		}
	}
}

func TestStoppedNoteAccessFingerprintFencesRelevantChanges(t *testing.T) {
	s := stoppedNoteAccessFixture(t)
	review := func() stoppedNoteAccessReview {
		return readStoppedNoteAccess(t, s, []string{"rp_review"}, []string{"ca_personal"})
	}
	before := review().Fingerprint
	for _, tc := range []struct{ name, change string }{
		{"alias ownership", "DELETE FROM RepositoryAlias WHERE alias LIKE '%/shared?%' AND repository_id='rp_other'"},
		{"actual alias value", "UPDATE RepositoryAlias SET alias='remote:replacement-alias' WHERE repository_id='rp_review'"},
		{"project grant", "UPDATE ConsoleRepositoryAccess SET mode='ro' WHERE account_id='ca_project' AND repository_id='rp_review'"},
		{"account role", "UPDATE ConsoleAccount SET role='member' WHERE id='ca_operator'"},
		{"account enabled", "UPDATE ConsoleAccount SET disabled=1 WHERE id='ca_project'"},
		{"account sign-in name", "UPDATE ConsoleAccount SET username='updated-login' WHERE id='ca_personal'"},
		{"authentication version", "UPDATE ConsoleAccount SET auth_version=auth_version+1 WHERE id='ca_personal'"},
		{"edit revision", "UPDATE ConsoleAccount SET edit_revision=edit_revision+1 WHERE id='ca_personal'"},
		{"host binding", "UPDATE HostToken SET host_id='replacement-host' WHERE name='fleet-token'"},
		{"host credential identity", "UPDATE HostToken SET digest=randomblob(32) WHERE name='fleet-token'"},
		{"host revocation", "UPDATE HostToken SET revoked_ms=2 WHERE name='fleet-token'"},
		{"host token name", "UPDATE HostToken SET name='updated-token' WHERE name='fleet-token'"},
		{"connector access scope", "UPDATE ConnectorGrant SET access_scopes='iris.read iris.handoffs.read' WHERE id='cg_project'"},
		{"connector grant removal", "DELETE FROM ConnectorGrant WHERE id='cg_project'"},
		{"project sharing", "UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0 WHERE repository_id='rp_review'"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			execAll(t, s, tc.change)
			after := review().Fingerprint
			if after == before {
				t.Fatal("changed access was not fenced")
			}
			before = after
		})
	}
}

func TestStoppedNoteReopenRejectsStaleAliasReview(t *testing.T) {
	file, _, _ := stoppedNoteFixture(t)
	reconcileStoppedNoteFixture(t, file, NoteLimits{Days: 30, Versions: 100})
	db := stoppedNoteFixtureDB(t, file)
	const alias = "remote:https://user:old-password@project.example/team/shared"
	stoppedNoteFixtureExec(t, db, "INSERT INTO RepositoryAlias(alias,repository_id) VALUES(?,'r'),(?,'r2')", alias, alias)

	scope := StoppedNoteScope{RepositoryID: "r2"}
	before, err := ReopenStoppedNotes(t.Context(), file, scope, "")
	if err != nil {
		t.Fatal(err)
	}
	for _, repo := range []string{"r", "r2"} {
		if !slices.Contains(before.Rights, StoppedNoteRight{Kind: "alias", ID: repo, Access: "remote:project.example/team/shared"}) {
			t.Fatalf("preview omitted ownership for %s: %+v", repo, before.Rights)
		}
	}

	// Changing just a legacy credential leaves the sanitized display
	// identical, but neither owner was reviewed under the new alias.
	stoppedNoteFixtureExec(t, db, "UPDATE RepositoryAlias SET alias=? WHERE alias=?", strings.Replace(alias, "old-password", "new-password", 1), alias)
	_, err = ReopenStoppedNotes(t.Context(), file, scope, before.Reviewed)
	var domain *Error
	if !errors.As(err, &domain) || domain.Code != "conflict" {
		t.Fatalf("changed alias did not invalidate earlier review: %v", err)
	}
	after, err := ReopenStoppedNotes(t.Context(), file, scope, "")
	if err != nil || before.Reviewed == after.Reviewed || !reflect.DeepEqual(before.Rights, after.Rights) {
		t.Fatalf("redacted preview or digest did not track the change: %+v (%v)", after, err)
	}
}

func TestStoppedNoteAccessPersonalReviewIgnoresProjectAccess(t *testing.T) {
	s := stoppedNoteAccessFixture(t)
	personal := func() stoppedNoteAccessReview {
		return readStoppedNoteAccess(t, s, nil, []string{"ca_personal"})
	}
	before := personal()
	want := []StoppedNoteRight{{Kind: "account", ID: "ca_personal", Access: "member", Name: "personal-login"}}
	if !reflect.DeepEqual(before.Rights, want) {
		t.Fatalf("personal review included unrelated access: %+v", before.Rights)
	}
	execAll(t, s,
		"DELETE FROM ConsoleRepositoryAccess WHERE account_id='ca_personal' AND repository_id='rp_other'",
		"UPDATE HostToken SET revoked_ms=2 WHERE name='fleet-token'",
		"DELETE FROM ConnectorGrant WHERE id='cg_project'",
		"UPDATE ConsoleAccount SET auth_version=auth_version+1 WHERE id='ca_other'")
	if after := personal(); !reflect.DeepEqual(after, before) {
		t.Fatalf("unrelated rights changed the personal review: %+v -> %+v", before, after)
	}
}

func TestStoppedNoteAccessReadFailureReturnsNoReview(t *testing.T) {
	s, _, file := testStore(t)
	execAll(t, s, "INSERT INTO Repository(id,root_commit) VALUES('rp_review','root')")
	fault := installFaultDriver(t, s, file)
	read := func() (review stoppedNoteAccessReview, err error) {
		err = s.readTransact(t.Context(), func(tx *transaction) error {
			var err error
			review, err = tx.stoppedNoteAccess([]string{"rp_review"}, nil)
			return err
		})
		return review, err
	}

	review, err := read()
	if err != nil || len(review.Rights) != 1 {
		t.Fatalf("fixture access read: %+v, %v", review, err)
	}
	query, lastStep := 0, 0
	for i, statement := range fault.trace {
		switch statement {
		case stoppedNoteAccessSQL:
			query = i + 1
		case "step result":
			lastStep = i + 1
		}
	}
	if query == 0 || lastStep <= query+1 {
		t.Fatal("fixture did not step through the access query")
	}
	for _, failAt := range []int{query, lastStep} {
		fault.at, fault.count = failAt, 0
		review, err = read()
		if !errors.Is(err, errStorageFault) || review.Fingerprint != "" || len(review.Rights) != 0 {
			t.Fatalf("fault %d returned a partial review: %+v, %v", failAt, review, err)
		}
	}
}

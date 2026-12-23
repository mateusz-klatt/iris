package store

import (
	"fmt"
	"strings"
	"testing"
)

func TestRepositoryNameStable(t *testing.T) {
	for _, remote := range []string{"https://example.com/team/shop.git", "git@example.com:team/shop.git", ""} {
		t.Run(remote, func(t *testing.T) {
			s, _, _ := testStore(t)
			r := Request{Client: "codex", Host: "host", SessionID: "first", Cwd: "/work/shop-a", Worktree: "/work/shop-a", RemoteURL: remote}
			first := call(t, s, "sessions", r)
			// A local-only repository joins by the same alias; global remotes join across worktrees.
			if remote != "" {
				r.Worktree = "/work/shop-z"
			}
			r.SessionID = "second"
			call(t, s, "sessions", r)
			var name string
			if err := s.db.QueryRow("SELECT name FROM Repository WHERE id=?", first["repository_id"]).Scan(&name); err != nil {
				t.Fatal(err)
			}
			want := "shop"
			if remote == "" {
				want = "shop-a"
			}
			if name != want {
				t.Fatalf("name=%q want %q", name, want)
			}
		})
	}
}

func TestRepositoryNamesWithAtSurviveRegistrationAndRestart(t *testing.T) {
	for _, tc := range []struct {
		name, worktree, remote string
	}{
		{"shop@v2", "/work/shop@v2", ""},
		{"foo@bar", "/work/mirror", "https://example.com/team/foo@bar.git"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			f := newConnectorFixture(t)
			holder := Request{Client: "codex", Host: "holder", SessionID: "shop", Cwd: tc.worktree,
				Worktree: tc.worktree, WorktreeID: "holder-dir", RemoteURL: tc.remote, Source: "hook"}
			registered := call(t, f.s, "sessions", holder)
			repo := registered["repository_id"].(string)
			if count(t, f.s, "SELECT COUNT(*) FROM Repository WHERE id=? AND name=?", repo, tc.name) != 1 {
				t.Fatal("registration discarded part of the repository name")
			}
			editor := Request{Client: "codex", Host: holder.Host, SessionID: "editor", Cwd: "/work/editor", Worktree: "/work/editor", Source: "hook"}
			editorRepo := call(t, f.s, "sessions", editor)["repository_id"].(string)
			plan := call(t, f.s, "merge", Request{FromRepository: repo, IntoRepository: editorRepo, DryRun: true})
			if plan["from_repository"].(map[string]any)["name"] != tc.name {
				t.Fatal("the merge plan lost the full repository name")
			}
			grantNamed(t, f.s, f.account, repo, "ro")
			tokens := f.tokens(t, ConnectorScopeRead, 0)
			connector := ConnectorPrincipalFor(tokens.AccessToken, connectorTestResource)
			assertName := func(out map[string]any) {
				t.Helper()
				for _, item := range out["repositories"].([]map[string]any) {
					if item["id"] == repo && item["name"] == tc.name {
						return
					}
				}
				t.Fatal("the repository projection lost the full name")
			}
			for boot := range 3 {
				if boot != 0 {
					f.s = restart(t, f.s, f.file, f.clock)
					if count(t, f.s, "SELECT COUNT(*) FROM Repository WHERE id=? AND name=?", repo, tc.name) != 1 {
						t.Fatal("startup changed a repository name supported by its checkout")
					}
				}
				h := call(t, f.s, "sessions", holder)
				holder.Generation = h["generation"].(int64)
				e := call(t, f.s, "sessions", editor)
				editor.Generation = e["generation"].(int64)
				editorProof := Request{ExecutionID: e["execution_id"].(string), Generation: editor.Generation}
				holderProof := Request{ExecutionID: h["execution_id"].(string), Generation: holder.Generation}
				if boot == 0 {
					call(t, f.s, "claim", claimRequest(holderProof, "hold", "file.go", "exact"))
				}
				assertName(call(t, f.s, "ui_overview", Request{}))
				out, err := f.s.CallAuthorized(t.Context(), connector, "ui_overview", Request{ConnectorIdentityOnly: true})
				if err != nil {
					t.Fatal("connector could not read repository identity")
				}
				assertName(out)
				group := ClaimGroup{Worktree: tc.worktree, WorktreeID: holder.WorktreeID, RemoteURL: tc.remote, Paths: []string{"file.go"}}
				for _, key := range []string{"original", fmt.Sprintf("boot-%d", boot)} {
					denied := call(t, f.s, "touch_files", filesTouch(editorProof, key, group))
					if denied["action"] != "deny" || !strings.Contains(denied["message"].(string), " in repository "+tc.name+" ") {
						t.Fatal("a fresh or cached refusal lost the full repository name")
					}
				}
			}
		})
	}
}

func TestStartupPreservesAtInNamesWithLegacyCheckoutEvidence(t *testing.T) {
	s, clock, file := testStore(t)
	fixtures := []struct{ id, name, alias, want string }{
		{"windows", "shop@v2", "local:builder:C:/work/shop@v2", "shop@v2"},
		{"remote", "foo@bar", "remote:example.com:8443/team/foo@bar", "foo@bar"},
		{"remote-with-colon", "no@colon", "remote:example.com/team/with:no@colon", "no@colon"},
		{"gitdir", "work@tree", `gitdir:builder:C:\work\work@tree\.git`, "work@tree"},
		{"gitdir-bare", "git@tree", `gitdir:builder:C:\shared\git@tree.git`, "git@tree"},
		{"checkout", "quo@ted", `checkout:"builder":"C:\\work\\quo@ted":"C:/another/.git":"literal:"`, "quo@ted"},
		{"checkout-normalized", "norm@al", `checkout:"builder":"/work/mirror":"/git/mirror":"remote:example.com/team/norm@al"`, "norm@al"},
		{"checkout-remote", "some@repo", oldCheckoutAlias(Request{Host: "builder", Worktree: "/work/mirror"}, oldPrivateRemote+"/some@repo.git"), "some@repo"},
		{"custom", "Owner@Label", "local:builder:/work/mirror", "Label"},
		{"malformed-checkout", "Owner@Other", `checkout:"builder":"/work/mirror"`, "Other"},
		{"untyped-checkout-remote", "path@label", `checkout:"builder":"/work/mirror":"":"untyped/path@label"`, "label"},
		{"outside", "outside git on user@host", "outside:user@host", "outside git on user@host"},
	}
	for _, row := range fixtures {
		if _, err := s.db.Exec("INSERT INTO Repository(id,root_commit,name) VALUES(?,'',?)", row.id, row.name); err != nil {
			t.Fatal("could not seed legacy repository")
		}
		if _, err := s.db.Exec("INSERT INTO RepositoryAlias VALUES(?,?)", row.alias, row.id); err != nil {
			t.Fatal("could not seed legacy repository alias")
		}
	}
	s = restart(t, s, file, clock)
	for _, row := range fixtures {
		if count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND name=?", row.id, row.want) != 1 {
			t.Errorf("startup did not apply the name evidence from %s", row.id)
		}
		if !strings.Contains(row.alias, fakeRemoteAuth) && count(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE repository_id=? AND alias=?", row.id, row.alias) != 1 {
			t.Errorf("startup changed an alias without a credential: %s", row.alias)
		}
	}
}

func TestStartupUsesExecutionAndWorktreeRemoteNameEvidence(t *testing.T) {
	s, clock, file := testStore(t)
	_, execRepo := register(t, s, "execution", `C:\work\some@shop`, "", "execution-root")
	if _, err := s.db.Exec("DELETE FROM RepositoryAlias WHERE repository_id=?", execRepo); err != nil {
		t.Fatal("could not isolate the execution as the source of a worktree name")
	}
	r := Request{Client: "codex", Host: "builder", SessionID: "private", Cwd: `C:\work\mirror`, Worktree: `C:\work\mirror`, WorktreeID: "directory",
		RemoteURL: cleanPrivateRemote + "/private@shop.git", RootCommit: "current", Source: "hook"}
	privateRepo := call(t, s, "sessions", r)["repository_id"].(string)
	if _, err := s.db.Exec("UPDATE WorktreeAlias SET remote_url=? WHERE host_id=? AND worktree_id=?", oldPrivateRemote+"/private@shop.git", r.Host, r.WorktreeID); err != nil {
		t.Fatal("could not seed a legacy remote with credentials")
	}
	for _, fixture := range []struct{ id, root, alias string }{
		{"different-root", "old", "local:builder:C:/work/mirror"},
		{"different-host", "current", "local:other:C:/work/mirror"},
	} {
		if _, err := s.db.Exec("INSERT INTO Repository(id,root_commit,name) VALUES(?,?,'private@shop')", fixture.id, fixture.root); err != nil {
			t.Fatal("could not seed a historical repository name")
		}
		if _, err := s.db.Exec("INSERT INTO RepositoryAlias VALUES(?,?)", fixture.alias, fixture.id); err != nil {
			t.Fatal("could not seed a historical worktree alias")
		}
	}
	for range 2 {
		s = restart(t, s, file, clock)
		if count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND name='some@shop' OR id=? AND name='private@shop'", execRepo, privateRepo) != 2 {
			t.Fatal("startup lost a name backed by a Windows execution or the cleaned worktree remote")
		}
		if count(t, s, "SELECT COUNT(*) FROM Repository WHERE id IN ('different-root','different-host') AND name='shop'") != 2 {
			t.Fatal("startup accepted name evidence from another repository's worktree")
		}
		if count(t, s, "SELECT COUNT(*) FROM WorktreeAlias WHERE remote_url=?", cleanPrivateRemote+"/private@shop.git") != 1 {
			t.Fatal("startup did not remove the credentials from the worktree remote")
		}
	}
}

func TestPathlessCredentialRemotesUseHostInRepositoryName(t *testing.T) {
	for _, remote := range []string{
		oldPrivateRemote,
		"https://" + "fake-user" + "@forge",
		"ssh://" + "git:fake-pass" + "@forge",
	} {
		if name := repositoryName(remote, "/work/shop@v2"); name != "forge" {
			t.Fatal("a pathless remote did not use the safe host name")
		}
	}
}

func TestStartupNeverLeavesANameEmpty(t *testing.T) {
	s, clock, file := testStore(t)
	_, repo := register(t, s, "trailing", "/work/shop", "", "")
	if _, err := s.db.Exec("UPDATE Repository SET name=? WHERE id=?", "fake-user@", repo); err != nil {
		t.Fatal("could not seed the name")
	}
	s = restart(t, s, file, clock)
	if count(t, s, "SELECT COUNT(*) FROM Repository WHERE id=? AND name='unnamed'", repo) != 1 {
		t.Fatal("a name that ends in an at sign lost its text")
	}
}

func TestRemotePathKeepsItsAtSign(t *testing.T) {
	if name := repositoryName("https://forge/at@sign.git", "/work/shop"); name != "at@sign" {
		t.Fatalf("name = %q", name)
	}
}

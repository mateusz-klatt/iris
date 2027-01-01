package store

import (
	"fmt"
	"maps"
	"slices"
	"strings"
	"testing"
	"time"
)

// recordHandoffs records n handoffs in repo.
func recordHandoffs(t *testing.T, s *Store, repo string, n int) {
	t.Helper()
	owner := noteOwner{id: repo}
	for i := range n {
		create := noteMutation{name: fmt.Sprint("task-", i), stream: s.stream, generation: currentNoteGeneration(t, s, owner)}
		if _, err := fixtureSave(t, s, owner, create, new("ready")); err != nil {
			t.Fatal(err)
		}
	}
}

// deleteHandoff deletes one handoff of repo, if it has any, and then finishes, as the note maintenance does.
func deleteHandoff(t *testing.T, s *Store, repo string) {
	t.Helper()
	if err := s.transact(t.Context(), "test_write", func(tx *transaction) error {
		if _, err := tx.exec("DELETE FROM ScopedNote WHERE id=(SELECT id FROM ScopedNote WHERE repository_id=? ORDER BY name LIMIT 1)", repo); err != nil {
			return err
		}
		return tx.finishNoteRetirement(repo)
	}); err != nil {
		t.Fatal(err)
	}
}

// closeHandoffs isolates repo, as a restore does.
const closeHandoffs = "UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1 WHERE repository_id=?"

// A project with handoffs ends for everybody in the commit that removes it. Its row goes with its last
// handoff, and in between it can't be told from a project that never existed.
func TestAProjectWithHandoffsEndsForEverybodyAtOnce(t *testing.T) {
	f := newConnectorFixture(t)
	s, clock := f.s, f.clock
	checkNoteLimits(t, s, NoteLimits{}, NoteLimits{30, 100})
	gone, _ := lostProject(t, s, clock, "gone")
	recordHandoffs(t, s, gone, 2)
	clock.advance(finishedHorizon)
	ended := clock.Now().UnixMilli()
	changed := s.Changes()
	if got := sweep(t, s); got["repositories"] != 1 {
		t.Fatal("want the project ended", got)
	}
	select {
	case <-changed:
	default:
		t.Fatal("the console was not told that the project ended")
	}
	clock.advance(time.Hour)
	if got := sweep(t, s); got["repositories"] != 0 {
		t.Fatal("the project ended twice", got)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM NoteDeletion n JOIN ScopedNote s ON s.id=n.note_id WHERE s.repository_id=? AND n.actor_id='system' AND n.deleted_ms=? AND n.action='retire'", gone, ended) != 2 {
		t.Fatal("the audit does not say who deleted the handoffs, and when")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM RepositoryAlias WHERE repository_id=?", gone) != 0 {
		t.Fatal("a session could still find the project")
	}

	// Each of these has to hold even if a hub older than the handoffs has given the row an alias again.
	const alias = "remote:example.invalid/gone"
	retentionWrite(t, s, "INSERT INTO RepositoryAlias VALUES(?,?)", alias, gone)
	sender, _ := session(t, s, 1)
	manager := newSessionAccount(t, s, "manager", "operator")
	operator := issueTestSession(t, s, manager, 2)
	assistant := ConnectorPrincipalFor(f.tokensFor(t, operator, ConnectorScopeRead, 3).AccessToken, connectorTestResource)
	for name, ask := range map[string]func(repo string) (map[string]any, error){
		"its contact": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "contact", Request{RepositoryID: repo})
		},
		"its claim scope": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "policy", Request{RepositoryID: repo, ClaimAutoScope: "worktree"})
		},
		"its policy": func(repo string) (map[string]any, error) {
			return nil, s.SetRepositoryPolicy(t.Context(), repo, "sensitive", "warn")
		},
		"its aliases": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "unalias", Request{RepositoryID: repo, Aliases: []string{alias}})
		},
		"a merge from it": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "merge", mergeRequest(repo, f.repo, true))
		},
		"a merge into it": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "merge", mergeRequest(f.repo, repo, true))
		},
		"mail to it": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "messages", sendTo(sender, "to-"+repo, "hello", "repo:"+repo))
		},
		"mail to its person": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "messages", sendTo(sender, "person-"+repo, "hello", "human:"+repo))
		},
		"mail from it": func(repo string) (map[string]any, error) {
			return s.Call(t.Context(), "ui_messages", Request{RepositoryID: repo, Key: "from-" + repo, To: []string{f.agent}, Body: "hello"})
		},
		"a person's mail from it": func(repo string) (map[string]any, error) {
			return s.CallConsole(t.Context(), operator, "ui_messages", Request{RepositoryID: repo, Key: "named-" + repo, To: []string{f.agent}, Subject: "s", Body: "hello"})
		},
		"its aliases in the console": func(repo string) (map[string]any, error) {
			return s.CallConsole(t.Context(), operator, "ui_repo_aliases", Request{RepositoryID: repo})
		},
		"its threads": func(repo string) (map[string]any, error) {
			return s.CallConsole(t.Context(), operator, "ui_threads", Request{RepositoryID: repo})
		},
		"its claims for an assistant": func(repo string) (map[string]any, error) {
			return s.CallAuthorized(t.Context(), assistant, "ui_claims", Request{RepositoryID: repo})
		},
		"its handoffs": func(repo string) (map[string]any, error) {
			return s.Notes(WithAuthorization(t.Context(), operator), "handoffs/list", NoteRequest{RepositoryID: repo})
		},
		"access to it": func(repo string) (map[string]any, error) {
			account := f.current(t)
			_, err := s.ReplaceConsoleAccess(t.Context(), account.ID, account.EditRevision, "member", false, []ConsoleGrant{{RepositoryID: repo, Mode: "ro"}})
			return nil, err
		},
	} {
		_, got := ask(gone)
		_, want := ask("rp_unknown")
		if want == nil {
			t.Fatal(name + ": an unknown project was not refused")
		}
		if got == nil || strings.ReplaceAll(got.Error(), gone, "rp_unknown") != want.Error() {
			t.Errorf("%s: got %v, want %v", name, got, want)
		}
	}
	listed := func(who Principal) []string {
		out, err := s.CallAuthorized(t.Context(), who, "ui_overview", Request{})
		if err != nil {
			t.Fatal(err)
		}
		// An assistant gets no aliases at all.
		all := fmt.Sprint(out["repositories"])
		if strings.Contains(all, alias) || who.Kind == ConsolePrincipal && !strings.Contains(all, "example.com/team/project") {
			t.Error("another project is listed with an alias of the one that has ended, or without its own", all)
		}
		var ids []string
		for _, row := range out["repositories"].([]map[string]any) {
			ids = append(ids, row["id"].(string))
		}
		return ids
	}
	for name, who := range map[string]Principal{"the console": operator, "an assistant": assistant} {
		if ids := listed(who); slices.Contains(ids, gone) || !slices.Contains(ids, f.repo) {
			t.Fatal(name, "lists the wrong projects", ids)
		}
	}

	// The same folder starts a new project, and nothing of the old one comes along.
	_, out := thirdReadRepository(t, s, "gone")
	fresh := out["repository_id"].(string)
	if fresh == gone || rowCount(t, s, `SELECT COUNT(*) FROM RepositoryNoteScope n WHERE repository_id=? AND isolated=0 AND pending='' AND mcp_read=1 AND mcp_update=1 AND sharing_review=0
 AND generation<>(SELECT generation FROM RepositoryNoteScope WHERE repository_id=?) AND NOT EXISTS (SELECT 1 FROM ScopedNote WHERE repository_id=n.repository_id)
 AND NOT EXISTS (SELECT 1 FROM ConsoleRepositoryAccess WHERE repository_id=n.repository_id)`, fresh, gone) != 1 {
		t.Fatal("the new project took over something of the old one")
	}
	recordHandoffs(t, s, fresh, 1)
	// Both have the same name now, and only one of them can get mail.
	call(t, s, "messages", sendTo(sender, "by-name", "hello", "repo:gone"))
	if rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE repository_id=? AND client='human'", fresh) != 1 {
		t.Fatal("mail to the project's name did not reach the new one")
	}
	retentionWrite(t, s, "DELETE FROM RepositoryAlias WHERE repository_id=?", gone)
	deleteHandoff(t, s, gone)
	if rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=?", gone) != 1 {
		t.Fatal("the row went before the last handoff")
	}
	deleteHandoff(t, s, gone)
	if rowCount(t, s, "SELECT (SELECT COUNT(*) FROM Repository WHERE id=?1)+(SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id=?1)+(SELECT COUNT(*) FROM pragma_foreign_key_check)", gone) != 0 {
		t.Fatal("something of the project is left")
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Repository r JOIN ScopedNote n ON n.repository_id=r.id WHERE r.id=?", fresh) != 1 {
		t.Fatal("the end of the old project changed the new one")
	}
}

// A silent project waits with its mailboxes while its handoffs are closed after a restore or being purged.
// A restore closes every project, also on a hub that never had handoffs, so an empty one doesn't wait.
func TestASilentProjectWaitsForItsHandoffs(t *testing.T) {
	for name, closed := range map[string]string{
		"closed by a restore": closeHandoffs,
		"being purged":        "UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id=?",
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			noted, mailbox := lostProject(t, s, clock, "noted")
			recordHandoffs(t, s, noted, 1)
			lostProject(t, s, clock, "empty")
			retentionWrite(t, s, strings.Replace(closeHandoffs, "=?", "<>?", 1), noted)
			retentionWrite(t, s, closed, noted)
			clock.advance(finishedHorizon)
			if got := sweep(t, s); got["agents"] != 1 || got["repositories"] != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Agent WHERE id=? AND retired_ms IS NULL", mailbox) != 1 {
				t.Fatal("want only the project without handoffs gone", got)
			}
			// The same holds for one that has been empty for long.
			retentionWrite(t, s, "DELETE FROM Execution")
			retentionWrite(t, s, "DELETE FROM Agent")
			retentionWrite(t, s, "UPDATE Repository SET empty_since_ms=0")
			if got := sweep(t, s); got["repositories"] != 0 {
				t.Fatal("the sweep took handoffs that are closed", got)
			}
			retentionWrite(t, s, "UPDATE RepositoryNoteScope SET isolated=0,pending=''")
			if got := sweep(t, s); got["repositories"] != 1 || rowCount(t, s, "SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id=? AND pending='retire'", noted) != 1 {
				t.Fatal("the project stayed when its handoffs were open again", got)
			}
		})
	}
}

// A project that has been empty for long goes even if somebody has set it up (ADR 006). With handoffs it
// stays as long as the setup does, because that came before the last check (ADR 057).
func TestSettingUpAProjectKeepsItsHandoffs(t *testing.T) {
	for name, tc := range map[string]struct{ keep, undo string }{
		"an account with access": {"INSERT INTO ConsoleRepositoryAccess SELECT a.id,r.id,'ro' FROM ConsoleAccount a,Repository r", "DELETE FROM ConsoleRepositoryAccess"},
		"a conflict action":      {"UPDATE Repository SET conflict_action='warn'", "UPDATE Repository SET conflict_action='deny'"},
		"a case policy":          {"UPDATE Repository SET case_policy='sensitive'", "UPDATE Repository SET case_policy='folded'"},
		"an auto claim scope":    {"UPDATE Repository SET auto_claim_scope='worktree'", "UPDATE Repository SET auto_claim_scope='repository'"},
		"handoffs not shared":    {"UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0", "UPDATE RepositoryNoteScope SET mcp_read=1,mcp_update=1"},
		"handoffs only to read":  {"UPDATE RepositoryNoteScope SET mcp_update=0", "UPDATE RepositoryNoteScope SET mcp_update=1"},
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			createTestConsoleAccount(t, s, "Reader", "member")
			noted, _ := lostProject(t, s, clock, "noted")
			recordHandoffs(t, s, noted, 1)
			plain, _ := lostProject(t, s, clock, "plain")
			for _, query := range []string{"DELETE FROM Execution", "DELETE FROM Agent", "UPDATE Repository SET empty_since_ms=0", tc.keep} {
				retentionWrite(t, s, query)
			}
			clock.advance(finishedHorizon)
			if got := sweep(t, s); got["repositories"] != 1 || rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id=?", plain) != 0 {
				t.Fatal("want only the project without handoffs gone", got)
			}
			if rowCount(t, s, "SELECT COUNT(*) FROM RepositoryNoteScope WHERE repository_id=? AND pending=''", noted) != 1 {
				t.Fatal("the handoffs are being deleted")
			}
			retentionWrite(t, s, tc.undo)
			if got := sweep(t, s); got["repositories"] != 1 {
				t.Fatal("the project stayed when nobody had set it up any more", got)
			}
		})
	}
}

// A hub older than the handoffs doesn't know that a project has ended. It can have given the row its
// aliases again. A session from there still starts a new project, and the next one finds that.
func TestAnEndedProjectTakesNoNewSession(t *testing.T) {
	checkout := Request{Client: "codex", Host: "read-host", Cwd: "/read/gone", Worktree: "/read/gone", CommonDir: "/read/gone/.git",
		RemoteURL: "https://example.invalid/gone.git", RootCommit: "gone", Source: "hook"}
	elsewhere, unknown, clone := checkout, checkout, checkout
	elsewhere.Worktree, elsewhere.CommonDir = "/read/elsewhere", "/read/elsewhere/.git"
	unknown.RemoteURL, unknown.RootCommit = "", ""
	clone.Worktree, clone.CommonDir, clone.RemoteURL, clone.OriginFolder = "/read/clone", "/read/clone/.git", "/read/gone", "/read/gone"
	for name, r := range map[string]Request{
		"its checkout":                       checkout,
		"another checkout of its remote":     elsewhere,
		"its checkout without a history yet": unknown,
		"a clone of its folder":              clone,
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			register := func(r Request, session string) string {
				r.SessionID = session
				return call(t, s, "sessions", r)["repository_id"].(string)
			}
			gone := register(checkout, "first")
			if joined := register(r, "second"); joined != gone {
				t.Fatal("the session didn't find the project while it lived")
			}
			recordHandoffs(t, s, gone, 1)
			clock.advance(time.Hour)
			call(t, s, "expire", Request{})
			retentionWrite(t, s, "CREATE TABLE OlderHub AS SELECT * FROM RepositoryAlias")
			clock.advance(finishedHorizon)
			if got := sweep(t, s); got["repositories"] != 1 {
				t.Fatal("want the project ended", got)
			}
			retentionWrite(t, s, "INSERT INTO RepositoryAlias SELECT * FROM OlderHub")

			fresh := register(r, "third")
			if fresh == gone || register(r, "fourth") != fresh {
				t.Fatal("the sessions are not together in a new project", gone, fresh)
			}
			if rowCount(t, s, `SELECT COUNT(*) FROM RepositoryNoteScope n WHERE repository_id=? AND pending='' AND mcp_update=1
 AND NOT EXISTS (SELECT 1 FROM ScopedNote WHERE repository_id=n.repository_id)`, fresh) != 1 {
				t.Fatal("the new project took over something of the old one")
			}
			if rowCount(t, s, `SELECT COUNT(*) FROM RepositoryNoteScope n WHERE repository_id=? AND pending='retire'
 AND NOT EXISTS (SELECT 1 FROM Agent WHERE repository_id=n.repository_id)`, gone) != 1 {
				t.Fatal("the old project is in use again")
			}
		})
	}
}

// The end of a project must not touch any other one, whatever the maintenance passes to it. What an older
// hub has added to an ended one stays too, and an account with access to it isn't signed out again.
func TestOnlyAnEndedProjectWithoutHandoffsLosesItsRow(t *testing.T) {
	// What the end of a project with handoffs leaves of it.
	const retire = "UPDATE RepositoryNoteScope SET pending='retire',mcp_read=0,mcp_update=0,sharing_review=1 WHERE repository_id='r'; "
	const unchanged = "it has ended"
	for name, setup := range map[string]string{
		unchanged:                        retire,
		"it hasn't ended":                "",
		"its purge has ended":            "UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id='r'",
		"an older hub used it":           retire + "INSERT INTO Agent(id,name,repository_id,host,client,worktree,slot) VALUES('p','p','r','operator','human','',1)",
		"an older hub gave it an alias":  retire + "INSERT INTO RepositoryAlias VALUES('remote:example.invalid/r','r')",
		"an older hub gave access to it": retire + "INSERT INTO ConsoleRepositoryAccess SELECT id,'r','ro' FROM ConsoleAccount",
		"an older hub set a claim scope": retire + "UPDATE Repository SET auto_claim_scope='worktree' WHERE id='r'",
		"an older hub set a case policy": retire + "UPDATE Repository SET case_policy='sensitive' WHERE id='r'",
		"an older hub set an action":     retire + "UPDATE Repository SET conflict_action='warn' WHERE id='r'",
	} {
		t.Run(name, func(t *testing.T) {
			s, _ := mutationFixture(t)
			issueTestSession(t, s, newSessionAccount(t, s, "person", "member"), 1)
			// A registration writes this policy. The column's default is another one, which would keep every row.
			retentionWrite(t, s, "UPDATE Repository SET case_policy='folded'; "+setup)
			before := databaseState(t, s)
			for _, repo := range []string{"r", "rp_unknown"} {
				deleteHandoff(t, s, repo)
			}
			if name == unchanged {
				if rowCount(t, s, "SELECT COUNT(*) FROM Repository WHERE id='r'") != 0 {
					t.Fatal("the row of an ended project is left")
				}
				return
			}
			if databaseState(t, s) != before {
				t.Fatal("the project changed")
			}
			// The owner can still remove it.
			call(t, s, "forget", Request{RepositoryID: "r"})
			if rowCount(t, s, "SELECT COUNT(*) FROM Repository") != 1 {
				t.Fatal("the project could not be forgotten")
			}
		})
	}
}

// forget deletes the handoffs of a project in whatever state they are. It changes nothing in an audit
// entry that is there already.
func TestForgettingAProjectDeletesItsHandoffs(t *testing.T) {
	for name, setup := range map[string]string{
		"in use":                "UPDATE RepositoryNoteScope SET pending='' WHERE repository_id=?",
		"with its own settings": "UPDATE Repository SET case_policy='sensitive',conflict_action='warn',auto_claim_scope='worktree' WHERE id=?",
		"not shared":            "UPDATE RepositoryNoteScope SET mcp_read=0,mcp_update=0 WHERE repository_id=?",
		"closed by a restore":   closeHandoffs,
		"a purge has begun":     "UPDATE RepositoryNoteScope SET pending='purge' WHERE repository_id=?; INSERT INTO NoteDeletion SELECT id,'ca_person',7,'purge' FROM ScopedNote",
		"the project has ended": "UPDATE RepositoryNoteScope SET pending='retire' WHERE repository_id=?; INSERT INTO NoteDeletion SELECT id,'system',7,'retire' FROM ScopedNote",
	} {
		t.Run(name, func(t *testing.T) {
			s, clock, _ := testStore(t)
			_, out := ended(t, s, "probe")
			repo := out["repository_id"].(string)
			recordHandoffs(t, s, repo, 2)
			retentionWrite(t, s, setup, repo)
			before := databaseState(t, s)
			plan := call(t, s, "forget", Request{RepositoryID: repo, DryRun: true})
			if databaseState(t, s) != before {
				t.Fatal("a dry run changed something")
			}
			done := call(t, s, "forget", Request{RepositoryID: repo})
			counts := done["counts"].(map[string]int)
			if !maps.Equal(counts, plan["counts"].(map[string]int)) || counts["ScopedNote"] != 2 || counts["NoteRevision"] != 2 || counts["Repository"] != 1 {
				t.Fatal("the answer does not tell what goes", plan, done)
			}
			if rowCount(t, s, "SELECT (SELECT COUNT(*) FROM Agent)+(SELECT COUNT(*) FROM Execution)+(SELECT COUNT(*) FROM RepositoryAlias)+(SELECT COUNT(*) FROM RepositoryNoteScope WHERE pending<>'retire')") != 0 {
				t.Fatal("only the handoffs and the row of the project may be left")
			}
			actor, at, action := "owner", clock.Now().UnixMilli(), "retire"
			if strings.Contains(setup, "'ca_person'") {
				actor, at, action = "ca_person", 7, "purge"
			} else if strings.Contains(setup, "'system'") {
				actor, at = "system", 7
			}
			if rowCount(t, s, "SELECT COUNT(*) FROM NoteDeletion WHERE actor_id=? AND deleted_ms=? AND action=?", actor, at, action) != 2 {
				t.Fatal("the audit does not say who deleted the handoffs first")
			}
			deleteHandoff(t, s, repo)
			deleteHandoff(t, s, repo)
			if rowCount(t, s, "SELECT COUNT(*) FROM Repository") != 0 {
				t.Fatal("the project is left")
			}
		})
	}
}

// Its handoffs belong to the project and not to the agent that wrote them.
func TestForgettingAnAgentKeepsItsHandoffs(t *testing.T) {
	s, _, _ := testStore(t)
	r, out := ended(t, s, "probe")
	repo := out["repository_id"].(string)
	recordHandoffs(t, s, repo, 1)
	if done := call(t, s, "forget", Request{Agent: agentName(out)}); done["counts"].(map[string]int)["ScopedNote"] != 0 {
		t.Fatal("forgetting an agent counted handoffs", done)
	}
	if rowCount(t, s, "SELECT COUNT(*) FROM Execution WHERE id=?", r.ExecutionID) != 0 || rowCount(t, s, "SELECT COUNT(*) FROM ScopedNote n JOIN RepositoryNoteScope s USING(repository_id) WHERE s.repository_id=? AND s.pending=''", repo) != 1 {
		t.Fatal("want the agent gone and its handoff kept")
	}
}

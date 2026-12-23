//go:build compat

package main

import (
	"database/sql"
	"fmt"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mateusz-klatt/iris/internal/compattest"
	"github.com/mateusz-klatt/iris/internal/config"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// A client of Iris 1.0.0 works with the token of a member's own computer (ADR 051): where the member may
// write, it registers, claims, watches and mails like any other. In another checkout its hooks let the
// edits go on, say why in the failure log, and leave nothing on the hub.
func TestCompatEnrolledClient(t *testing.T) {
	if _, child := compattest.RunUnderParent(t, "claude", os.Environ()); !child {
		return
	}
	root := compattest.RepoRoot(t)
	history := filepath.Join(t.TempDir(), "history")
	gitPath, err := exec.LookPath("git")
	if err != nil {
		t.Fatal(err)
	}
	cutoverGit(t, gitPath, root, "clone", "--shared", "--no-checkout", root, history)
	old := compattest.BuildHistorical(t, history, compattest.HistoricalRefs["v1.0.0"])

	live := newEnrollHub(t, true)
	team := newCutoverClient(t, old, gitPath, live.address, "team", "server", "owner-secret")
	team.register(t)
	repositories := func() (ids []string) {
		t.Helper()
		db, err := sql.Open("sqlite", live.db)
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = db.Close() }()
		rows, err := db.Query("SELECT id FROM Repository")
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = rows.Close() }()
		for rows.Next() {
			var id string
			if err = rows.Scan(&id); err != nil {
				t.Fatal(err)
			}
			ids = append(ids, id)
		}
		if err = rows.Err(); err != nil {
			t.Fatal(err)
		}
		return ids
	}
	known := repositories()
	if len(known) != 1 {
		t.Fatalf("the owner's session left the repositories %v", known)
	}
	if live.person, err = live.store.ReplaceConsoleAccess(t.Context(), live.person.ID, live.person.EditRevision, "member", false,
		[]store.ConsoleGrant{{RepositoryID: known[0], Mode: "rw"}}); err != nil {
		t.Fatal(err)
	}

	_, code := live.code(t)
	var computer struct {
		HostID string `json:"host_id"`
		Token  string `json:"token"`
	}
	if err = (&hubclient.Client{Config: codeTarget(live.address)}).Do(t.Context(), http.MethodPost, "/v1/enroll", map[string]string{"code": code}, &computer); err != nil {
		t.Fatal(err)
	}
	if !config.ValidHostID(computer.HostID) {
		t.Fatalf("the hub chose the host ID %q", computer.HostID)
	}
	member := newCutoverClient(t, old, gitPath, live.address, "member", computer.HostID, computer.Token)
	member.repo = team.repo // another checkout with that remote would have a root commit of its own
	member.exercise(t)

	other := newCutoverClient(t, old, gitPath, live.address, "elsewhere", computer.HostID, computer.Token)
	for _, call := range []struct{ event, file string }{{"SessionStart", ""}, {"PreToolUse", "file.txt"}} {
		compattest.InTime(t, func() string {
			out, run := other.hook(t, call.event, call.file)
			if cutoverHandle.MatchString(out) {
				t.Fatalf("a session starts in a repository that the member can't use: %s", out)
			}
			// Iris 1.0.0 logs the refusal without its code.
			if slices.Equal(run.Logged, []string{"hub request failed"}) {
				return ""
			}
			what := fmt.Sprintf("%s ran for %v and logged %q, want one refused request", call.event, run.Took, run.Logged)
			if !run.Late(true) {
				t.Fatal(what)
			}
			return what
		})
	}
	if after := repositories(); len(after) != 1 {
		t.Fatalf("the refused hooks left the repositories %v", after)
	}
}

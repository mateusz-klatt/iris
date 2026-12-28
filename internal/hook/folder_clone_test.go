package hook

import (
	"bytes"
	"encoding/json"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"

	"github.com/mateusz-klatt/iris/internal/guard"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/store"
)

// A clone of a local folder is the folder's project (#986). A session in it, an edit there from another
// project and a commit each tell the hub about the clone in a request of their own. So each of them gets a
// clone here that the hub hasn't heard of.
func TestAnyWorkInACloneMeetsTheClaimsOfItsFolder(t *testing.T) {
	t.Setenv("GIT_CONFIG_GLOBAL", os.DevNull)
	t.Setenv("GIT_CONFIG_NOSYSTEM", "1")
	base, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	git := func(args ...string) {
		t.Helper()
		if output, err := exec.Command("git", args...).CombinedOutput(); err != nil {
			t.Fatalf("git %v: %v\n%s", args, err, output)
		}
	}
	const target = "allowed.txt"
	write := func(checkout, text string) {
		t.Helper()
		if err := os.WriteFile(filepath.Join(checkout, target), []byte(text), 0600); err != nil {
			t.Fatal(err)
		}
		git("-C", checkout, "add", target)
	}
	shop, other := filepath.Join(base, "shop"), filepath.Join(base, "other")
	git("init", "-q", shop)
	git("init", "-q", other)
	write(shop, "before\n")
	git("-C", shop, "-c", "user.name=Test", "-c", "user.email=test@example.com", "commit", "-qm", "initial")
	clone := func(name string) string {
		t.Helper()
		path := filepath.Join(base, name)
		git("clone", "-q", shop, path)
		return path
	}

	db, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), nil)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	srv := httptest.NewUnstartedServer(nil)
	srv.Config.Handler = hub.New(db, "secret", []string{srv.Listener.Addr().String()})
	srv.Start()
	defer srv.Close()
	client := &hubclient.Client{Config: hubURL(srv.URL)}
	host, err := os.Hostname()
	if err != nil {
		t.Fatal(err)
	}
	edit := func(session, cwd, checkout string) Output {
		t.Helper()
		body, err := json.Marshal(map[string]any{
			"session_id": session, "cwd": cwd, "hook_event_name": "PreToolUse", "tool_name": "Write", "tool_use_id": "edit-by-" + session,
			"tool_input": map[string]string{"file_path": filepath.Join(checkout, target), "content": "after\n"},
		})
		if err != nil {
			t.Fatal(err)
		}
		return (Runner{
			ClientName: "claude", EventName: "PreToolUse", Stdin: bytes.NewReader(body),
			Getenv: func(string) string { return "" }, Hub: client, Host: func() string { return host },
			Ancestor: func() (proc.Ancestor, error) { return proc.Ancestor{}, nil }, after: never, logAfter: never, lockClock: stands,
		}).Run()
	}
	assertAllow(t, ClientClaude, edit("holder", shop, shop))

	own := clone("own")
	assertRealDeny(t, ClientClaude, edit("inside", own, own), target, "-shop")
	assertRealDeny(t, ClientClaude, edit("outside", other, clone("visited")), target, "-shop")
	committed := clone("committed")
	write(committed, "after\n")
	if report, err := guard.Classify(t.Context(), committed, client); err != nil || len(report.Conflicts) != 1 || report.Conflicts[0].Path != target {
		t.Errorf("the guard in the clone: %+v, %v", report, err)
	}
}

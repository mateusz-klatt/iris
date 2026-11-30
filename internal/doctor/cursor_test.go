package doctor

import (
	"context"
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

const wantCursorCLI = "{\"permissions\":{\"allow\":[\"Mcp(iris:whoami)\"],\"deny\":[]}}\n"

func TestCursorCLIAllowWritesExactlyWhoamiInsideTheRepo(t *testing.T) {
	root := t.TempDir()
	repo := filepath.Join(root, "repo")
	if err := os.Mkdir(repo, 0o700); err != nil {
		t.Fatal(err)
	}
	if err := cursorCLIAllow(repo); err != nil {
		t.Fatal(err)
	}
	path := filepath.Join(repo, ".cursor", "cli.json")
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if string(raw) != wantCursorCLI {
		t.Fatalf("cli.json is %q", raw)
	}
	var doc struct {
		Permissions struct {
			Allow []string `json:"allow"`
			Deny  []string `json:"deny"`
		} `json:"permissions"`
	}
	if err := json.Unmarshal(raw, &doc); err != nil {
		t.Fatal(err)
	}
	if len(doc.Permissions.Allow) != 1 || doc.Permissions.Allow[0] != "Mcp(iris:whoami)" || doc.Permissions.Deny == nil || len(doc.Permissions.Deny) != 0 {
		t.Fatalf("allow %#v deny %#v", doc.Permissions.Allow, doc.Permissions.Deny)
	}
	rel, err := filepath.Rel(repo, path)
	if err != nil || rel != filepath.Join(".cursor", "cli.json") {
		t.Fatalf("path %s is outside the scratch repo", path)
	}
	var files []string
	if err := filepath.Walk(root, func(p string, info os.FileInfo, err error) error {
		if err != nil {
			return err
		}
		if !info.IsDir() {
			files = append(files, p)
		}
		return nil
	}); err != nil {
		t.Fatal(err)
	}
	if len(files) != 1 || files[0] != path {
		t.Fatalf("files under the temp dir: %v", files)
	}
}

func TestCursorCLIAllowLeavesAnExistingFileUntouched(t *testing.T) {
	const before = "{\"permissions\":{\"allow\":[\"Mcp(iris:*)\"],\"deny\":[\"Mcp(iris:whoami)\"]}}\n"
	repo := t.TempDir()
	path := filepath.Join(repo, ".cursor", "cli.json")
	if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorCLIAllow(repo)
	if err == nil || !strings.Contains(err.Error(), path) || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "left alone") || !strings.Contains(err.Error(), "cursor-agent was not run") {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(path); readErr != nil || string(got) != before {
		t.Fatalf("existing file changed: %q %v", got, readErr)
	}

	t.Run("directory", func(t *testing.T) {
		repo := t.TempDir()
		path := filepath.Join(repo, ".cursor", "cli.json")
		if err := os.MkdirAll(path, 0o700); err != nil {
			t.Fatal(err)
		}
		marker := filepath.Join(path, "keep.txt")
		if err := os.WriteFile(marker, []byte("keep\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		err := cursorCLIAllow(repo)
		if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "left alone") {
			t.Fatal(err)
		}
		if got, readErr := os.ReadFile(marker); readErr != nil || string(got) != "keep\n" {
			t.Fatalf("directory was replaced: %q %v", got, readErr)
		}
	})

	t.Run("symlink", func(t *testing.T) {
		root := t.TempDir()
		repo := filepath.Join(root, "repo")
		outside := filepath.Join(root, "outside.json")
		const outsideBody = "outside the scratch repo\n"
		if err := os.Mkdir(repo, 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(outside, []byte(outsideBody), 0o600); err != nil {
			t.Fatal(err)
		}
		if err := os.Mkdir(filepath.Join(repo, ".cursor"), 0o700); err != nil {
			t.Fatal(err)
		}
		symlinkTo(t, outside, filepath.Join(repo, ".cursor", "cli.json"))
		err := cursorCLIAllow(repo)
		if err == nil || !strings.Contains(err.Error(), "already exists") || !strings.Contains(err.Error(), "left alone") {
			t.Fatal(err)
		}
		if got, readErr := os.ReadFile(outside); readErr != nil || string(got) != outsideBody {
			t.Fatalf("symlink target changed: %q %v", got, readErr)
		}
	})
}

func TestCursorCLIAllowDoesNotReplaceAnObstructingFile(t *testing.T) {
	repo := t.TempDir()
	blocked := filepath.Join(repo, ".cursor")
	const before = "not a directory\n"
	if err := os.WriteFile(blocked, []byte(before), 0o600); err != nil {
		t.Fatal(err)
	}
	err := cursorCLIAllow(repo)
	if err == nil || !strings.Contains(err.Error(), "could not write") || !strings.Contains(err.Error(), "cursor-agent was not run") || !strings.Contains(err.Error(), filepath.Join(blocked, "cli.json")) {
		t.Fatal(err)
	}
	if got, readErr := os.ReadFile(blocked); readErr != nil || string(got) != before {
		t.Fatalf("obstructing file changed: %q %v", got, readErr)
	}
}

func TestOnlyCursorApprovesWhoamiForALiveRun(t *testing.T) {
	spec := liveClients[integrate.Cursor]
	if spec.approve == nil || spec.model != "auto" {
		t.Fatal("cursor does not pre-approve whoami on its named model")
	}
	for _, name := range integrate.Names {
		if name == integrate.Cursor {
			continue
		}
		if liveClients[name].approve != nil {
			t.Fatalf("%s writes a cursor permission file", name)
		}
	}
	args := spec.args(spec.model, "prompt")
	want := []string{"-p", "--trust", "--model", "auto", "prompt"}
	if strings.Join(args, "\n") != strings.Join(want, "\n") {
		t.Fatalf("%q", args)
	}
}

func TestLiveCursorPermissionStaysInsideTheScratchRepo(t *testing.T) {
	for _, tc := range []struct {
		name, client string
		present      bool
	}{
		{name: "cursor", client: integrate.Cursor, present: true},
		{name: "claude", client: integrate.Claude, present: false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			work, tmp := liveScratchParent(t)
			report := filepath.Join(work, "report")
			t.Setenv("IRIS_FAKE_CURSOR_REPORT", report)
			t.Setenv("IRIS_FAKE_LIVE_NAME", tc.client)
			plan := fakePlan(t, "full")
			plan.Client = tc.client
			res := RunLive(context.Background(), LiveOptions{Timeout: time.Minute}, plan)
			if !res.OK() {
				t.Fatalf("%+v", res)
			}
			body, cwd, present := readCursorReport(t, report)
			if present != tc.present {
				t.Fatalf("present %v, report body %q cwd %s", present, body, cwd)
			}
			if !pathInside(tmp, cwd) {
				t.Fatalf("client cwd %s is outside the temp dir %s", cwd, tmp)
			}
			if tc.present && (body != wantCursorCLI || !pathInside(cwd, filepath.Join(cwd, ".cursor", "cli.json"))) {
				t.Fatalf("body %q cwd %s", body, cwd)
			}
			left, err := os.ReadDir(tmp)
			if err != nil || len(left) != 0 {
				t.Fatalf("scratch temp left %v err %v", left, err)
			}
		})
	}
}

func TestLiveCursorRefusesAnExistingPermissionFile(t *testing.T) {
	work, _ := liveScratchParent(t)
	const before = "{\"keep\":true}\n"
	kept := filepath.Join(work, "kept.json")
	ran := false
	res := RunLive(context.Background(), LiveOptions{
		Timeout: time.Minute,
		prepare: func(repo string) {
			path := filepath.Join(repo, ".cursor", "cli.json")
			if err := os.MkdirAll(filepath.Dir(path), 0o700); err != nil {
				t.Fatal(err)
			}
			if err := os.WriteFile(path, []byte(before), 0o600); err != nil {
				t.Fatal(err)
			}
			if err := os.Link(path, kept); err != nil {
				t.Fatal(err)
			}
		},
		Run: func(context.Context, string, []string, string, []string) ([]byte, error) {
			ran = true
			return nil, nil
		},
	}, LivePlan{Client: integrate.Cursor, Binary: "cursor-agent", Model: "auto"})
	if ran || res.HookFired || res.ClaimReached || res.ToolsAnswered || res.FileEdited {
		t.Fatalf("cursor-agent ran: %+v", res)
	}
	if !strings.Contains(res.Detail, "already exists") || !strings.Contains(res.Detail, "left alone") || !strings.Contains(res.Detail, "cursor-agent was not run") || !strings.Contains(res.Detail, filepath.Join(".cursor", "cli.json")) {
		t.Fatalf("%+v", res)
	}
	if strings.Contains(res.Detail, "could not write") || strings.Contains(res.Detail, "client failed") || strings.Contains(res.Detail, "client output") || strings.Contains(res.Detail, "scratch hub") {
		t.Fatalf("refusal was not the whole result: %q", res.Detail)
	}
	if got, err := os.ReadFile(kept); err != nil || string(got) != before {
		t.Fatalf("existing cli.json changed: %q %v", got, err)
	}
}

func liveScratchParent(t *testing.T) (work, tmp string) {
	t.Helper()
	resolved, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	work = resolved
	tmp = filepath.Join(work, "tmp")
	if err := os.Mkdir(tmp, 0o700); err != nil {
		t.Fatal(err)
	}
	for _, name := range []string{"TMPDIR", "TMP", "TEMP"} {
		t.Setenv(name, tmp)
	}
	return work, tmp
}

func readCursorReport(t *testing.T, path string) (body, cwd string, present bool) {
	t.Helper()
	raw, err := os.ReadFile(path)
	if err != nil {
		t.Fatal(err)
	}
	if rest, ok := strings.CutPrefix(string(raw), "absent\n"); ok {
		return "", strings.TrimSuffix(rest, "\n"), false
	}
	body, cwd, ok := strings.Cut(string(raw), "\n--\n")
	if !ok {
		t.Fatalf("report %q", raw)
	}
	return body, strings.TrimSuffix(cwd, "\n"), true
}

func pathInside(parent, child string) bool {
	rel, err := filepath.Rel(filepath.Clean(parent), filepath.Clean(child))
	return err == nil && rel != "." && rel != ".." && !strings.HasPrefix(rel, ".."+string(filepath.Separator))
}

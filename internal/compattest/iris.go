//go:build compat

// Package compattest builds pinned Iris versions and starts live SQLite hubs for compatibility tests.
package compattest

import (
	"bufio"
	"bytes"
	"encoding/json"
	"io"
	"net/http"
	"os"
	"os/exec"
	"path/filepath"
	"runtime"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

type Ref struct {
	Name   string
	Commit string
}

var (
	compatHostHome       = os.Getenv("HOME")
	compatHostGOPATH     = os.Getenv("GOPATH")
	compatHostGoModCache = os.Getenv("GOMODCACHE")
)

var HistoricalRefs = map[string]Ref{
	"v1.9.4":  {Name: "v1.9.4", Commit: "f45a989a7915e055fe02ad51227701398c0f41c8"},
	"v1.8.2":  {Name: "v1.8.2", Commit: "415a2cfedf1581be8fef8fb3bcf210a2985d4d2b"},
	"v1.0.0":  {Name: "v1.0.0", Commit: "4e9e00e868496f6c47cb5f2eb893a0c0c0997f1e"},
	"v0.1.15": {Name: "v0.1.15", Commit: "6deecd0c26d9bfdd9bf01dfd376acc23739cd26f"},
	"stage1a": {Name: "stage1a", Commit: "02ed40ec73102fb178298dbc5057b9729d2da592"},
	"m1":      {Name: "m1", Commit: "90546a36ce0ea340d5b47776be1574851f6f45cd"},
}

func RepoRoot(t *testing.T) string {
	t.Helper()
	out, err := exec.Command("git", "rev-parse", "--show-toplevel").CombinedOutput()
	if err != nil {
		t.Fatalf("git rev-parse --show-toplevel: %v\n%s", err, out)
	}
	return strings.TrimSpace(string(out))
}

func BuildHistorical(t *testing.T, root string, ref Ref) string {
	t.Helper()
	wt, removeWT := HistoricalWorktree(t, root, ref)
	defer removeWT()
	return buildIris(t, wt, ref.Name)
}

func HistoricalWorktree(t *testing.T, root string, ref Ref) (string, func()) {
	t.Helper()
	wt := filepath.Join(t.TempDir(), "wt-"+ref.Name)
	var removeOnce sync.Once
	removeWT := func() {
		removeOnce.Do(func() {
			_, _ = exec.Command("git", "-C", root, "worktree", "remove", "--force", wt).CombinedOutput()
		})
	}
	t.Cleanup(removeWT)

	if out, err := exec.Command("git", "-C", root, "worktree", "add", "--detach", wt, ref.Commit).CombinedOutput(); err != nil {
		t.Fatalf("git worktree add %s (%s): %v\n%s", ref.Name, ref.Commit, err, out)
	}
	return wt, removeWT
}

func BuildCurrent(t *testing.T) string {
	t.Helper()
	return buildIris(t, RepoRoot(t), "current")
}

// BuildPackageDriver builds the tests of a package at ref with one file from this tree added, so
// that a test driver here runs against the package's code from then. A Ref without a commit builds
// this tree.
func BuildPackageDriver(t *testing.T, root string, ref Ref, pkg, driver string) string {
	t.Helper()
	source := filepath.Join(pkg, driver)
	dir := t.TempDir()
	bin := filepath.Join(dir, filepath.Base(pkg)+".test")
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	args := []string{"test", "-c", "-tags", "compat", "-modcacherw", "-buildvcs=false", "-o", bin}
	buildDir := root
	if ref.Commit != "" {
		wt, remove := HistoricalWorktree(t, root, ref)
		defer remove()
		// Go discovers the package under the physical working directory.
		// Match that path even when TMPDIR uses an alias such as macOS /var.
		var err error
		buildDir, err = filepath.EvalSymlinks(wt)
		if err != nil {
			t.Fatalf("resolve historical worktree: %v", err)
		}
		overlay, err := json.Marshal(map[string]map[string]string{
			"Replace": {filepath.Join(buildDir, source): filepath.Join(root, source)},
		})
		if err != nil {
			t.Fatal(err)
		}
		file := filepath.Join(dir, "overlay.json")
		if err := os.WriteFile(file, overlay, 0o600); err != nil {
			t.Fatal(err)
		}
		args = append(args, "-overlay", file)
	}
	cmd := exec.Command("go", append(args, "./"+pkg)...)
	cmd.Dir = buildDir
	cmd.Env = GoEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build %s driver %s: %v\n%s", pkg, ref.Name, err, out)
	}
	return bin
}

func buildIris(t *testing.T, dir, name string) string {
	t.Helper()
	bin := filepath.Join(t.TempDir(), "iris-"+name)
	if runtime.GOOS == "windows" {
		bin += ".exe"
	}
	cmd := exec.Command("go", "build", "-modcacherw", "-buildvcs=false", "-trimpath", "-o", bin, "./cmd/iris")
	cmd.Dir = dir
	cmd.Env = GoEnv()
	if out, err := cmd.CombinedOutput(); err != nil {
		t.Fatalf("build iris %s: %v\n%s", name, err, out)
	}
	return bin
}

func GoEnv() []string {
	env := make([]string, 0, len(os.Environ())+3)
	for _, kv := range os.Environ() {
		if !strings.HasPrefix(kv, "CGO_ENABLED=") && !strings.HasPrefix(kv, "GOMODCACHE=") && !strings.HasPrefix(kv, "GOPATH=") {
			env = append(env, kv)
		}
	}
	if compatHostGOPATH != "" {
		env = append(env, "GOPATH="+compatHostGOPATH)
	} else if compatHostHome != "" {
		env = append(env, "GOPATH="+filepath.Join(compatHostHome, "go"))
	}
	if compatHostGoModCache != "" {
		env = append(env, "GOMODCACHE="+compatHostGoModCache)
	}
	return append(env, "CGO_ENABLED=0")
}

type LiveHub struct {
	URL       string
	TokenFile string
	Stop      func()
}

const HubHost = "historical.iris.test"

type liveTransport struct{}

func (liveTransport) RoundTrip(r *http.Request) (*http.Response, error) {
	req := r.Clone(r.Context())
	req.Host = HubHost
	return http.DefaultTransport.RoundTrip(req)
}

func (h *LiveHub) Client() *hubclient.Client {
	return &hubclient.Client{
		Config: hubclient.EnvConfig{Getenv: func(key string) string {
			switch key {
			case "IRIS_HUB_URL":
				return h.URL
			case "IRIS_TOKEN_FILE":
				return h.TokenFile
			default:
				return ""
			}
		}},
		HTTP: &http.Client{Transport: liveTransport{}, Timeout: 5 * time.Second},
	}
}

func StartHubAt(t *testing.T, bin, hubDir string) *LiveHub {
	t.Helper()
	dbPath := filepath.Join(hubDir, "iris.db")
	tokenPath := filepath.Join(hubDir, "hub.token")
	cmd := exec.Command(bin, "serve", "--listen", "127.0.0.1:0", "--allowed-hosts", HubHost, "--db", dbPath, "--token-file", tokenPath)
	cmd.Env = ScrubEnv(os.Environ())
	cmd.Stdout = io.Discard
	stderr, err := cmd.StderrPipe()
	if err != nil {
		t.Fatal(err)
	}
	if err := cmd.Start(); err != nil {
		t.Fatalf("start %s: %v", bin, err)
	}

	listenCh := make(chan string, 1)
	var logs bytes.Buffer
	var logsMu sync.Mutex
	drainDone := make(chan struct{})
	go func() {
		defer close(drainDone)
		scanner := bufio.NewScanner(stderr)
		for scanner.Scan() {
			line := scanner.Text()
			logsMu.Lock()
			logs.WriteString(line)
			logs.WriteByte('\n')
			logsMu.Unlock()
			if strings.HasPrefix(line, "Iris listening on ") {
				select {
				case listenCh <- strings.TrimSpace(strings.TrimPrefix(line, "Iris listening on ")):
				default:
				}
			}
		}
	}()

	exited := make(chan struct{})
	var exitErr error
	go func() {
		<-drainDone
		exitErr = cmd.Wait()
		close(exited)
	}()

	var stopOnce sync.Once
	stop := func() {
		stopOnce.Do(func() {
			if runtime.GOOS == "windows" {
				_ = cmd.Process.Kill()
			} else if err := cmd.Process.Signal(os.Interrupt); err != nil {
				_ = cmd.Process.Kill()
			}
			select {
			case <-exited:
				if runtime.GOOS != "windows" && exitErr != nil {
					t.Errorf("iris %s exited with error: %v", bin, exitErr)
				}
			case <-time.After(10 * time.Second):
				_ = cmd.Process.Kill()
				<-exited
			}
		})
	}
	t.Cleanup(stop)

	var addr string
	select {
	case addr = <-listenCh:
	case <-exited:
		logsMu.Lock()
		msg := logs.String()
		logsMu.Unlock()
		t.Fatalf("iris exited early (%v):\n%s", exitErr, msg)
	case <-time.After(15 * time.Second):
		stop()
		logsMu.Lock()
		msg := logs.String()
		logsMu.Unlock()
		t.Fatalf("timed out waiting for historical iris listen line:\n%s", msg)
	}

	return &LiveHub{
		URL:       "http://" + addr,
		TokenFile: tokenPath,
		Stop:      stop,
	}
}

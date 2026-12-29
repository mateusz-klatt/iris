//go:build linux

package store

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"testing"
	"time"

	"golang.org/x/sys/unix"
)

type searchMeasureConfig struct {
	Mode                         string
	Repos, Cross, Batch, Samples int
	Agents                       bool
}

func searchMeasureSettings(mode string) (searchMeasureConfig, error) {
	c := searchMeasureConfig{Mode: mode, Repos: 25, Cross: 5, Batch: 500, Samples: 100, Agents: true}
	switch mode {
	case "smoke":
		c.Repos, c.Samples, c.Agents = 5, 2, false
	case "synthetic":
	case "backup":
		c.Repos, c.Cross, c.Samples = 4, 0, 10
	default:
		return c, errors.New("invalid measurement mode")
	}
	for _, option := range []struct {
		key    string
		value  *int
		values []int
	}{
		{"BATCH", &c.Batch, []int{250, 500, 1000}},
		{"REPOS", &c.Repos, []int{25, 55, 100, 200}},
		{"CROSS", &c.Cross, []int{5, 30}},
	} {
		raw := os.Getenv("IRIS_SEARCH_" + option.key)
		if raw == "" {
			continue
		}
		v, err := strconv.Atoi(raw)
		if err != nil || !slices.Contains(option.values, v) || mode != "synthetic" && option.key != "BATCH" {
			return c, errors.New("invalid measurement setting")
		}
		*option.value = v
	}
	if mode == "synthetic" && os.Getenv("IRIS_SEARCH_SKIP_AGENTS") == "1" {
		c.Agents = false
	}
	return c, nil
}

// Only the supervisor knows the input path. It owns the temporary directory
// even if the worker stalls in SQLite. No worker output is forwarded.
func TestMeasureSearch(t *testing.T) {
	mode := os.Getenv("IRIS_MEASURE_SEARCH")
	if mode == "" {
		t.Skip("see docs/research/search-measurement.md")
	}
	if mode == "worker" {
		if err := searchMeasureWorker(); err != nil {
			t.Fatal("measurement failed")
		}
		return
	}
	cfg, err := searchMeasureSettings(mode)
	if err != nil {
		t.Fatal(err)
	}
	input := os.Getenv("IRIS_SEARCH_BACKUP")
	if (input != "") != (mode == "backup") {
		t.Fatal("only backup mode takes a backup file")
	}
	dir, err := os.MkdirTemp("", "iris-search-")
	if err != nil {
		t.Fatal("cannot allocate private scratch directory")
	}
	defer func() {
		if os.RemoveAll(dir) != nil {
			t.Error("could not remove scratch directory")
		}
	}()
	binary, err := os.Executable()
	if err != nil {
		t.Fatal("cannot locate test binary")
	}
	deadline := 5 * time.Minute
	if mode == "synthetic" {
		deadline = 15 * time.Minute
	}
	ctx, cancel := context.WithTimeout(t.Context(), deadline)
	defer cancel()
	output, err := os.CreateTemp(dir, "metrics-")
	if err != nil {
		t.Fatal("cannot create metrics file")
	}
	defer func() { _ = output.Close() }()
	raw, err := json.Marshal(cfg)
	if err != nil {
		t.Fatal("cannot encode settings")
	}
	cmd := exec.CommandContext(ctx, "/usr/bin/nice", "-n", "15", binary, "-test.run=^TestMeasureSearch$", "-test.timeout=0")
	cmd.Dir = dir
	cmd.Env = []string{"GOMAXPROCS=1", "HOME=" + dir, "TMPDIR=" + dir, "IRIS_MEASURE_SEARCH=worker", "IRIS_SEARCH_SETTINGS=" + string(raw)}
	cmd.ExtraFiles = []*os.File{output}
	if input != "" {
		f, err := openSearchBackup(input)
		if err != nil {
			t.Fatal("expected a standalone, regular Iris backup with no sidecars")
		}
		defer func() { _ = f.Close() }()
		cmd.ExtraFiles = append(cmd.ExtraFiles, f)
	}
	if err = cmd.Run(); err != nil {
		if ctx.Err() != nil {
			t.Fatal("measurement exceeded deadline")
		}
		t.Fatal("worker stopped before completing the measurement")
	}
	if _, err = output.Seek(0, io.SeekStart); err != nil {
		t.Fatal("cannot read metrics")
	}
	data, err := io.ReadAll(io.LimitReader(output, 1<<20))
	if err != nil || !json.Valid(data) {
		t.Fatal("invalid report")
	}
	t.Logf("IRIS_SEARCH_RESULT %s", data)
	var status struct{ FailedStage string }
	if json.Unmarshal(data, &status) != nil || status.FailedStage != "" {
		t.Fatal("measurement incomplete")
	}
}

func openSearchBackup(name string) (*os.File, error) {
	for _, suffix := range []string{"-journal", "-wal", "-shm"} {
		if _, err := os.Lstat(name + suffix); !errors.Is(err, os.ErrNotExist) {
			return nil, errors.New("backup has a sidecar")
		}
	}
	f, err := os.OpenFile(name, os.O_RDONLY|unix.O_NOFOLLOW|unix.O_NONBLOCK, 0)
	if err != nil {
		return nil, err
	}
	st, err := f.Stat()
	if err != nil || !st.Mode().IsRegular() || st.Size() == 0 {
		_ = f.Close()
		return nil, errors.New("invalid backup file")
	}
	return f, nil
}

func searchMeasureWorker() error {
	var cfg searchMeasureConfig
	if err := json.Unmarshal([]byte(os.Getenv("IRIS_SEARCH_SETTINGS")), &cfg); err != nil {
		return err
	}
	out := os.NewFile(3, "metrics")
	if out == nil {
		return errors.New("no metrics file")
	}
	defer func() { _ = out.Close() }()
	report := map[string]any{}
	start := time.Now()
	stage, err := runSearchMeasurement(context.Background(), cfg, report)
	if err != nil {
		report["FailedStage"] = stage
	}
	report["total_ms"] = time.Since(start).Milliseconds()
	return json.NewEncoder(out).Encode(report)
}

func measureFTS(n int) string { return "MeasureFTS" + strconv.Itoa(n) }

func measureStats(d []time.Duration) any {
	if len(d) == 0 {
		return map[string]int{"count": 0}
	}
	v := slices.Clone(d)
	slices.Sort(v)
	at := func(n int) float64 { return float64(v[(len(v)*n-1)/100]) / float64(time.Millisecond) }
	return map[string]any{"count": len(v), "p50_ms": at(50), "p90_ms": at(90), "p99_ms": at(99), "max_ms": at(100)}
}

type measureSpan struct{ Body, Commit, Hold, Wait time.Duration }

func measureSpans(spans []measureSpan) any {
	var b, c, h, w []time.Duration
	for _, v := range spans {
		b = append(b, v.Body)
		c = append(c, v.Commit)
		h = append(h, v.Hold)
		w = append(w, v.Wait)
	}
	return map[string]any{"callback": measureStats(b), "commit": measureStats(c), "hold": measureStats(h), "wait": measureStats(w)}
}

// Same writer, connection and transaction mode as transact. Only the test
// writes use this path. There are no subscribers or post-commit callbacks.
func measureWrite(ctx context.Context, s *Store, f func(*transaction) error) (span measureSpan, err error) {
	started := time.Now()
	if err = s.mu.lock(ctx); err != nil {
		return
	}
	acquired := time.Now()
	span.Wait = acquired.Sub(started)
	defer func() { span.Hold = time.Since(acquired); s.mu.Unlock() }()
	conn, err := s.db.Conn(ctx)
	if err != nil {
		return span, err
	}
	defer func() { _ = conn.Close() }()
	defer func() { _, _ = conn.ExecContext(context.Background(), "ROLLBACK") }()
	if _, err = conn.ExecContext(ctx, "BEGIN IMMEDIATE"); err != nil {
		return
	}
	start := time.Now()
	err = f(&transaction{conn: conn, ctx: ctx, s: s})
	span.Body = time.Since(start)
	if err != nil {
		return
	}
	start = time.Now()
	_, err = conn.ExecContext(context.WithoutCancel(ctx), "COMMIT")
	span.Commit = time.Since(start)
	return
}

func runSearchMeasurement(ctx context.Context, c searchMeasureConfig, r map[string]any) (string, error) {
	dir, err := os.MkdirTemp("", "data-")
	if err != nil {
		return "directory", err
	}
	defer func() { _ = os.RemoveAll(dir) }()
	path := filepath.Join(dir, "fixture.db")
	synthetic := c.Mode != "backup"
	if !synthetic {
		if err = cloneSearchBackup(ctx, path); err != nil {
			return "backup", err
		}
	}
	s, err := Open(path, nil)
	if err != nil {
		return "open", err
	}
	defer func() {
		if s != nil {
			_ = s.Close()
		}
	}()
	r["batch"] = c.Batch
	r["cross_percent_synthetic"] = c.Cross
	if r["source"], err = searchFixture(ctx, s, c); err != nil {
		return "fixture", err
	}
	if r["scope"], err = searchSize(ctx, s, path); err != nil {
		return "scope", err
	}
	if r["shared_writes"], err = measureWrites(ctx, s, false, c.Samples); err != nil {
		return "shared writes", err
	}
	if r["before_build"], err = searchSize(ctx, s, path); err != nil {
		return "baseline", err
	}
	if r["build"], err = measureBuild(ctx, s, c.Batch, synthetic); err != nil {
		return "build", err
	}
	if r["built"], err = searchSize(ctx, s, path); err != nil {
		return "built size", err
	}
	if err = s.Close(); err != nil {
		return "close", err
	}
	// Evict only the scratch file from the page cache. The kernel may
	// ignore this hint, especially on tmpfs. Never drop global caches.
	file, err := os.Open(path)
	if err != nil {
		return "cold reopen", err
	}
	r["eviction_hint_accepted"] = unix.Fadvise(int(file.Fd()), 0, 0, unix.FADV_DONTNEED) == nil
	if err = file.Close(); err != nil {
		return "cold reopen", err
	}
	for _, key := range []string{"reopen", "warm_reopen"} {
		start := time.Now()
		s, err = Open(path, nil)
		if err != nil {
			return key, err
		}
		if r[key], err = measureSearchStartup(ctx, s, time.Since(start)); err != nil {
			return key, err
		}
		if key == "reopen" {
			if err = s.Close(); err != nil {
				return "close", err
			}
		}
	}
	if r["scoped_writes"], err = measureWrites(ctx, s, true, c.Samples); err != nil {
		return "scoped writes", err
	}
	if r["incremental"], err = searchSize(ctx, s, path); err != nil {
		return "incremental", err
	}
	if r["backup"], err = searchBackupChecks(ctx, s, path); err != nil {
		return "vacuum", err
	}
	// Only the two deletion gaps separate these sizes from incremental.
	// Merging repositories changes the number and contents of the indexes.
	if r["after_forget"], err = searchSize(ctx, s, path); err != nil {
		return "after forget", err
	}
	if err = optimizeSearchIndexes(ctx, s); err != nil {
		return "optimize", err
	}
	if r["optimized"], err = searchSize(ctx, s, path); err != nil {
		return "optimized", err
	}
	if synthetic {
		if r["mutations"], err = measureMutations(ctx, s, c.Batch); err != nil {
			return "mutations", err
		}
		if r["after_merge"], err = searchSize(ctx, s, path); err != nil {
			return "after merge", err
		}
	}
	if r["invalidation"], err = measureDrop(ctx, s); err != nil {
		return "invalidation", err
	}
	if c.Agents {
		if r["agent_search"], err = measureAgentLimits(ctx, s, c); err != nil {
			return "agent search", err
		}
	}
	return "", nil
}

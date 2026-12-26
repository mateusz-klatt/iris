package watch

import (
	"context"
	"database/sql"
	"fmt"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/backup"
	"github.com/mateusz-klatt/iris/internal/binding"
	"github.com/mateusz-klatt/iris/internal/hub"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/store"
)

// restoringHub serves one address whose store a test can replace with a restored copy, as an
// operator does by restoring a backup while clients keep their state. While paused it answers
// 503, so a monitor keeps what it remembers and retries.
type restoringHub struct {
	server  *httptest.Server
	current atomic.Pointer[hub.Hub]
	paused  atomic.Bool
	mu      sync.Mutex
	streams []net.Conn
}

func newRestoringHub(t *testing.T, s *store.Store) *restoringHub {
	t.Helper()
	r := &restoringHub{}
	r.server = httptest.NewUnstartedServer(http.HandlerFunc(func(w http.ResponseWriter, req *http.Request) {
		if r.paused.Load() {
			http.Error(w, "restoring", http.StatusServiceUnavailable)
			return
		}
		r.current.Load().ServeHTTP(w, req)
	}))
	// A monitor's socket is hijacked from the server, so closing the store does not end it:
	// the test ends it, as a hub that stops for a restore does.
	r.server.Config.ConnState = func(c net.Conn, state http.ConnState) {
		if state == http.StateHijacked {
			r.mu.Lock()
			r.streams = append(r.streams, c)
			r.mu.Unlock()
		}
	}
	r.serve(s)
	r.server.Start()
	t.Cleanup(r.server.Close)
	return r
}

func (r *restoringHub) serve(s *store.Store) {
	h := hub.New(s, "token", []string{r.server.Listener.Addr().String()})
	h.PingInterval = 20 * time.Millisecond
	r.current.Store(h)
}

// stop pauses the address and ends every monitor socket.
func (r *restoringHub) stop() {
	r.paused.Store(true)
	r.mu.Lock()
	defer r.mu.Unlock()
	for _, c := range r.streams {
		_ = c.Close()
	}
	r.streams = nil
}

// restore stops the hub, closes its store and serves a copy of the backup at the same address, still
// paused. An unmarked copy is one made some other way than `iris admin backup`.
func (r *restoringHub) restore(t *testing.T, live *store.Store, backup string, marked bool) realHub {
	t.Helper()
	r.stop()
	_ = live.Close()
	path := filepath.Join(t.TempDir(), "restored.db")
	raw, err := os.ReadFile(backup)
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(path, raw, 0o600); err != nil {
		t.Fatal(err)
	}
	if !marked {
		unmark(t, path)
	}
	restored, err := store.Open(path, nil)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = restored.Close() })
	if restored.Restored() != marked {
		t.Fatalf("restored %v, marked %v", restored.Restored(), marked)
	}
	r.serve(restored)
	return realHub{restored, r.server.URL}
}

func within(t *testing.T, what string, ok func() bool) {
	t.Helper()
	for deadline := time.Now().Add(30 * time.Second); !ok(); time.Sleep(5 * time.Millisecond) {
		if time.Now().After(deadline) {
			t.Fatalf("%s never happened", what)
		}
	}
}

func cursorOf(v any) int64 {
	switch n := v.(type) {
	case int64:
		return n
	case int:
		return int64(n)
	}
	return -1
}

// A monitor whose cursor is ahead of attention committed after a restore. It reconnects only
// once the restored hub's high-water mark has passed that cursor, so the cursor rule of ADR 006
// decision 7 cannot tell the hub went back. Two messages wait for it then: one whose attention
// is at or below its cursor, and one above. On a backup's marked copy the hub runs on a new
// stream, so the monitor is reset and announces both. On an unmarked copy it keeps the stream
// and announces only the one above its cursor: the gap the restore marker closes, which an
// unmarked copy still has.
func TestARestoredHubAnnouncesMailBelowAMonitorsCursor(t *testing.T) {
	for _, marked := range []bool{true, false} {
		t.Run(map[bool]string{true: "marked", false: "unmarked"}[marked], func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			livePath := filepath.Join(dir, "live.db")
			live, err := store.Open(livePath, nil)
			if err != nil {
				t.Fatal(err)
			}
			// The restore closes it; this closes it on an earlier failure too, so that Windows can
			// remove the directory.
			t.Cleanup(func() { _ = live.Close() })
			rh := newRestoringHub(t, live)
			h := realHub{live, rh.server.URL}
			registerRepo := func(at realHub, id string, gen int64) (string, int64) {
				out := at.call(t, "sessions", store.Request{Client: "claude", Host: "host", SessionID: id, Cwd: "/repo", Worktree: "/repo", Generation: gen})
				return out["execution_id"].(string), out["generation"].(int64)
			}
			sender, senderGen := registerRepo(h, "sender", 0)
			reader, readerGen := registerRepo(h, "reader", 0)
			other, otherGen := registerRepo(h, "other", 0)
			name := h.agentName(t, reader)
			saved := filepath.Join(dir, "backup.db")
			if err := backup.Run(ctx, livePath, saved, io.Discard); err != nil {
				t.Fatal(err)
			}
			// After the backup: claim/release cycles advance reader's per-agent cursor far beyond
			// the backup's high-water mark without adding unread mail (ADR 048).
			for i := range 10 {
				h.call(t, "claim", store.Request{ExecutionID: sender, Generation: senderGen, Key: fmt.Sprint("uc", i), Path: fmt.Sprint("bump-u", i), Kind: "exact"})
				h.call(t, "release", store.Request{ExecutionID: sender, Generation: senderGen, All: true})
			}
			out := &lines{}
			var remembered atomic.Int64
			r := &Runner{
				Resolver: &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{url: rh.server.URL}}, Client: "claude", Host: "host", Getenv: func(key string) string {
					if key == "IRIS_EXECUTION" {
						return reader
					}
					return ""
				}},
				Output: out,
				// A short window, so the line after the restore is not held behind the one before.
				Window:       time.Millisecond,
				Backoff:      5 * time.Millisecond,
				checkpointed: func(cursor int64) { remembered.Store(cursor) },
			}
			runCtx, stop := context.WithCancel(ctx)
			done := make(chan struct{})
			go func() { defer close(done); _ = r.Run(runCtx) }()
			t.Cleanup(func() { stop(); <-done })
			h.call(t, "messages", store.Request{ExecutionID: sender, Generation: senderGen, Key: "m1", To: []string{name}, Body: "before"})
			// The reader's own latest attention. The hub-wide high-water mark can be past it, after
			// an event the reader is not sent, and the monitor then never saves that far.
			attention := func(at realHub) int64 {
				var cursor int64
				for _, e := range at.call(t, "events", store.Request{ExecutionID: reader})["events"].([]map[string]any) {
					if e["kind"] == "inbox_changed" {
						cursor = cursorOf(e["cursor"])
					}
				}
				return cursor
			}
			m1 := attention(h)
			if m1 <= 0 {
				t.Fatalf("m1's attention is at %d", m1)
			}
			within(t, "the live announcement and its save", func() bool {
				return strings.Contains(out.String(), "1 new message") && remembered.Load() >= m1
			})
			R := remembered.Load()

			// The restore: the hub stops, the backup's copy goes in its place, sessions reattach.
			hb := rh.restore(t, live, saved, marked)
			for _, s := range []struct {
				id  string
				gen int64
			}{{"sender", senderGen}, {"reader", readerGen}, {"other", otherGen}} {
				registerRepo(hb, s.id, s.gen)
			}
			// m2's attention lands at or below the monitor's cursor. Unrelated mail then moves the
			// high-water mark past that cursor, so m3's attention lands above it.
			hb.call(t, "messages", store.Request{ExecutionID: sender, Generation: senderGen, Key: "m2", To: []string{name}, Body: "after"})
			A := attention(hb)
			for i := 0; cursorOf(hb.call(t, "events", store.Request{ExecutionID: reader})["high_water"]) <= R; i++ {
				hb.call(t, "claim", store.Request{ExecutionID: other, Generation: otherGen, Key: fmt.Sprint("vc", i), Path: fmt.Sprint("bump-v", i), Kind: "exact"})
				hb.call(t, "release", store.Request{ExecutionID: other, Generation: otherGen, All: true})
			}
			hb.call(t, "messages", store.Request{ExecutionID: sender, Generation: senderGen, Key: "m3", To: []string{name}, Body: "later"})
			B := attention(hb)
			if A <= 0 || A > R || R >= B {
				t.Fatalf("the case needs 0 < A ≤ R < B: A %d, R %d, B %d", A, R, B)
			}
			before := len(out.String())
			rh.paused.Store(false)
			// The monitor saves a cursor at or past B only once every line up to it is out.
			within(t, "the monitor's save past m3", func() bool { return remembered.Load() >= B })
			want := map[bool]string{true: "Iris: 2 new messages. Use the inbox tool.\n", false: "Iris: 1 new message. Use the inbox tool.\n"}[marked]
			if said := out.String()[before:]; said != want {
				t.Fatalf("after the restore the monitor said %q, want %q", said, want)
			}
		})
	}
}

// An unmarked copy keeps the stream and takes the sequence back. A monitor that reconnects while its
// cursor is still ahead of that history is reset below it. It must save its positions from there on:
// the restored hub knows only the cursor saved before the backup, so a monitor started later for the
// same session would otherwise announce again everything that came after it.
//
// A monitor also saves a position as soon as its line is out, and a line it held when the hub
// stopped comes out during the outage. That save can reach the restored hub before the reset
// reaches the monitor, and it must not hide the positions saved after it.
func TestAMonitorResetBelowItsCursorStillSavesWhatItAnnounces(t *testing.T) {
	for _, early := range []bool{false, true} {
		t.Run(fmt.Sprint("old position saved first=", early), func(t *testing.T) {
			ctx := context.Background()
			dir := t.TempDir()
			livePath := filepath.Join(dir, "live.db")
			live, err := store.Open(livePath, nil)
			if err != nil {
				t.Fatal(err)
			}
			t.Cleanup(func() { _ = live.Close() })
			rh := newRestoringHub(t, live)
			h := realHub{live, rh.server.URL}
			// register starts a session in a checkout, or reattaches it when it names its generation.
			register := func(at realHub, id string, gen int64) (string, int64) {
				out := at.call(t, "sessions", store.Request{Client: "claude", Host: "host", SessionID: id, Cwd: "/repo", Worktree: "/repo", Generation: gen})
				return out["execution_id"].(string), out["generation"].(int64)
			}
			sender, senderGen := register(h, "sender", 0)
			reader, readerGen := register(h, "reader", 0)
			name := h.agentName(t, reader)
			clock := &testClock{at: time.Unix(1_800_000_000, 0)}
			mail := func(at realHub, key string) {
				// Past the window of the line before, so the monitor announces this mail as its frame arrives.
				clock.Add(time.Minute)
				at.call(t, "messages", store.Request{ExecutionID: sender, Generation: senderGen, Key: key, To: []string{name}, Body: key})
			}
			type monitor struct {
				out   lines
				saved atomic.Int64
				seen  atomic.Pointer[Frame] // its line is out, and any save it allowed is done
				stop  func()
			}
			// start runs `iris watch` for the reader's session, as its client does each time it starts one.
			start := func() *monitor {
				m := &monitor{}
				r := &Runner{
					Resolver: &binding.Resolver{Hub: &hubclient.Client{Config: testConfig{url: rh.server.URL}}, Client: "claude", Host: "host", Getenv: func(key string) string {
						if key == "IRIS_EXECUTION" {
							return reader
						}
						return ""
					}},
					Output:       &m.out,
					Backoff:      5 * time.Millisecond,
					Now:          clock.Now,
					received:     func(f Frame) { m.seen.Store(&f) },
					checkpointed: func(cursor int64) { m.saved.Store(cursor) },
				}
				runCtx, cancel := context.WithCancel(ctx)
				done := make(chan struct{})
				go func() { defer close(done); _ = r.Run(runCtx) }()
				m.stop = func() { cancel(); <-done }
				t.Cleanup(m.stop)
				return m
			}
			first := start()
			mail(h, "m0")
			within(t, "the first announcement and its save", func() bool { return first.saved.Load() > 0 })
			saved := filepath.Join(dir, "backup.db")
			if err := backup.Run(ctx, livePath, saved, io.Discard); err != nil {
				t.Fatal(err)
			}
			// After the backup: claim/release cycles advance reader's per-agent cursor ahead of
			// everything this test commits after the restore without adding unread mail (ADR 048).
			for i := range 10 {
				h.call(t, "claim", store.Request{ExecutionID: sender, Generation: senderGen, Key: fmt.Sprint("uc", i), Path: fmt.Sprint("bump-u", i), Kind: "exact"})
				h.call(t, "release", store.Request{ExecutionID: sender, Generation: senderGen, All: true})
			}
			mail(h, "m1")
			m1 := cursorOf(h.call(t, "events", store.Request{ExecutionID: reader})["high_water"])
			within(t, "the second announcement and its save", func() bool { return first.saved.Load() >= m1 })
			ahead := first.saved.Load()

			hb := rh.restore(t, live, saved, false)
			register(hb, "sender", senderGen)
			register(hb, "reader", readerGen)
			clock.Add(time.Minute)
			if early {
				hb.call(t, "events", store.Request{ExecutionID: reader, Generation: readerGen, ConsumerID: "iris-watch", After: ahead})
			}
			rh.paused.Store(false)
			const line = "Iris: 1 new message. Use the inbox tool.\n"
			within(t, "the reset's announcement of m0", func() bool { return first.out.String() == strings.Repeat(line, 3) })
			mail(hb, "m2")
			within(t, "m2's frame", func() bool { return first.seen.Load().Cursor < ahead })
			if said := first.out.String(); said != strings.Repeat(line, 4) {
				t.Fatalf("the monitor said %q", said)
			}
			first.stop()

			// Nothing new for the reader. The release is an event the next monitor is sent, but no wake, so
			// once that monitor has dealt with it, it has said everything it is going to say.
			hb.call(t, "touch", store.Request{ExecutionID: sender, Generation: senderGen, ToolCallID: "edit", Paths: []string{"a.go"}})
			hb.call(t, "release", store.Request{ExecutionID: sender, Generation: senderGen, All: true})
			second := start()
			within(t, "the release's frame", func() bool {
				f := second.seen.Load()
				return f != nil && f.Kind == "claim_released" || second.out.String() != ""
			})
			if said := second.out.String(); said != "" {
				t.Fatalf("a monitor started after the restore repeated %q", said)
			}
		})
	}
}

// unmark deletes the restore marker from the copy at path, which no hub has open, as a copy made
// some other way than `iris admin backup` would lack it.
func unmark(t *testing.T, path string) {
	t.Helper()
	db, _ := sql.Open("sqlite", path)
	defer func() { _ = db.Close() }()
	if _, err := db.Exec("DELETE FROM RestoreMarker"); err != nil {
		t.Fatal(err)
	}
}

package hook

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"path/filepath"
	"strings"
	"sync"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/proc"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

func TestSessionsRecallGeneration(t *testing.T) {
	parent := t.TempDir()
	token := filepath.Join(parent, "hub.token")
	s := NewSessions(token)

	// Missing directory and file report absent without creating anything.
	if gen, present, err := s.RecallGeneration("claude", "s1"); gen != 0 || present || err != nil {
		t.Fatalf("missing file: gen=%d present=%v err=%v", gen, present, err)
	}
	if _, err := os.Stat(s.Dir()); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("RecallGeneration created sessions directory: %v", err)
	}
	if gen, present, err := s.RecallGeneration("", "s1"); gen != 0 || present || err != nil {
		t.Fatalf("empty client: gen=%d present=%v err=%v", gen, present, err)
	}
	if gen, present, err := s.RecallGeneration("claude", ""); gen != 0 || present || err != nil {
		t.Fatalf("empty session: gen=%d present=%v err=%v", gen, present, err)
	}

	// Valid generation written by hook memory is recalled accurately.
	s.memory.Remember("claude", "s1", 4)
	if gen, present, err := s.RecallGeneration("claude", "s1"); gen != 4 || !present || err != nil {
		t.Fatalf("valid file: gen=%d present=%v err=%v", gen, present, err)
	}

	// Malformed contents report present=true with ErrInvalidGeneration.
	for _, raw := range []string{"", "0\n", "-3\n", "abc\n", "4\nextra\n"} {
		if err := os.WriteFile(s.memory.name("claude", "bad"), []byte(raw), 0o600); err != nil {
			t.Fatal(err)
		}
		gen, present, err := s.RecallGeneration("claude", "bad")
		if gen != 0 || !present || !errors.Is(err, ErrInvalidGeneration) {
			t.Fatalf("malformed %q: gen=%d present=%v err=%v", raw, gen, present, err)
		}
	}

	// An unreadable entry (directory at the session's path) reports ErrInvalidGeneration.
	if err := os.Mkdir(s.memory.name("claude", "dir"), 0o700); err != nil {
		t.Fatal(err)
	}
	if gen, present, err := s.RecallGeneration("claude", "dir"); gen != 0 || !present || !errors.Is(err, ErrInvalidGeneration) {
		t.Fatalf("directory entry: gen=%d present=%v err=%v", gen, present, err)
	}
}

func TestBindingProofDamageRecordsTheLocalPath(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	s := NewTestSessions(token, nil, never)
	if gen, ended, err := s.RecallBindingGeneration("claude", "s"); gen != 0 || ended != 0 || err != nil {
		t.Fatalf("missing proof: generation %d, ended through %d, %v", gen, ended, err)
	}
	s.memory.Remember("claude", "s", 3)
	if gen, ended, err := s.RecallBindingGeneration("claude", "s"); gen != 3 || ended != 0 || err != nil {
		t.Fatalf("readable proof: generation %d, ended through %d, %v", gen, ended, err)
	}
	path := s.memory.name("claude", "s")
	if err := os.WriteFile(path, []byte("damaged\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if gen, ended, err := s.RecallBindingGeneration("claude", "s"); gen != 0 || ended != 0 || !errors.Is(err, ErrInvalidGeneration) {
		t.Fatalf("damaged proof: generation %d, ended through %d, %v", gen, ended, err)
	}
	assertRecallObservation(t, token, "damaged generation proof at "+path)
}

func TestBindingEndMarkerReadErrorRecordsTheLocalPath(t *testing.T) {
	token := filepath.Join(t.TempDir(), "hub.token")
	s := NewTestSessions(token, nil, never)
	s.memory.Remember("claude", "s", 4)
	marker := s.memory.name("claude", "s") + ".ended"
	if err := os.Mkdir(marker, 0o700); err != nil {
		t.Fatal(err)
	}
	if _, err := os.ReadFile(marker); err == nil || errors.Is(err, os.ErrNotExist) {
		t.Fatalf("fixture did not produce a non-NotExist read error: %v", err)
	}
	if gen, ended, err := s.RecallBindingGeneration("claude", "s"); gen != 4 || ended != 0 || !errors.Is(err, ErrInvalidGeneration) {
		t.Fatalf("unreadable ended marker with live proof: generation %d, ended through %d, %v", gen, ended, err)
	}
	assertRecallObservation(t, token, DamagedGenerationProof+" at "+marker) // gitleaks:allow (a test observation token and path, not a credential)
}

func TestBindingRecallKeepsLiveProofAndEndedThroughSeparate(t *testing.T) {
	s := NewSessions(filepath.Join(t.TempDir(), "hub.token"))
	if gen, ended, err := s.RecallBindingGeneration("claude", ""); gen != 0 || ended != 0 || err != nil {
		t.Fatalf("unknown session: generation %d, ended through %d, %v", gen, ended, err)
	}
	s.memory.Remember("claude", "s", 3)
	s.memory.Forget("claude", "s", 3)
	if gen, ended, err := s.RecallBindingGeneration("claude", "s"); gen != 0 || ended != 3 || err != nil {
		t.Fatalf("ended session: generation %d, ended through %d, %v", gen, ended, err)
	}
	s.memory.Remember("claude", "s", 4)
	if gen, ended, err := s.RecallBindingGeneration("claude", "s"); gen != 4 || ended != 3 || err != nil {
		t.Fatalf("new session: generation %d, ended through %d, %v", gen, ended, err)
	}
}

// PeekBindingGeneration answers as RecallBindingGeneration does, in every state of the two files. But it
// writes nothing, not even that one of them is damaged.
func TestPeekingAtAGenerationLeavesNothingBehind(t *testing.T) {
	for name, c := range map[string]struct {
		live, ended string
		damaged     bool
	}{
		"no files":            {},
		"a live session":      {live: "3\n"},
		"an ended session":    {ended: "3\n"},
		"both files":          {live: "4\n", ended: "3\n"},
		"a damaged session":   {live: "three\n", ended: "3\n", damaged: true},
		"a damaged end":       {live: "4\n", ended: "-3\n", damaged: true},
		"an empty generation": {live: "\n", damaged: true},
	} {
		t.Run(name, func(t *testing.T) {
			token := filepath.Join(t.TempDir(), "hub.token")
			s := NewTestSessions(token, nil, never)
			if err := os.MkdirAll(s.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			path := s.memory.name("claude", "s")
			for file, text := range map[string]string{path: c.live, path + ".ended": c.ended} {
				if text == "" {
					continue
				}
				if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
			}
			before := filesBelow(t, filepath.Dir(token))
			live, ended, err := s.PeekBindingGeneration("claude", "s")
			if after := filesBelow(t, filepath.Dir(token)); !maps.Equal(after, before) {
				t.Errorf("peeking changed the files\n%q\nto\n%q", before, after)
			}
			if (err != nil) != c.damaged || err != nil && !errors.Is(err, ErrInvalidGeneration) {
				t.Errorf("damaged %v: %v", c.damaged, err)
			}
			recalledLive, recalledEnded, recallErr := s.RecallBindingGeneration("claude", "s")
			if live != recalledLive || ended != recalledEnded || !errors.Is(recallErr, err) {
				t.Errorf("peeking gives %d, %d, %v and recalling %d, %d, %v", live, ended, err, recalledLive, recalledEnded, recallErr)
			}
			if recorded := !maps.Equal(filesBelow(t, filepath.Dir(token)), before); recorded != c.damaged {
				t.Errorf("recalling recorded something: %v, want %v", recorded, c.damaged)
			}
		})
	}
}

// PeekExact answers as InspectEvidence does, in every state of the three files. But InspectEvidence takes the
// sessions lock: it creates the lock file, refreshes its time and waits for a hook that holds it. PeekExact does
// none of this, and it doesn't make the directory either.
func TestPeekingAtAnExactRecordTakesNoLock(t *testing.T) {
	record, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginShim, Generation: 3,
		ExecutionID: testExecutionID("b"), PriorGeneration: 2, PriorExecutionID: testExecutionID("a"),
	})
	if err != nil {
		t.Fatal(err)
	}
	lately, longAgo := time.Now().Add(-2*sessionTimeRefreshAge), time.Now().Add(-2*memoryAge)
	for name, c := range map[string]struct {
		live, ended, record string
		written             time.Time
		want                sessionproof.Snapshot
		waits               bool // half a second, so one state has to do
	}{
		"no files": {written: lately, want: sessionproof.Snapshot{
			GenerationState: sessionproof.FileAbsent, RecordState: sessionproof.FileAbsent, EndedState: sessionproof.FileAbsent,
		}},
		"a child": {waits: true, written: lately, live: "3\n", record: string(record), want: sessionproof.Snapshot{
			Generation: 3, GenerationState: sessionproof.FileValid, RecordState: sessionproof.FileValid, EndedState: sessionproof.FileAbsent,
		}},
		"a child of a session that has ended": {written: lately, live: "3\n", record: string(record), ended: "2\n", want: sessionproof.Snapshot{
			Generation: 3, GenerationState: sessionproof.FileValid, RecordState: sessionproof.FileValid, Ended: 2, EndedState: sessionproof.FileValid,
		}},
		"an end that is old enough to go": {written: longAgo, ended: "2\n", want: sessionproof.Snapshot{
			GenerationState: sessionproof.FileAbsent, RecordState: sessionproof.FileAbsent, Ended: 2, EndedState: sessionproof.FileValid,
		}},
		"damaged files": {written: lately, live: "three\n", record: "{}\n", ended: "-2\n", want: sessionproof.Snapshot{
			GenerationState: sessionproof.FileDamaged, RecordState: sessionproof.FileDamaged, EndedState: sessionproof.FileDamaged,
		}},
	} {
		t.Run(name, func(t *testing.T) {
			s := NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), nil, never)
			path := s.memory.name("claude", "s")
			c.want.BasePath = path
			if c.want.RecordState == sessionproof.FileValid {
				if c.want.Record, err = sessionproof.DecodeRecord(record); err != nil {
					t.Fatal(err)
				}
			}
			// files has the size and the time of each file. A hook that holds the lock doesn't let others read it.
			files := func() map[string]string {
				t.Helper()
				paths, err := filepath.Glob(filepath.Join(s.Dir(), "*"))
				if err != nil {
					t.Fatal(err)
				}
				found := map[string]string{}
				for _, path := range paths {
					info, err := os.Stat(path)
					if err != nil {
						t.Fatal(err)
					}
					found[path] = fmt.Sprint(info.Size(), info.ModTime())
				}
				return found
			}
			peeks := func(when string) {
				t.Helper()
				before := files()
				if snap, err := s.PeekExact("claude", "s", time.Time{}); err != nil || snap != c.want {
					t.Errorf("%s: %+v, %v\nwant %+v", when, snap, err, c.want)
				}
				if after := files(); !maps.Equal(after, before) {
					t.Errorf("%s: peeking changed the files\n%v\nto\n%v", when, before, after)
				}
				if _, err := s.PeekExact("claude", "s", time.Now().Add(-time.Second)); !errors.Is(err, os.ErrDeadlineExceeded) {
					t.Errorf("%s: after the deadline: %v", when, err)
				}
			}
			if c.live+c.ended+c.record == "" {
				peeks("without a directory")
				if _, err := os.Lstat(s.Dir()); !errors.Is(err, os.ErrNotExist) {
					t.Errorf("peeking made the directory: %v", err)
				}
			}
			if err := os.MkdirAll(s.Dir(), 0o700); err != nil {
				t.Fatal(err)
			}
			age := func(path string) {
				t.Helper()
				if err := os.Chtimes(path, c.written, c.written); err != nil {
					t.Fatal(err)
				}
			}
			for file, text := range map[string]string{path: c.live, path + ".ended": c.ended, path + ".execution": c.record} {
				if text == "" {
					continue
				}
				if err := os.WriteFile(file, []byte(text), 0o600); err != nil {
					t.Fatal(err)
				}
				age(file)
			}
			peeks("nobody has made the lock file")

			lock := filepath.Join(s.Dir(), sessionsLock)
			inspects := func() {
				t.Helper()
				if snap, err := s.InspectEvidence("claude", "s", time.Time{}, true, false); err != nil || snap != c.want {
					t.Errorf("inspecting gives %+v, %v\nwant %+v", snap, err, c.want)
				}
				if info, err := os.Stat(lock); err != nil || needsTimeRefresh(info.ModTime(), time.Now()) {
					t.Errorf("inspecting didn't touch the lock file, so this shows nothing: %v, %v", info, err)
				}
			}
			inspects()
			age(lock)
			peeks("the lock file is old")
			inspects()

			unlock, err := s.memory.lockAcquire(s.memory.fullHold(time.Time{}))
			if err != nil {
				t.Fatal(err)
			}
			defer unlock()
			age(lock)
			peeks("a hook holds the lock")
			if c.waits {
				if _, err := s.InspectEvidence("claude", "s", time.Time{}, true, false); !errors.Is(err, ErrSessionsLocked) {
					t.Errorf("inspecting didn't wait for the lock, so this shows nothing: %v", err)
				}
			}
		})
	}
}

// A file that can't be opened counts as damaged. But if the deadline passes meanwhile, nobody knows whether the
// file or the delay was to blame, so the look at the files can only be repeated. After the deadline there is no
// look at all.
func TestPeekingAtAnExactRecordForTooLongIsNoDamage(t *testing.T) {
	stat := exactRecordStat
	t.Cleanup(func() { exactRecordStat = stat })
	deadline := time.Now()
	for name, c := range map[string]struct {
		left time.Duration // until the deadline, and the look at the record takes a second
		want sessionproof.FileState
		err  error
	}{
		"in time":             {2 * time.Second, sessionproof.FileDamaged, nil},
		"too late":            {time.Second, sessionproof.FileDamaged, os.ErrDeadlineExceeded},
		"late from the start": {0, "", os.ErrDeadlineExceeded},
	} {
		t.Run(name, func(t *testing.T) {
			now := deadline.Add(-c.left)
			exactRecordStat = func(string) (os.FileInfo, exactRecordID, error) {
				now = now.Add(time.Second)
				return nil, exactRecordID{}, os.ErrPermission
			}
			s := NewTestSessions(filepath.Join(t.TempDir(), "hub.token"), func() time.Time { return now }, never)
			if snap, err := s.PeekExact("claude", "s", deadline); snap.RecordState != c.want || !errors.Is(err, c.err) {
				t.Errorf("%+v, %v, want %q, %v", snap, err, c.want, c.err)
			}
		})
	}
}

// filesBelow has every file below dir with its content.
func filesBelow(t *testing.T, dir string) map[string]string {
	t.Helper()
	files := map[string]string{}
	err := filepath.WalkDir(dir, func(path string, entry fs.DirEntry, err error) error {
		if err != nil || entry.IsDir() {
			return err
		}
		raw, err := os.ReadFile(path)
		files[path] = string(raw)
		return err
	})
	if err != nil {
		t.Fatal(err)
	}
	return files
}

func assertRecallObservation(t *testing.T, token, want string) {
	t.Helper()
	notes, err := ReadRecentObservations(token, 10)
	if err != nil {
		t.Fatal(err)
	}
	if len(notes) != 1 || notes[0].Client != "claude" || notes[0].Event != "bind" || notes[0].Error != want {
		t.Fatalf("observations: %+v, want %q", notes, want)
	}
}

func TestAntigravityHookDeadlineRecordsAntigravityStage(t *testing.T) {
	dir := t.TempDir()
	token := filepath.Join(dir, "hub.token")
	if err := os.WriteFile(token, []byte("secret"), 0o600); err != nil {
		t.Fatal(err)
	}

	entered := make(chan struct{}, 1)
	release := make(chan struct{})
	origRename := renameAntigravityStateFile
	renameAntigravityStateFile = func(oldpath, newpath string) error {
		select {
		case entered <- struct{}{}:
		default:
		}
		<-release
		return os.Rename(oldpath, newpath)
	}
	t.Cleanup(func() {
		renameAntigravityStateFile = origRename
	})

	fire := make(chan time.Time, 1)
	logged := make(chan struct{})
	execDone := make(chan struct{})
	var findOnce sync.Once
	r := Runner{
		ClientName: "antigravity",
		EventName:  "PreInvocation",
		Stdin:      strings.NewReader(`{"conversationId":"conv-stage","workspacePaths":["` + filepath.ToSlash(dir) + `"]}`),
		Getenv: func(k string) string {
			if k == "IRIS_TOKEN_FILE" {
				return token
			}
			return ""
		},
		PinnedConfigDir: func() (string, error) { return dir, nil },
		Ancestor:        func() (proc.Ancestor, error) { return proc.Ancestor{PID: 4242, StartMS: 99, Name: "agy"}, nil },
		Find: func(string) (gitinfo.Repo, error) {
			findOnce.Do(func() { close(execDone) })
			return gitinfo.Repo{}, errors.New("stop after antigravity")
		},
		after:    func(time.Duration) <-chan time.Time { return fire },
		logAfter: func(time.Duration) <-chan time.Time { return make(chan time.Time) },
		logged:   func() { close(logged) },
	}
	done := make(chan Output, 1)
	go func() { done <- r.Run() }()
	select {
	case <-entered:
	case out := <-done:
		close(release)
		t.Fatalf("hook finished before entering antigravity state sync: %+v", out)
	case <-time.After(5 * time.Second):
		close(release)
		t.Fatal("timed out waiting for antigravity state sync")
	}
	fire <- time.Now()
	out := <-done
	close(release)
	<-logged
	select {
	case <-execDone:
	case <-time.After(5 * time.Second):
		t.Fatal("timed out waiting for execute goroutine to leave antigravity stage")
	}

	if out.Exit != 0 {
		t.Fatalf("deadline did not fail open: %+v", out)
	}
	failures, err := ReadRecentFailures(token, 5)
	if err != nil {
		t.Fatal(err)
	}
	if len(failures) != 1 || failures[0].Stage != "antigravity" || failures[0].Error != "hook deadline exceeded" {
		t.Fatalf("expected antigravity deadline stage, got %+v", failures)
	}
	if got := FailureStage(failures[0].Stage); got != "antigravity" {
		t.Fatalf("FailureStage(%q) = %q, want antigravity", failures[0].Stage, got)
	}
}

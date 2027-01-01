package hook

import (
	"errors"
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

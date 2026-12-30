package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

func agyJSON(t *testing.T, v map[string]any) *bytes.Reader {
	t.Helper()
	raw, err := json.Marshal(v)
	if err != nil {
		t.Fatal(err)
	}
	return bytes.NewReader(raw)
}

func agyTestEnv(t *testing.T) (configDir, tokenPath string, getenv func(string) string) {
	t.Helper()
	configDir = t.TempDir()
	tokenPath = filepath.Join(configDir, "hub.token")
	if err := os.WriteFile(tokenPath, []byte("tok\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	origPinned := pinnedAntigravityConfigDir
	pinnedAntigravityConfigDir = func() (string, error) { return configDir, nil }
	t.Cleanup(func() { pinnedAntigravityConfigDir = origPinned })
	return configDir, tokenPath, func(k string) string {
		if k == "IRIS_TOKEN_FILE" {
			return tokenPath
		}
		return ""
	}
}

func enableAgyWake(t *testing.T, configDir string) {
	t.Helper()
	if err := os.WriteFile(AntigravityWakePath(configDir), []byte("on\n"), 0o600); err != nil {
		t.Fatal(err)
	}
}

func TestAntigravityWakeMarkerAndDecode(t *testing.T) {
	if AntigravityWakeEnabled("") {
		t.Fatal("empty configDir reported enabled")
	}
	dir := t.TempDir()
	if AntigravityWakeEnabled(dir) {
		t.Fatal("missing marker reported enabled")
	}
	if err := os.WriteFile(AntigravityWakePath(dir), []byte("off\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if AntigravityWakeEnabled(dir) {
		t.Fatal("off marker reported enabled")
	}
	if err := os.WriteFile(AntigravityWakePath(dir), []byte("  on \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !AntigravityWakeEnabled(dir) {
		t.Fatal("on marker reported disabled")
	}
	if err := os.WriteFile(AntigravityWakePath(dir), []byte("  default \n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if !AntigravityWakeEnabled(dir) {
		t.Fatal("default marker reported disabled")
	}
	if err := os.WriteFile(AntigravityWakePath(dir), []byte("custom\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if AntigravityWakeEnabled(dir) {
		t.Fatal("unrecognized marker reported enabled")
	}

	// Missing executionNum decodes as -1 so Stop never treats it as 0.
	ev, err := Decode(ClientAntigravity, "Stop", []byte(`{"conversationId":"conv-1","fullyIdle":true,"terminationReason":"NO_TOOL_CALL","continuationActive":true}`))
	if err != nil || ev.AgyStop == nil || ev.AgyStop.ExecutionNum != -1 || !ev.AgyStop.ContinuationActive || !ev.AgyStop.FullyIdle {
		t.Fatalf("Decode missing executionNum = %+v, %+v, %v", ev, ev.AgyStop, err)
	}
}

func TestAntigravityStateCanBeReplacedWhileReadOpen(t *testing.T) {
	dir := t.TempDir()
	target := filepath.Join(dir, "state.json")
	if err := writeAntigravityJSON(dir, target, antigravityProcState{CurrentSessionID: "old"}); err != nil {
		t.Fatal(err)
	}
	reader, err := openAntigravityStateFile(target)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = reader.Close() }()
	if err := writeAntigravityJSON(dir, target, antigravityProcState{CurrentSessionID: "new"}); err != nil {
		t.Fatalf("replace with a reader open: %v", err)
	}
	state, ok := readAntigravityProcFile(target)
	if !ok || state.CurrentSessionID != "new" {
		t.Fatalf("replacement was not visible to a new reader: %+v, %v", state, ok)
	}
	kept, err := io.ReadAll(reader)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(kept, []byte(`"current_session_id":"old"`)) {
		t.Fatalf("open reader lost the file it held: %s", kept)
	}
	if _, err := readAntigravityStateFile(filepath.Join(dir, "missing.json")); err == nil {
		t.Fatal("missing state file did not report an error")
	}
}

func TestAntigravitySessionStartRecordsAFailedStateReplace(t *testing.T) {
	configDir, tokenPath, getenv := agyTestEnv(t)
	const pid, startMS = 8801, int64(88001)
	helperDir := filepath.Join(configDir, antigravityHelperDirName)
	if err := os.MkdirAll(helperDir, 0o700); err != nil {
		t.Fatal(err)
	}
	target := antigravityProcFile(helperDir, pid, startMS)
	if err := writeAntigravityJSON(helperDir, target, antigravityProcState{CurrentSessionID: "old-session"}); err != nil {
		t.Fatal(err)
	}
	before, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}

	orig := renameAntigravityStateFile
	t.Cleanup(func() { renameAntigravityStateFile = orig })
	var calls int
	var tmp, renamedTo string
	renameAntigravityStateFile = func(oldpath, newpath string) error {
		calls++
		tmp, renamedTo = oldpath, newpath
		return os.ErrPermission
	}

	out := Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "new-session"}),
		Hub:        scriptHub{},
		Getenv:     getenv,
		Ancestor: func() (proc.Ancestor, error) {
			return proc.Ancestor{PID: pid, StartMS: startMS, Name: "agy"}, nil
		},
		Host:      func() string { return "testhost" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}.Run()

	if out.Exit != 0 || string(out.Stdout) != "{}\n" || len(out.Stderr) != 0 {
		t.Fatalf("allow output = exit %d stdout %q stderr %q", out.Exit, out.Stdout, out.Stderr)
	}
	if calls != 1 || renamedTo != target || !strings.HasPrefix(filepath.Base(tmp), ".tmp-") {
		t.Fatalf("final rename = %d calls, %s -> %s", calls, tmp, renamedTo)
	}
	entries, err := ReadRecentFailures(tokenPath, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("failure log = %+v, %v", entries, err)
	}
	got := entries[0]
	if got.Stage != "antigravity" || got.Client != "antigravity" || got.Event != "SessionStart" || got.Error != failureText(os.ErrPermission) || got.Observed() || got.Skipped() || got.Degraded() {
		t.Fatalf("recorded failure = %+v", got)
	}
	observed, err := ReadRecentObservations(tokenPath, 10)
	if err != nil || len(observed) != 0 {
		t.Fatalf("observations = %+v, %v", observed, err)
	}
	after, err := os.ReadFile(target)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(after, before) {
		t.Fatalf("state file changed from %q to %q", before, after)
	}
	if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("temp file %s remains: %v", tmp, err)
	}
	leftover, err := filepath.Glob(filepath.Join(helperDir, ".tmp-*"))
	if err != nil || len(leftover) != 0 {
		t.Fatalf("temp files = %v, %v", leftover, err)
	}
}

func TestAntigravityConversationWriteFailuresAreRecorded(t *testing.T) {
	for _, tc := range []struct {
		event   string
		payload map[string]any
	}{
		{event: "SessionStart", payload: map[string]any{"conversationId": "conv-write", "transcriptPath": "new.jsonl"}},
		{event: "PreInvocation", payload: map[string]any{"conversationId": "conv-write", "transcriptPath": "new.jsonl"}},
		{event: "PostInvocation", payload: map[string]any{"conversationId": "conv-write", "transcriptPath": "new.jsonl"}},
		{event: "Stop", payload: map[string]any{
			"conversationId": "conv-write", "transcriptPath": "new.jsonl", "fullyIdle": true,
			"terminationReason": "NO_TOOL_CALL", "executionNum": 1, "continuationActive": false,
		}},
	} {
		t.Run(tc.event, func(t *testing.T) {
			configDir, tokenPath, getenv := agyTestEnv(t)
			helperDir := filepath.Join(configDir, antigravityHelperDirName)
			if err := os.MkdirAll(helperDir, 0o700); err != nil {
				t.Fatal(err)
			}
			target := antigravityConvFile(helperDir, "conv-write")
			if err := writeAntigravityJSON(helperDir, target, AntigravityConvState{
				TranscriptPath: "old.jsonl", Idle: true, FileID: "old-file", IdleOffset: 42,
			}); err != nil {
				t.Fatal(err)
			}
			before, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}

			orig := renameAntigravityStateFile
			t.Cleanup(func() { renameAntigravityStateFile = orig })
			var calls int
			var tmp, renamedTo string
			renameAntigravityStateFile = func(oldpath, newpath string) error {
				calls++
				tmp, renamedTo = oldpath, newpath
				return os.ErrPermission
			}

			out := Runner{
				ClientName: "antigravity",
				EventName:  tc.event,
				Stdin:      agyJSON(t, tc.payload),
				Hub:        scriptHub{},
				Getenv:     getenv,
				Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, errors.New("no agy") },
				Host:       func() string { return "testhost" },
				after:      never,
				logAfter:   never,
				lockClock:  stands,
			}.Run()

			if out.Exit != 0 || string(out.Stdout) != "{}\n" || len(out.Stderr) != 0 {
				t.Fatalf("allow output = exit %d stdout %q stderr %q", out.Exit, out.Stdout, out.Stderr)
			}
			if calls != 1 || renamedTo != target || !strings.HasPrefix(filepath.Base(tmp), ".tmp-") {
				t.Fatalf("conversation rename = %d calls, %s -> %s", calls, tmp, renamedTo)
			}
			entries, err := ReadRecentFailures(tokenPath, 10)
			if err != nil || len(entries) != 1 {
				t.Fatalf("failure log = %+v, %v", entries, err)
			}
			got := entries[0]
			if got.Stage != "antigravity" || got.Client != "antigravity" || got.Event != tc.event || got.Error != failureText(os.ErrPermission) || got.Observed() || got.Skipped() || got.Degraded() {
				t.Fatalf("recorded failure = %+v", got)
			}
			observed, err := ReadRecentObservations(tokenPath, 10)
			if err != nil || len(observed) != 0 {
				t.Fatalf("observations = %+v, %v", observed, err)
			}
			after, err := os.ReadFile(target)
			if err != nil {
				t.Fatal(err)
			}
			if !bytes.Equal(after, before) {
				t.Fatalf("conversation file changed from %q to %q", before, after)
			}
			if _, err := os.Lstat(tmp); !errors.Is(err, os.ErrNotExist) {
				t.Fatalf("temp file %s remains: %v", tmp, err)
			}
			leftover, err := filepath.Glob(filepath.Join(helperDir, ".tmp-*"))
			if err != nil || len(leftover) != 0 {
				t.Fatalf("temp files = %v, %v", leftover, err)
			}
		})
	}
}

func TestAntigravitySessionStartRecordsOneFailureForBothStateWrites(t *testing.T) {
	configDir, tokenPath, getenv := agyTestEnv(t)
	const pid, startMS = 8802, int64(88002)
	helperDir := filepath.Join(configDir, antigravityHelperDirName)
	if err := os.MkdirAll(helperDir, 0o700); err != nil {
		t.Fatal(err)
	}
	procTarget := antigravityProcFile(helperDir, pid, startMS)
	convTarget := antigravityConvFile(helperDir, "new-session")
	if err := writeAntigravityJSON(helperDir, procTarget, antigravityProcState{CurrentSessionID: "old-session"}); err != nil {
		t.Fatal(err)
	}
	if err := writeAntigravityJSON(helperDir, convTarget, AntigravityConvState{TranscriptPath: "old.jsonl"}); err != nil {
		t.Fatal(err)
	}
	procBefore, err := os.ReadFile(procTarget)
	if err != nil {
		t.Fatal(err)
	}
	convBefore, err := os.ReadFile(convTarget)
	if err != nil {
		t.Fatal(err)
	}

	orig := renameAntigravityStateFile
	t.Cleanup(func() { renameAntigravityStateFile = orig })
	var renamed []string
	renameAntigravityStateFile = func(oldpath, newpath string) error {
		renamed = append(renamed, newpath)
		return os.ErrPermission
	}

	out := Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "new-session", "transcriptPath": "new.jsonl"}),
		Hub:        scriptHub{},
		Getenv:     getenv,
		Ancestor: func() (proc.Ancestor, error) {
			return proc.Ancestor{PID: pid, StartMS: startMS, Name: "agy"}, nil
		},
		Host:      func() string { return "testhost" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}.Run()

	if out.Exit != 0 || string(out.Stdout) != "{}\n" || len(out.Stderr) != 0 {
		t.Fatalf("allow output = exit %d stdout %q stderr %q", out.Exit, out.Stdout, out.Stderr)
	}
	if len(renamed) != 2 || renamed[0] != procTarget || renamed[1] != convTarget {
		t.Fatalf("renamed targets = %v", renamed)
	}
	entries, err := ReadRecentFailures(tokenPath, 10)
	if err != nil || len(entries) != 1 {
		t.Fatalf("failure log = %+v, %v", entries, err)
	}
	if got := entries[0]; got.Stage != "antigravity" || got.Event != "SessionStart" {
		t.Fatalf("recorded failure = %+v", got)
	}
	for target, before := range map[string][]byte{procTarget: procBefore, convTarget: convBefore} {
		after, err := os.ReadFile(target)
		if err != nil {
			t.Fatal(err)
		}
		if !bytes.Equal(after, before) {
			t.Fatalf("state file %s changed from %q to %q", target, before, after)
		}
	}
	leftover, err := filepath.Glob(filepath.Join(helperDir, ".tmp-*"))
	if err != nil || len(leftover) != 0 {
		t.Fatalf("temp files = %v, %v", leftover, err)
	}
}

func TestAntigravityQuotingAndCommandMatching(t *testing.T) {
	for _, bad := range []string{"", "/bin/iris\nbad", "/bin/iris\rbad", "/bin/iris\x00bad", "/bin/iris\x7fbad", `/bin/"iris"`} {
		if got, ok := quoteAntigravityIrisPath(bad, "linux"); ok || got != "" {
			t.Fatalf("unsafe path %q accepted: %q", bad, got)
		}
	}
	if got, ok := quoteAntigravityIrisPath("/usr/local/bin/iris", "linux"); !ok || got != "/usr/local/bin/iris" {
		t.Fatalf("plain unix = %q, %v", got, ok)
	}
	if got, ok := quoteAntigravityIrisPath(`C:\Iris\iris.exe`, "windows"); !ok || got != `C:\Iris\iris.exe` {
		t.Fatalf("plain windows = %q, %v", got, ok)
	}
	shQuoted, ok := quoteAntigravityIrisPath("/opt/o'hara tools/iris", "linux")
	if !ok || shQuoted != `'/opt/o'\''hara tools/iris'` {
		t.Fatalf("sh quote = %q, %v", shQuoted, ok)
	}
	cmdQuoted, ok := quoteAntigravityIrisPath(`C:\Program Files\Iris\iris.exe`, "windows")
	if !ok || cmdQuoted != `"C:\Program Files\Iris\iris.exe"` {
		t.Fatalf("cmd quote = %q, %v", cmdQuoted, ok)
	}

	if !isAntigravityWakeCommand(shQuoted+" watch --client antigravity --wake", "/opt/o'hara tools/iris") {
		t.Fatalf("failed to match sh-quoted command: %s", shQuoted)
	}
	if !isAntigravityWakeCommand(cmdQuoted+" \t watch   --client antigravity --wake ", `C:\Program Files\Iris\iris.exe`) {
		t.Fatalf("failed to match cmd-quoted command: %s", cmdQuoted)
	}
	if !isAntigravityWakeCommand("iris watch --client antigravity --wake", "/custom/bin/iris-dev") {
		t.Fatal("failed to match bare iris binary")
	}
	if !isAntigravityWakeCommand("/custom/bin/iris-dev watch --client antigravity --wake", "/custom/bin/iris-dev") {
		t.Fatal("failed to match exact custom irisPath")
	}
	for _, badCmd := range []string{
		"",
		"iris watch --client antigravity",
		"iris watch --client antigravity --wake --extra",
		"iris watch --client grok --wake",
		"echo watch --client antigravity --wake",
		"'unclosed watch --client antigravity --wake",
		`"unclosed watch --client antigravity --wake`,
		"iris watch --client antigravity --wake && echo pwn",
		"iris watch --client antigravity --wake\necho pwn",
		"$IRIS watch --client antigravity --wake",
	} {
		if isAntigravityWakeCommand(badCmd, "/usr/local/bin/iris") {
			t.Fatalf("accepted bad wake command %q", badCmd)
		}
	}
}

func TestAntigravityStopGatesAndFailOpen(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	asInteractive(t)
	anc := func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: 4001, StartMS: 9001, Name: "agy"}, nil
	}
	transcript := filepath.Join(t.TempDir(), "transcript_full.jsonl")
	if err := os.WriteFile(transcript, []byte("{\"step_index\":0}\n"), 0o600); err != nil {
		t.Fatal(err)
	}

	baseStop := func(extra map[string]any) *bytes.Reader {
		m := map[string]any{
			"conversationId":     "conv-gates",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       0,
			"continuationActive": false,
			"transcriptPath":     transcript,
		}
		for k, v := range extra {
			m[k] = v
		}
		return agyJSON(t, m)
	}

	// 1. Marker off -> allow {}, records idle=true with file_id and idle_offset.
	r := Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(nil),
		Getenv:     getenv,
		Ancestor:   anc,
		IrisPath:   func() string { return "/usr/local/bin/iris" },
	}
	if out := r.Run(); string(out.Stdout) != "{}\n" || out.Exit != 0 {
		t.Fatalf("marker off = %+v", out)
	}
	cs, ok := ReadAntigravityConvState(configDir, "conv-gates")
	if !ok || !cs.Idle || cs.FileID == "" || cs.IdleOffset != 17 {
		t.Fatalf("conv state = %+v, %v", cs, ok)
	}

	// Enable wake marker for remaining gate tests.
	enableAgyWake(t, configDir)

	// 2. Canary session is ignored completely.
	out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(map[string]any{"conversationId": CanarySession}),
		Getenv:     getenv,
		Ancestor:   anc,
	}).Run()
	if string(out.Stdout) != "{}\n" {
		t.Fatalf("canary = %q", out.Stdout)
	}

	// 3. Nil Getenv and broken TokenPath fail open.
	if out := (Runner{after: never, logAfter: never, lockClock: stands, ClientName: "antigravity", EventName: "Stop", Stdin: baseStop(nil), Ancestor: anc}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("nil getenv = %q", out.Stdout)
	}
	origHome, origXDG, origAppData := os.Getenv("HOME"), os.Getenv("XDG_CONFIG_HOME"), os.Getenv("APPDATA")
	t.Setenv("HOME", "")
	t.Setenv("XDG_CONFIG_HOME", "")
	t.Setenv("APPDATA", "")
	if out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(nil),
		Getenv:     func(string) string { return "" },
		Ancestor:   anc,
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("missing token path = %q", out.Stdout)
	}
	t.Setenv("HOME", origHome)
	t.Setenv("XDG_CONFIG_HOME", origXDG)
	t.Setenv("APPDATA", origAppData)

	// 4. Non-agy ancestor, fullyIdle=false, wrong terminationReason, executionNum>0, continuationActive=true, unsafe IrisPath.
	if out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(nil),
		Getenv:     getenv,
		Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, proc.ErrNotFound },
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("no ancestor = %q", out.Stdout)
	}
	if out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(map[string]any{"fullyIdle": false}),
		Getenv:     getenv,
		Ancestor:   anc,
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("not fullyIdle = %q", out.Stdout)
	}
	if cs, _ := ReadAntigravityConvState(configDir, "conv-gates"); cs.Idle {
		t.Fatal("fullyIdle=false left Idle=true")
	}
	if out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(map[string]any{"terminationReason": "USER_CANCELLED"}),
		Getenv:     getenv,
		Ancestor:   anc,
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("cancelled = %q", out.Stdout)
	}
	if out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(map[string]any{"executionNum": 1}),
		Getenv:     getenv,
		Ancestor:   anc,
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("executionNum=1 = %q", out.Stdout)
	}
	if out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(map[string]any{"continuationActive": true}),
		Getenv:     getenv,
		Ancestor:   anc,
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("continuationActive=true = %q", out.Stdout)
	}
	if out := (Runner{
		after:      never,
		logAfter:   never,
		lockClock:  stands,
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      baseStop(nil),
		Getenv:     getenv,
		Ancestor:   anc,
		IrisPath:   func() string { return "/bad/\"iris\"" },
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("unsafe IrisPath = %q", out.Stdout)
	}

	// Default IrisPath via irisExecutablePath error vs success.
	origExe := irisExecutablePath
	t.Cleanup(func() { irisExecutablePath = origExe })
	irisExecutablePath = func() (string, error) { return "", errors.New("no exe") }
	if out := (Runner{after: never, logAfter: never, lockClock: stands, ClientName: "antigravity", EventName: "Stop", Stdin: baseStop(nil), Getenv: getenv, Ancestor: anc}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("exe err = %q", out.Stdout)
	}
	irisExecutablePath = origExe

	// Directory protection failure, lock contention, and write failure all fail open without looping.
	origProtect := protectPath
	t.Cleanup(func() { protectPath = origProtect })
	protectPath = func(string) error { return errors.New("acl err") }
	if out := (Runner{after: never, logAfter: never, lockClock: stands, ClientName: "antigravity", EventName: "Stop", Stdin: baseStop(nil), Getenv: getenv, Ancestor: anc}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("protect err = %q", out.Stdout)
	}
	protectPath = origProtect

	hm := antigravityHelpersMemory(configDir)
	unlock, err := hm.lock(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	out = (Runner{after: never, logAfter: never, lockClock: stands, ClientName: "antigravity", EventName: "Stop", Stdin: baseStop(nil), Getenv: getenv, Ancestor: anc}).Run()
	unlock()
	if string(out.Stdout) != "{}\n" {
		t.Fatalf("locked = %q", out.Stdout)
	}

	origCreate := createAntigravityTemp
	t.Cleanup(func() { createAntigravityTemp = origCreate })
	createAntigravityTemp = func(string, string) (*os.File, error) { return nil, errors.New("disk full") }
	out = (Runner{after: never, logAfter: never, lockClock: stands, ClientName: "antigravity", EventName: "Stop", Stdin: baseStop(nil), Getenv: getenv, Ancestor: anc}).Run()
	createAntigravityTemp = origCreate
	if string(out.Stdout) != "{}\n" {
		t.Fatalf("write fail = %q", out.Stdout)
	}

	// Stop refuses to ask when the hook's configuration directory differs from the pinned OS-account
	// directory (both via default hubclient.PinnedConfigDir and via explicit PinnedConfigDir), or when
	// PinnedConfigDir fails, while accepting case-insensitive equality on Windows.
	origPinned := pinnedAntigravityConfigDir
	t.Cleanup(func() { pinnedAntigravityConfigDir = origPinned })
	pinnedAntigravityConfigDir = hubclient.PinnedConfigDir
	if out := (Runner{after: never, logAfter: never, lockClock: stands, ClientName: "antigravity", EventName: "Stop", Stdin: baseStop(nil), Getenv: getenv, Ancestor: anc}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("mismatched default pinned dir = %q", out.Stdout)
	}
	pinnedAntigravityConfigDir = origPinned

	if out := (Runner{
		after:           never,
		logAfter:        never,
		lockClock:       stands,
		ClientName:      "antigravity",
		EventName:       "Stop",
		Stdin:           baseStop(nil),
		Getenv:          getenv,
		Ancestor:        anc,
		PinnedConfigDir: func() (string, error) { return "", errors.New("pinned lookup failed") },
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("pinned dir error = %q", out.Stdout)
	}
	if out := (Runner{
		after:           never,
		logAfter:        never,
		lockClock:       stands,
		ClientName:      "antigravity",
		EventName:       "Stop",
		Stdin:           baseStop(nil),
		Getenv:          getenv,
		Ancestor:        anc,
		PinnedConfigDir: func() (string, error) { return t.TempDir(), nil },
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("mismatched explicit pinned dir = %q", out.Stdout)
	}
	winOut := (Runner{
		after:           never,
		logAfter:        never,
		lockClock:       stands,
		ClientName:      "antigravity",
		EventName:       "Stop",
		Stdin:           baseStop(nil),
		Getenv:          getenv,
		Ancestor:        anc,
		GOOS:            "windows",
		IrisPath:        func() string { return `C:\Iris\iris.exe` },
		PinnedConfigDir: func() (string, error) { return strings.ToUpper(configDir), nil },
	}).Run()
	if !strings.Contains(string(winOut.Stdout), `"decision":"continue"`) {
		t.Fatalf("windows case-insensitive pinned dir did not ask: %q", winOut.Stdout)
	}
}

func TestAntigravityStopArmsAfterSlowSuccessfulSync(t *testing.T) {
	configDir, tokenPath, getenv := agyTestEnv(t)
	enableAgyWake(t, configDir)
	asInteractive(t)
	const pid, startMS, session = 5500, int64(77000), "conv-slow-sync"
	origRename := renameAntigravityStateFile
	t.Cleanup(func() { renameAntigravityStateFile = origRename })
	var slowed bool
	renameAntigravityStateFile = func(oldpath, newpath string) error {
		if !slowed {
			slowed = true
			time.Sleep(antigravityHelperLockBudget + 50*time.Millisecond)
		}
		return os.Rename(oldpath, newpath)
	}

	out := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":    session,
			"fullyIdle":         true,
			"terminationReason": "NO_TOOL_CALL",
			"executionNum":      0,
		}),
		Getenv: getenv,
		Ancestor: func() (proc.Ancestor, error) {
			return proc.Ancestor{PID: pid, StartMS: startMS, Name: "agy"}, nil
		},
		IrisPath: func() string { return "/usr/local/bin/iris" },
		// The slow rename alone takes most of the hook's deadline. This test is about the lock
		// budget, so neither deadline runs.
		after: never, logAfter: never, lockClock: stands,
	}).Run()
	if out.Exit != 0 || len(out.Stderr) != 0 || !strings.Contains(string(out.Stdout), `"decision":"continue"`) ||
		!strings.Contains(string(out.Stdout), `watch --client antigravity --wake`) {
		t.Fatalf("Stop did not arm after a slow sync: exit=%d stdout=%q stderr=%q", out.Exit, out.Stdout, out.Stderr)
	}
	state, ok := readAntigravityProcFile(antigravityProcFile(filepath.Join(configDir, antigravityHelperDirName), pid, startMS))
	if !ok || state.CurrentSessionID != session || state.Helper == nil || state.Helper.Status != "arm_requested" || state.Helper.SessionID != session {
		t.Fatalf("Stop did not persist the arm request: %+v, read=%v", state, ok)
	}
	if failures, err := ReadRecentFailures(tokenPath, 10); err != nil || len(failures) != 0 {
		t.Fatalf("slow successful sync recorded hook failures: %+v, %v", failures, err)
	}
}

func TestAntigravityArmingLifecycleSupersededSessionsAndRearm(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	enableAgyWake(t, configDir)
	asInteractive(t)

	const agyPID, agyStart = 5500, int64(77000)
	anc := func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: agyPID, StartMS: agyStart, Name: "agy"}, nil
	}

	liveProcs := map[int]int64{agyPID: agyStart}
	var terminated []int
	origLookup := lookupAntigravityProc
	origTerm := terminateAntigravityProc
	t.Cleanup(func() {
		lookupAntigravityProc = origLookup
		terminateAntigravityProc = origTerm
	})
	lookupAntigravityProc = func(pid int) (proc.Snapshot, bool) {
		start, ok := liveProcs[pid]
		if !ok {
			return proc.Snapshot{}, false
		}
		return proc.Snapshot{PID: pid, StartMS: start, Name: "iris"}, true
	}
	terminateAntigravityProc = func(pid int, startMS int64) error {
		if s, ok := liveProcs[pid]; !ok || s != startMS {
			return proc.ErrNotFound
		}
		delete(liveProcs, pid)
		terminated = append(terminated, pid)
		return nil
	}

	// SessionStart activates conv-1 and records transcript_path.
	(Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-1", "transcriptPath": "/tmp/t1.jsonl"}),
		Getenv:     getenv,
		Ancestor:   anc,
		after:      never,
		logAfter:   never,
		lockClock:  stands,
	}).Run()
	if cur, live := ReadAntigravitySession(configDir, agyPID, agyStart, nil); cur != "conv-1" || live {
		t.Fatalf("after SessionStart: cur=%q live=%v", cur, live)
	}

	// Stop on executionNum=0 asks once with Windows cmd quoting and keeps idle=false.
	stopOut := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":     "conv-1",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       0,
			"continuationActive": false,
		}),
		Getenv:    getenv,
		Ancestor:  anc,
		GOOS:      "windows",
		IrisPath:  func() string { return `C:\Program Files\Iris\iris.exe` },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if !strings.Contains(string(stopOut.Stdout), `"decision":"continue"`) ||
		!strings.Contains(string(stopOut.Stdout), `\"C:\\Program Files\\Iris\\iris.exe\" watch --client antigravity --wake`) ||
		!strings.Contains(string(stopOut.Stdout), "then reply with one short closing sentence.") ||
		strings.Contains(string(stopOut.Stdout), "without adding extra text") {
		t.Fatalf("Stop continue = %s", stopOut.Stdout)
	}
	if cs, _ := ReadAntigravityConvState(configDir, "conv-1"); cs.Idle {
		t.Fatal("continue Stop must leave Idle=false")
	}

	// Model ignores request without calling run_command -> next Stop latches failed and allows {}.
	stopOut2 := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":     "conv-1",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       1,
			"continuationActive": false,
		}),
		Getenv:    getenv,
		Ancestor:  anc,
		IrisPath:  func() string { return "/usr/local/bin/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if string(stopOut2.Stdout) != "{}\n" {
		t.Fatalf("ignored ask Stop = %s", stopOut2.Stdout)
	}
	// Turn 2 Stop sees failed latch and never asks again.
	stopOut3 := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":     "conv-1",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       0,
			"continuationActive": false,
		}),
		Getenv:    getenv,
		Ancestor:  anc,
		IrisPath:  func() string { return "/usr/local/bin/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if string(stopOut3.Stdout) != "{}\n" {
		t.Fatalf("failed latch Stop = %s", stopOut3.Stdout)
	}

	// Manual re-arm via PublishAntigravityHelper replaces failed with live helper.
	liveProcs[6101] = 88001
	owner1 := AntigravityHelperOwner{
		AgyPID: agyPID, AgyStartMS: agyStart,
		HelperPID: 6101, HelperStartMS: 88001,
		SessionID: "conv-1", AttemptID: "att-1",
	}
	already, err := PublishAntigravityHelper(configDir, owner1, nil)
	if err != nil || already {
		t.Fatalf("PublishAntigravityHelper = %v, %v", already, err)
	}
	// Duplicate publish preserves live helper without overwriting.
	already, err = PublishAntigravityHelper(configDir, AntigravityHelperOwner{
		AgyPID: agyPID, AgyStartMS: agyStart,
		HelperPID: 6102, HelperStartMS: 88002,
		SessionID: "conv-1", AttemptID: "att-2",
	}, nil)
	if err != nil || !already || !VerifyAntigravityHelper(configDir, owner1, nil) {
		t.Fatalf("duplicate publish clobbered owner1: already=%v err=%v", already, err)
	}

	// Duplicate failing command in PostToolUse and FailAntigravityHelper preserve live owner1!
	(Runner{
		ClientName: "antigravity",
		EventName:  "PostToolUse",
		Stdin: agyJSON(t, map[string]any{
			"conversationId": "conv-1",
			"error":          "permission denied",
			"toolCall": map[string]any{
				"name": "run_command",
				"args": map[string]any{"CommandLine": "/usr/local/bin/iris watch --client antigravity --wake"},
			},
		}),
		Getenv:    getenv,
		Ancestor:  anc,
		IrisPath:  func() string { return "/usr/local/bin/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if err := FailAntigravityHelper(configDir, agyPID, agyStart, "conv-1", nil); err != nil {
		t.Fatal(err)
	}
	if !VerifyAntigravityHelper(configDir, owner1, nil) {
		t.Fatal("live helper was clobbered by duplicate failure")
	}

	// Stop when live helper exists allows {} without asking.
	stopLive := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":     "conv-1",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       0,
			"continuationActive": false,
		}),
		Getenv:    getenv,
		Ancestor:  anc,
		IrisPath:  func() string { return "/usr/local/bin/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if string(stopLive.Stdout) != "{}\n" {
		t.Fatalf("Stop with live helper = %s", stopLive.Stdout)
	}

	// PreInvocation clears Idle; PostInvocation updates transcript_path.
	(Runner{
		ClientName: "antigravity",
		EventName:  "PreInvocation",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-1", "transcriptPath": "/tmp/t1b.jsonl"}),
		Getenv:     getenv,
		Ancestor:   anc,
		after:      never,
		logAfter:   never,
		lockClock:  stands,
	}).Run()
	if cs, _ := ReadAntigravityConvState(configDir, "conv-1"); cs.Idle || cs.TranscriptPath != "/tmp/t1b.jsonl" {
		t.Fatalf("after PreInvocation = %+v", cs)
	}
	(Runner{
		ClientName: "antigravity",
		EventName:  "PostInvocation",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-1", "transcriptPath": "/tmp/t1c.jsonl"}),
		Getenv:     getenv,
		Ancestor:   anc,
		after:      never,
		logAfter:   never,
		lockClock:  stands,
	}).Run()
	if cs, _ := ReadAntigravityConvState(configDir, "conv-1"); cs.TranscriptPath != "/tmp/t1c.jsonl" {
		t.Fatalf("after PostInvocation = %+v", cs)
	}

	// /clear starts conv-2 via SessionStart: conv-1 enters superseded_session_ids, owner1 fails Verify!
	(Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-2"}),
		Getenv:     getenv,
		Ancestor:   anc,
		after:      never,
		logAfter:   never,
		lockClock:  stands,
	}).Run()
	if VerifyAntigravityHelper(configDir, owner1, nil) {
		t.Fatal("superseded helper still verified after /clear")
	}
	// FailAntigravityHelper on superseded conv-1 is ignored.
	if err := FailAntigravityHelper(configDir, agyPID, agyStart, "conv-1", nil); err != nil {
		t.Fatal(err)
	}

	// Stale trailing Stop from retired conv-1 is ignored completely!
	staleOut := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":     "conv-1",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       0,
			"continuationActive": false,
		}),
		Getenv:    getenv,
		Ancestor:  anc,
		IrisPath:  func() string { return "/usr/local/bin/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if string(staleOut.Stdout) != "{}\n" {
		t.Fatalf("stale conv-1 Stop = %s", staleOut.Stdout)
	}
	if cur, _ := ReadAntigravitySession(configDir, agyPID, agyStart, nil); cur != "conv-2" {
		t.Fatalf("stale conv-1 overwrote current_session_id = %q", cur)
	}

	// conv-2 Stop terminates superseded live helper 6101 and asks once for conv-2!
	conv2Stop := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":     "conv-2",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       0,
			"continuationActive": false,
		}),
		Getenv:    getenv,
		GOOS:      "linux",
		Ancestor:  anc,
		IrisPath:  func() string { return "/opt/my iris/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if !strings.Contains(string(conv2Stop.Stdout), `'/opt/my iris/iris' watch --client antigravity --wake`) || len(terminated) != 1 || terminated[0] != 6101 {
		t.Fatalf("conv-2 Stop = %s, terminated=%v", conv2Stop.Stdout, terminated)
	}

	// Auto-denial in PostToolUse with empty "error": "" and no live helper latches failed!
	(Runner{
		ClientName: "antigravity",
		EventName:  "PostToolUse",
		Stdin: agyJSON(t, map[string]any{
			"conversationId": "conv-2",
			"error":          "",
			"toolCall": map[string]any{
				"name": "run_command",
				"args": map[string]any{"CommandLine": "'/opt/my iris/iris' watch --client antigravity --wake"},
			},
		}),
		Getenv:    getenv,
		GOOS:      "linux",
		Ancestor:  anc,
		IrisPath:  func() string { return "/opt/my iris/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	// Next Stop for conv-2 sees failed and allows {}.
	if out := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin: agyJSON(t, map[string]any{
			"conversationId":     "conv-2",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       0,
			"continuationActive": false,
		}),
		Getenv:    getenv,
		GOOS:      "linux",
		Ancestor:  anc,
		IrisPath:  func() string { return "/opt/my iris/iris" },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run(); string(out.Stdout) != "{}\n" {
		t.Fatalf("after PostToolUse denial Stop = %s", out.Stdout)
	}

	// Resuming conv-1 via SessionStart removes conv-1 from superseded_session_ids, and unseen conv-3
	// on PreInvocation advances current_session_id when SessionStart was skipped.
	(Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-1"}),
		Getenv:     getenv,
		Ancestor:   anc,
		after:      never,
		logAfter:   never,
		lockClock:  stands,
	}).Run()
	if cur, _ := ReadAntigravitySession(configDir, agyPID, agyStart, nil); cur != "conv-1" {
		t.Fatalf("resumed conv-1 = %q", cur)
	}
	(Runner{
		ClientName: "antigravity",
		EventName:  "PreInvocation",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-3"}),
		Getenv:     getenv,
		Ancestor:   anc,
		after:      never,
		logAfter:   never,
		lockClock:  stands,
	}).Run()
	if cur, _ := ReadAntigravitySession(configDir, agyPID, agyStart, nil); cur != "conv-3" {
		t.Fatalf("unseen conv-3 = %q", cur)
	}
}

func TestAntigravityHelperStoreEdgesCleanupAndTeardown(t *testing.T) {
	// Ring helpers.
	var ring []string
	ring = pushSupersededSession(ring, "")
	for i := range 20 {
		ring = pushSupersededSession(ring, "s-"+string(rune('a'+i)))
	}
	ring = pushSupersededSession(ring, "s-t")
	if len(ring) != maxSupersededSessions {
		t.Fatalf("ring len = %d", len(ring))
	}
	if removeSession(nil, "x") != nil || removeSession([]string{"only"}, "only") != nil {
		t.Fatal("removeSession empty cases")
	}
	if got := removeSession([]string{"a", "b"}, "a"); len(got) != 1 || got[0] != "b" {
		t.Fatalf("removeSession = %v", got)
	}

	// Guard checks on invalid args / missing dirs / corrupt files.
	if cur, live := ReadAntigravitySession("", 1, 1, nil); cur != "" || live {
		t.Fatal("ReadAntigravitySession empty dir")
	}
	if _, ok := ReadAntigravityConvState("", "conv-1"); ok {
		t.Fatal("ReadAntigravityConvState empty dir")
	}
	if _, err := PublishAntigravityHelper("", AntigravityHelperOwner{}, nil); err == nil {
		t.Fatal("PublishAntigravityHelper invalid owner")
	}
	if err := FailAntigravityHelper("", 0, 0, "", nil); err == nil {
		t.Fatal("FailAntigravityHelper invalid args")
	}
	if VerifyAntigravityHelper("", AntigravityHelperOwner{}, nil) {
		t.Fatal("VerifyAntigravityHelper disabled")
	}
	if err := CleanupAntigravityHelper("", AntigravityHelperOwner{}); err != nil {
		t.Fatal(err)
	}
	if err := StopAntigravityWakeHelpers(""); err != nil {
		t.Fatal(err)
	}

	configDir := t.TempDir()
	enableAgyWake(t, configDir)
	if err := StopAntigravityWakeHelpers(configDir); err != nil {
		t.Fatal("missing helper dir should be nil:", err)
	}
	if err := CleanupAntigravityHelper(configDir, AntigravityHelperOwner{AgyPID: 1, AgyStartMS: 1}); err != nil {
		t.Fatal("missing dir cleanup:", err)
	}
	if cur, live := ReadAntigravitySession(configDir, 99, 99, func(int) (proc.Snapshot, bool) { return proc.Snapshot{}, false }); cur != "" || live {
		t.Fatal("missing proc file")
	}

	hm := antigravityHelpersMemory(configDir)
	if err := hm.directory(); err != nil {
		t.Fatal(err)
	}
	// Corrupt proc and conv files degrade cleanly.
	if err := os.WriteFile(antigravityProcFile(hm.dir, 10, 20), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(antigravityConvFile(hm.dir, "bad-conv"), []byte("{bad"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, ok := ReadAntigravityConvState(configDir, "bad-conv"); ok {
		t.Fatal("corrupt conv file accepted")
	}
	if st := readAntigravityProcState(hm.dir, 10, 20); st.CurrentSessionID != "" {
		t.Fatal("corrupt proc file accepted")
	}
	if VerifyAntigravityHelper(configDir, AntigravityHelperOwner{AgyPID: 10, AgyStartMS: 20}, func(int) (proc.Snapshot, bool) {
		return proc.Snapshot{}, false
	}) {
		t.Fatal("dead agy verified")
	}

	// Publish fails when session is not active on this process, and terminates superseded live helper when it is.
	live := map[int]int64{10: 20, 700: 7000, 701: 7001}
	lookup := func(pid int) (proc.Snapshot, bool) {
		s, ok := live[pid]
		return proc.Snapshot{PID: pid, StartMS: s}, ok
	}
	origTerm := terminateAntigravityProc
	t.Cleanup(func() { terminateAntigravityProc = origTerm })
	var killed []int
	terminateAntigravityProc = func(pid int, start int64) error {
		killed = append(killed, pid)
		delete(live, pid)
		return nil
	}

	if _, err := PublishAntigravityHelper(configDir, AntigravityHelperOwner{
		AgyPID: 10, AgyStartMS: 20, HelperPID: 701, HelperStartMS: 7001, SessionID: "s-active", AttemptID: "a1",
	}, lookup); err == nil {
		t.Fatal("expected inactive session error")
	}

	if err := writeAntigravityJSON(hm.dir, antigravityProcFile(hm.dir, 10, 20), antigravityProcState{
		CurrentSessionID: "s-active",
		Helper:           &antigravityHelperRecord{Status: "live", PID: 700, StartMS: 7000, SessionID: "s-old", AttemptID: "a0"},
	}); err != nil {
		t.Fatal(err)
	}
	owner := AntigravityHelperOwner{AgyPID: 10, AgyStartMS: 20, HelperPID: 701, HelperStartMS: 7001, SessionID: "s-active", AttemptID: "a1"}
	if already, err := PublishAntigravityHelper(configDir, owner, lookup); err != nil || already || len(killed) != 1 || killed[0] != 700 {
		t.Fatalf("Publish superseding old helper = %v, %v, killed=%v", already, err, killed)
	}

	// FailAntigravityHelper for an unseen, non-current session must never overwrite s-active's live helper.
	if err := FailAntigravityHelper(configDir, 10, 20, "s-unseen-noncurrent", lookup); err != nil || !VerifyAntigravityHelper(configDir, owner, lookup) {
		t.Fatalf("unseen session failure latch overwrote active live owner: %v", err)
	}

	// Cleanup ignores mismatched attempt_id, then removes matching owner; Re-publish and test StopAntigravityWakeHelpers.
	if err := CleanupAntigravityHelper(configDir, AntigravityHelperOwner{
		AgyPID: 10, AgyStartMS: 20, HelperPID: 701, HelperStartMS: 7001, SessionID: "s-active", AttemptID: "wrong",
	}); err != nil || !VerifyAntigravityHelper(configDir, owner, lookup) {
		t.Fatal("mismatched cleanup removed live owner")
	}
	if err := CleanupAntigravityHelper(configDir, owner); err != nil || VerifyAntigravityHelper(configDir, owner, lookup) {
		t.Fatal("matching cleanup kept owner")
	}
	// FailAntigravityHelper latches failed when no live helper owns s-active.
	if err := FailAntigravityHelper(configDir, 10, 20, "s-active", lookup); err != nil {
		t.Fatal(err)
	}
	if st := readAntigravityProcState(hm.dir, 10, 20); st.Helper == nil || st.Helper.Status != "failed" {
		t.Fatalf("expected failed latch, got %+v", st.Helper)
	}

	// Re-publish and add subdirs / unreadable entries to cover StopAntigravityWakeHelpers branches.
	if _, err := PublishAntigravityHelper(configDir, owner, lookup); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(filepath.Join(hm.dir, "subdir.json"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(hm.dir, "dead-proc.json"), []byte(`{"current_session_id":"s"}`), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StopAntigravityWakeHelpers(configDir); err != nil {
		t.Fatalf("StopAntigravityWakeHelpers = %v", err)
	}
	if VerifyAntigravityHelper(configDir, owner, lookup) {
		t.Fatal("helper still verified after StopAntigravityWakeHelpers")
	}
	// Second call when no live helpers remain exits early cleanly.
	if err := StopAntigravityWakeHelpers(configDir); err != nil {
		t.Fatal(err)
	}

	// StopAntigravityWakeHelpers error branches: ReadDir error (file at dir path), terminate error, lock error, write error.
	badConfig := t.TempDir()
	if err := os.WriteFile(filepath.Join(badConfig, antigravityHelperDirName), []byte("not-a-dir"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := StopAntigravityWakeHelpers(badConfig); err == nil {
		t.Fatal("expected ReadDir error")
	}

	// Publish again to test terminate error + lock error + vanished/changed file during StopAntigravityWakeHelpers.
	live[701] = 7001
	if _, err := PublishAntigravityHelper(configDir, owner, lookup); err != nil {
		t.Fatal(err)
	}
	ghostPath := antigravityProcFile(hm.dir, 11, 21)
	if err := writeAntigravityJSON(hm.dir, ghostPath, antigravityProcState{
		CurrentSessionID: "s2",
		Helper:           &antigravityHelperRecord{Status: "live", PID: 702, StartMS: 7002, SessionID: "s2", AttemptID: "a2"},
	}); err != nil {
		t.Fatal(err)
	}
	terminateAntigravityProc = func(pid int, _ int64) error {
		if pid == 702 {
			_ = os.Remove(ghostPath)
			return proc.ErrNotFound
		}
		return errors.New("kill denied")
	}
	unlock, err := hm.lock(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	if err := StopAntigravityWakeHelpers(configDir); err == nil || !strings.Contains(err.Error(), "kill denied") {
		unlock()
		t.Fatalf("expected kill denied, got %v", err)
	}
	// With terminate succeeding while locked, lock error itself is returned.
	terminateAntigravityProc = func(int, int64) error { return proc.ErrNotFound }
	if err := StopAntigravityWakeHelpers(configDir); !errors.Is(err, ErrSessionsLocked) {
		unlock()
		t.Fatalf("expected lock error, got %v", err)
	}
	// Cleanup and Publish/Fail lock errors while locked.
	if err := CleanupAntigravityHelper(configDir, owner); !errors.Is(err, ErrSessionsLocked) {
		unlock()
		t.Fatalf("Cleanup lock err = %v", err)
	}
	if _, err := PublishAntigravityHelper(configDir, owner, lookup); !errors.Is(err, ErrSessionsLocked) {
		unlock()
		t.Fatalf("Publish lock err = %v", err)
	}
	if err := FailAntigravityHelper(configDir, 10, 20, "s-active", lookup); !errors.Is(err, ErrSessionsLocked) {
		unlock()
		t.Fatalf("Fail lock err = %v", err)
	}
	unlock()

	// Write failure inside StopAntigravityWakeHelpers + corrupt second-pass file.
	corruptSecond := antigravityProcFile(hm.dir, 12, 22)
	if err := writeAntigravityJSON(hm.dir, corruptSecond, antigravityProcState{
		CurrentSessionID: "s3",
		Helper:           &antigravityHelperRecord{Status: "live", PID: 703, StartMS: 7003, SessionID: "s3", AttemptID: "a3"},
	}); err != nil {
		t.Fatal(err)
	}
	terminateAntigravityProc = func(pid int, _ int64) error {
		if pid == 703 {
			_ = os.WriteFile(corruptSecond, []byte("{corrupt"), 0o600)
		}
		return proc.ErrNotFound
	}
	origCreate := createAntigravityTemp
	t.Cleanup(func() { createAntigravityTemp = origCreate })
	createAntigravityTemp = func(string, string) (*os.File, error) { return nil, errors.New("write err") }
	err = StopAntigravityWakeHelpers(configDir)
	createAntigravityTemp = origCreate
	if err == nil || !strings.Contains(err.Error(), "write err") {
		t.Fatalf("expected write err, got %v", err)
	}

	// writeAntigravityJSON error branches: Write err (read-only file), Sync err, Close err, protectPath err, Rename err.
	roPath := filepath.Join(t.TempDir(), "ro")
	if err := os.WriteFile(roPath, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	createAntigravityTemp = func(string, string) (*os.File, error) { return os.Open(roPath) }
	if err := writeAntigravityJSON(hm.dir, filepath.Join(hm.dir, "out.json"), antigravityProcState{}); err == nil {
		t.Fatal("expected Write error on read-only fd")
	}
	createAntigravityTemp = origCreate

	origSync := syncAntigravityTemp
	t.Cleanup(func() { syncAntigravityTemp = origSync })
	syncAntigravityTemp = func(*os.File) error { return errors.New("sync failed") }
	if err := writeAntigravityJSON(hm.dir, filepath.Join(hm.dir, "out.json"), antigravityProcState{}); err == nil {
		t.Fatal("expected Sync error")
	}
	syncAntigravityTemp = func(f *os.File) error { _ = f.Close(); return nil }
	if err := writeAntigravityJSON(hm.dir, filepath.Join(hm.dir, "out.json"), antigravityProcState{}); err == nil {
		t.Fatal("expected Close error")
	}
	syncAntigravityTemp = origSync

	origProtect := protectPath
	t.Cleanup(func() { protectPath = origProtect })
	protectPath = func(string) error { return errors.New("protect failed") }
	if err := writeAntigravityJSON(hm.dir, filepath.Join(hm.dir, "out.json"), antigravityProcState{}); err == nil {
		t.Fatal("expected protectPath error")
	}
	// Also cover PublishAntigravityHelper and FailAntigravityHelper directory() error via protectPath.
	if _, err := PublishAntigravityHelper(configDir, owner, lookup); err == nil {
		t.Fatal("expected Publish directory error")
	}
	if err := FailAntigravityHelper(configDir, 10, 20, "s-active", lookup); err == nil {
		t.Fatal("expected Fail directory error")
	}
	protectPath = origProtect

	nonEmptyDir := filepath.Join(hm.dir, "nonempty")
	if err := os.MkdirAll(filepath.Join(nonEmptyDir, "child"), 0o700); err != nil {
		t.Fatal(err)
	}
	if err := writeAntigravityJSON(hm.dir, nonEmptyDir, antigravityProcState{}); err == nil {
		t.Fatal("expected Rename error onto directory")
	}

	// helperAlive with nil/non-live/invalid PID.
	if helperAlive(nil, lookup) || helperAlive(&antigravityHelperRecord{Status: "failed", PID: 10, StartMS: 20}, lookup) {
		t.Fatal("helperAlive non-live")
	}
}

func writeWakeTestDoc(t *testing.T, wakePath string, attempts []map[string]any) {
	t.Helper()
	if err := os.MkdirAll(filepath.Dir(wakePath), 0o700); err != nil {
		t.Fatal(err)
	}
	raw, err := json.Marshal(map[string]any{
		"version":  1,
		"client":   "antigravity",
		"attempts": attempts,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(wakePath, append(raw, '\n'), 0o600); err != nil {
		t.Fatal(err)
	}
}

func makeAgySystemStep(t *testing.T, source, typ, sender, msg string, withPreamble bool) string {
	t.Helper()
	prefix := ""
	if withPreamble {
		prefix = antigravitySystemPreamble
	}
	content := prefix + "<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-13T11:57:38Z sender=" + sender + " priority=MESSAGE_PRIORITY_HIGH content=" + msg + "\n</SYSTEM_MESSAGE>"
	raw, err := json.Marshal(map[string]any{
		"step_index": 4,
		"source":     source,
		"type":       typ,
		"status":     "DONE",
		"content":    content,
	})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw) + "\n"
}

func TestAntigravityIncrementalScannerEdgesAndMerge(t *testing.T) {
	_, tokenPath, getenv := agyTestEnv(t)
	sessions := NewSessions(tokenPath)
	const convID = "e28a6164-6409-4810-b8ee-df8202a16a0a"
	const wakeMsg = "Iris notification [iris-wake:0123456789abcdef0123456789abcdef]: unread mail or freed claims are waiting. Call the Iris inbox tool to read them."

	// Strict line matcher rejects non-JSON, wrong source/type, missing tags/headers, background tasks, and partial matches.
	for _, badLine := range []string{
		"not json",
		`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=2026-11-13T11:57:38Z sender=` + convID + ` priority=HIGH content=` + wakeMsg + `\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"no tags"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\nno closing"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\nStop hook blocked termination\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp= \nsender=x\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t1 nosender\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t1 sender=` + convID + `/task-1 priority=HIGH content=` + wakeMsg + `\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t1 sender=other priority=HIGH content=` + wakeMsg + `\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t1 sender=` + convID + ` noprio\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t1 sender=` + convID + ` priority=\tbad content=` + wakeMsg + `\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t1 sender=` + convID + ` priority=HIGH nocontent\n</SYSTEM_MESSAGE>"}`,
		`{"source":"SYSTEM","type":"SYSTEM_MESSAGE","content":"<SYSTEM_MESSAGE>\n[Message] timestamp=t1 sender=` + convID + ` priority=HIGH content=` + wakeMsg + ` extra\n</SYSTEM_MESSAGE>"}`,
	} {
		if matchesAntigravityWakeLine([]byte(badLine), convID, wakeMsg) {
			t.Fatalf("accepted invalid line: %s", badLine)
		}
	}
	// Valid without preamble and interactive sender=system both match.
	noPreamble := strings.TrimSpace(makeAgySystemStep(t, "SYSTEM", "SYSTEM_MESSAGE", convID, wakeMsg, false))
	if !matchesAntigravityWakeLine([]byte(noPreamble), convID, wakeMsg) {
		t.Fatal("rejected valid SYSTEM_MESSAGE without preamble")
	}
	interactiveSender := strings.TrimSpace(makeAgySystemStep(t, "SYSTEM", "SYSTEM_MESSAGE", "system", wakeMsg, true))
	if !matchesAntigravityWakeLine([]byte(interactiveSender), convID, wakeMsg) {
		t.Fatal("rejected valid interactive sender=system SYSTEM_MESSAGE")
	}

	// Nil sessions / invalid session / missing wake file / consumed attempt / missing fields.
	if c, more, err := ScanAntigravityWakeSession(nil, convID, "", time.Now(), time.Second); c || more || err != nil {
		t.Fatal("nil sessions")
	}
	if c, more, err := ScanAntigravityWakeSession(sessions, "", "", time.Now(), time.Second); c || more || err != nil {
		t.Fatal("empty session")
	}
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "", time.Now(), time.Second); c || more || err != nil {
		t.Fatal("missing wake file")
	}

	wakePath := sessions.WakePath("antigravity", convID)
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "a0", "message": wakeMsg, "consumed_ms": 123}})
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "", time.Now(), time.Second); c || more || err != nil {
		t.Fatal("already consumed")
	}
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "a0f", "message": wakeMsg, "answer": "failed"}})
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "/tmp/hint.jsonl", time.Now(), time.Second); c || more || err != nil {
		t.Fatal("already failed")
	}
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "", "message": wakeMsg}})
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "", time.Now(), time.Second); c || more || err != nil {
		t.Fatal("missing id")
	}
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "a1", "message": wakeMsg}})
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "", time.Now(), time.Second); c || more || err != nil {
		t.Fatal("missing transcript path")
	}

	// Missing transcript file on disk is a clean no-op.
	tDir := t.TempDir()
	missingTranscript := filepath.Join(tDir, "missing.jsonl")
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, missingTranscript, time.Now(), time.Second); c || more || err != nil {
		t.Fatal("missing transcript file")
	}

	// Use small scan/line limits in one sub-section to test multi-pass budget cuts, >64KiB line skipping,
	// busy-race helper continuation, rotation, truncation, and stale-attempt / monotonic merges deterministically.
	origScanLimit := antigravityScanLimit
	origLineLimit := antigravityLineLimit
	t.Cleanup(func() {
		antigravityScanLimit = origScanLimit
		antigravityLineLimit = origLineLimit
	})
	antigravityScanLimit = 900
	antigravityLineLimit = 800

	transcript := filepath.Join(tDir, "transcript_full.jsonl")
	// Build content:
	// 1. An oversized line (> 800 bytes, spanning > 2 passes of 900 bytes = 2100 bytes) + "\n"
	// 2. Padding lines so that the real SYSTEM_MESSAGE (~540 bytes) straddles a 900-byte pass boundary!
	oversized := `{"step_index":1,"source":"MODEL","type":"GENERIC","content":"` + strings.Repeat("X", 2100) + "\"}\n"
	padLine := `{"step_index":2,"source":"MODEL","type":"GENERIC","content":"` + strings.Repeat("Y", 500) + "\"}\n"
	wakeLine := makeAgySystemStep(t, "SYSTEM", "SYSTEM_MESSAGE", convID, wakeMsg, true)
	fullText := oversized + padLine + wakeLine
	if err := os.WriteFile(transcript, []byte(fullText), 0o600); err != nil {
		t.Fatal(err)
	}

	now := time.UnixMilli(200_000_000_000)
	oldConsumed := now.Add(-31 * 24 * time.Hour).UnixMilli()
	writeWakeTestDoc(t, wakePath, []map[string]any{
		{
			"id":          "old-attempt",
			"token":       "old-tok",
			"message":     "old-msg",
			"answer":      "submitted",
			"consumed_ms": oldConsumed,
			"scan":        map[string]any{"transcript_path": transcript, "scanned_offset": 10},
		},
		{
			"id":      "att-live",
			"message": wakeMsg,
			"scan":    map[string]any{"transcript_path": transcript, "scanned_offset": 0},
		},
	})

	// Pass 1 (simulating PostInvocation hitting pass budget inside oversized line): skipping_line becomes true, hasMore=true, not consumed yet.
	consumed, hasMore, err := ScanAntigravityWakeSession(sessions, convID, transcript, now, time.Second)
	if err != nil || consumed || !hasMore {
		t.Fatalf("pass 1 = consumed=%v hasMore=%v err=%v", consumed, hasMore, err)
	}
	progress, ok := readWake(wakePath)
	if !ok || attemptText(progress.fields, "client") != "antigravity" {
		t.Fatal("cursor progress dropped the guard's recorded client")
	}

	// Continuation passes (simulating helper poll loop catching up after session returned to idle):
	// walks across remaining oversized line, hits half-line budget cut on wakeLine without advancing past line start,
	// then reads complete wakeLine cleanly and consumes att-live!
	passes := 1
	for !consumed && hasMore && passes < 10 {
		passes++
		consumed, hasMore, err = ScanAntigravityWakeSession(sessions, convID, "", now, time.Second)
		if err != nil {
			t.Fatalf("pass %d err = %v", passes, err)
		}
	}
	if !consumed || passes < 3 {
		t.Fatalf("expected multi-pass consumption, got consumed=%v passes=%d", consumed, passes)
	}

	// Verify att-live has consumed_ms set AND old-attempt had token/message/answer/scan forgotten!
	d, ok := readWake(wakePath)
	if !ok || attemptTime(d.attempts[1], "consumed_ms") != now.UnixMilli() || attemptText(d.fields, "client") != "antigravity" {
		t.Fatalf("wake doc after consume = %+v", d)
	}
	if _, hasScan := d.attempts[0]["scan"]; hasScan {
		t.Fatal("old consumed attempt kept scan cursor past memoryAge")
	}

	// Also verify PostInvocation Runner wiring consumes an outstanding guard directly.
	antigravityScanLimit = origScanLimit
	antigravityLineLimit = origLineLimit
	writeWakeTestDoc(t, wakePath, []map[string]any{{
		"id":      "att-hook",
		"message": wakeMsg,
		"scan":    map[string]any{"transcript_path": "/stale/path.jsonl", "file_id": "stale", "scanned_offset": 999999},
	}})
	(Runner{
		ClientName: "antigravity",
		EventName:  "PostInvocation",
		Stdin:      agyJSON(t, map[string]any{"conversationId": convID, "transcriptPath": transcript}),
		Getenv:     getenv,
		Now:        func() time.Time { return now },
	}).Run()
	d, _ = readWake(wakePath)
	if attemptTime(d.attempts[0], "consumed_ms") != now.UnixMilli() {
		t.Fatal("PostInvocation did not consume wake guard after transcriptHint reset")
	}

	// Rotation & truncation reset + EOF no-op when already caught up.
	smallTranscript := filepath.Join(tDir, "rot.jsonl")
	if err := os.WriteFile(smallTranscript, []byte("{\"step_index\":0}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	f, fid, sz, err := openRegularTranscript(smallTranscript)
	if err != nil {
		t.Fatal(err)
	}
	_ = f.Close()

	writeWakeTestDoc(t, wakePath, []map[string]any{{
		"id":      "att-rot",
		"message": wakeMsg,
		"scan":    map[string]any{"transcript_path": smallTranscript, "file_id": fid, "scanned_offset": sz},
	}})
	// At EOF with matching FileID -> no-op without locking.
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "", now, time.Second); c || more || err != nil {
		t.Fatalf("EOF no-op = %v, %v, %v", c, more, err)
	}
	// Truncation (stored ScannedOffset > current file size) resets cursor to current size.
	writeWakeTestDoc(t, wakePath, []map[string]any{{
		"id":      "att-rot",
		"message": wakeMsg,
		"scan":    map[string]any{"transcript_path": smallTranscript, "file_id": fid, "scanned_offset": sz + 500},
	}})
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "", now, time.Second); c || more || err != nil {
		t.Fatalf("truncation reset = %v, %v, %v", c, more, err)
	}

	// Multi-pass same-inode truncation: stored offset is ahead of truncated size, pass 1 resets and persists
	// intermediate progress on the same FileID, and continuation passes reach and consume the wake line.
	antigravityScanLimit = 900
	antigravityLineLimit = 800
	truncTranscript := filepath.Join(tDir, "same_inode_trunc.jsonl")
	if err := os.WriteFile(truncTranscript, []byte(strings.Repeat(padLine, 6)), 0o600); err != nil {
		t.Fatal(err)
	}
	tfOpen, truncFID, truncInitSz, err := openRegularTranscript(truncTranscript)
	if err != nil {
		t.Fatal(err)
	}
	_ = tfOpen.Close()
	writeWakeTestDoc(t, wakePath, []map[string]any{{
		"id":      "att-trunc-multipass",
		"message": wakeMsg,
		"scan":    map[string]any{"transcript_path": truncTranscript, "file_id": truncFID, "scanned_offset": truncInitSz + 2000},
	}})
	// Truncate the same file in place so FileID stays identical while size drops below stored ScannedOffset,
	// placing the wake line beyond the first 900-byte pass budget.
	tfWrite, err := os.OpenFile(truncTranscript, os.O_WRONLY|os.O_TRUNC, 0o600)
	if err != nil {
		t.Fatal(err)
	}
	if _, err := tfWrite.WriteString(padLine + padLine + wakeLine); err != nil {
		_ = tfWrite.Close()
		t.Fatal(err)
	}
	if err := tfWrite.Close(); err != nil {
		t.Fatal(err)
	}
	tfAfter, afterFID, afterSz, err := openRegularTranscript(truncTranscript)
	if err != nil {
		t.Fatal(err)
	}
	_ = tfAfter.Close()
	if afterFID != truncFID || afterSz >= truncInitSz+2000 {
		t.Fatalf("expected in-place truncation keeping FileID %q (got %q) and smaller size %d", truncFID, afterFID, afterSz)
	}
	c1, more1, err := ScanAntigravityWakeSession(sessions, convID, "", now, time.Second)
	if err != nil || c1 || !more1 {
		t.Fatalf("same-inode truncation pass 1 = consumed=%v hasMore=%v err=%v", c1, more1, err)
	}
	truncDoc, ok := readWake(wakePath)
	if !ok || len(truncDoc.attempts) != 1 {
		t.Fatal("missing wake doc after same-inode truncation pass 1")
	}
	var savedTrunc AntigravityScanCursor
	if err := json.Unmarshal(truncDoc.attempts[0]["scan"], &savedTrunc); err != nil {
		t.Fatal(err)
	}
	if savedTrunc.FileID != truncFID || savedTrunc.ScannedOffset <= 0 || savedTrunc.ScannedOffset >= afterSz {
		t.Fatalf("same-inode truncation pass 1 did not persist reset cursor: %+v (afterSz=%d)", savedTrunc, afterSz)
	}
	truncConsumed := false
	for step := range 5 {
		var errStep error
		truncConsumed, more1, errStep = ScanAntigravityWakeSession(sessions, convID, "", now, time.Second)
		if errStep != nil {
			t.Fatalf("same-inode truncation continuation %d err = %v", step, errStep)
		}
		if truncConsumed || !more1 {
			break
		}
	}
	if !truncConsumed {
		t.Fatal("same-inode truncation continuation passes never consumed wake")
	}
	antigravityScanLimit = origScanLimit
	antigravityLineLimit = origLineLimit

	// Read error, Protect error, Lock error, vanished wake file, stale attempt ID, and non-advancing cursor merge.
	origRead := readTranscriptChunk
	readTranscriptChunk = func(*os.File, int64, int64) ([]byte, error) { return nil, errors.New("io err") }
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "att-io", "message": wakeMsg, "scan": map[string]any{"transcript_path": smallTranscript}}})
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, "", now, time.Second); c || more || err != nil {
		readTranscriptChunk = origRead
		t.Fatalf("read chunk err = %v, %v, %v", c, more, err)
	}
	readTranscriptChunk = origRead

	badSess := &Sessions{memory: fileMemory{dir: filepath.Join(tDir, "sessions"), now: time.Now, restrict: func(string) error { return errors.New("restrict err") }}}
	writeWakeTestDoc(t, badSess.WakePath("antigravity", convID), []map[string]any{{"id": "att-p", "message": wakeMsg, "scan": map[string]any{"transcript_path": smallTranscript}}})
	if _, _, err := ScanAntigravityWakeSession(badSess, convID, "", now, time.Second); err == nil {
		t.Fatal("expected Protect error")
	}

	unlock, err := sessions.Lock(time.Second)
	if err != nil {
		t.Fatal(err)
	}
	_, _, lockErr := ScanAntigravityWakeSession(sessions, convID, "", now, 5*time.Millisecond)
	unlock()
	if !errors.Is(lockErr, ErrSessionsLocked) {
		t.Fatalf("expected ErrSessionsLocked, got %v", lockErr)
	}

	// Monotonic cursor check unit assertions: same FileID regression rejected, equal offset setting SkippingLine accepted, stale rotation rejected.
	stored := AntigravityScanCursor{TranscriptPath: smallTranscript, FileID: "f1", ScannedOffset: 100, SkippingLine: false}
	if shouldAdvanceAntigravityCursor(stored, antigravityScanPass{Next: AntigravityScanCursor{TranscriptPath: smallTranscript, FileID: "f1", ScannedOffset: 50}}) {
		t.Fatal("accepted backward offset on same file_id")
	}
	if !shouldAdvanceAntigravityCursor(stored, antigravityScanPass{Next: AntigravityScanCursor{TranscriptPath: smallTranscript, FileID: "f1", ScannedOffset: 100, SkippingLine: true}}) {
		t.Fatal("rejected equal-offset SkippingLine transition")
	}
	if shouldAdvanceAntigravityCursor(stored, antigravityScanPass{
		ObservedStored:     AntigravityScanCursor{TranscriptPath: smallTranscript, FileID: "f0"},
		RotatedOrTruncated: true,
		Next:               AntigravityScanCursor{TranscriptPath: smallTranscript, FileID: "f2", ScannedOffset: 10},
	}) {
		t.Fatal("accepted stale rotation from old ObservedStored")
	}

	// Hinted transcript_path naming a different file from stored cursor saves the hinted cursor so subsequent passes do not rescan from 0.
	hintedTranscript := filepath.Join(t.TempDir(), "hinted.jsonl")
	if err := os.WriteFile(hintedTranscript, []byte(`{"source":"USER_EXPLICIT","type":"USER_INPUT","content":"hi"}`+"\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	writeWakeTestDoc(t, wakePath, []map[string]any{{
		"id":      "att-hint",
		"message": wakeMsg,
		"scan":    map[string]any{"transcript_path": smallTranscript, "file_id": fid, "scanned_offset": sz},
	}})
	if c, more, err := ScanAntigravityWakeSession(sessions, convID, hintedTranscript, now, time.Second); c || more || err != nil {
		t.Fatalf("hinted scan = %v, %v, %v", c, more, err)
	}
	hintDoc, ok := readWake(wakePath)
	if !ok || len(hintDoc.attempts) != 1 {
		t.Fatal("missing hinted wake doc")
	}
	var savedHint AntigravityScanCursor
	if err := json.Unmarshal(hintDoc.attempts[0]["scan"], &savedHint); err != nil {
		t.Fatal(err)
	}
	if savedHint.TranscriptPath != hintedTranscript || savedHint.FileID == "" || savedHint.ScannedOffset == 0 {
		t.Fatalf("hinted cursor was not saved: %+v", savedHint)
	}

	// Concurrent wake file removal / attempt replacement / cursor advance before merge lock is acquired.
	readTranscriptChunk = func(f *os.File, off, limit int64) ([]byte, error) {
		_ = os.Remove(wakePath)
		return origRead(f, off, limit)
	}
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "att-vanish", "message": wakeMsg, "scan": map[string]any{"transcript_path": smallTranscript}}})
	if c, _, err := ScanAntigravityWakeSession(sessions, convID, "", now, time.Second); c || err != nil {
		readTranscriptChunk = origRead
		t.Fatalf("vanished wake file = %v, %v", c, err)
	}

	readTranscriptChunk = func(f *os.File, off, limit int64) ([]byte, error) {
		writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "att-newer", "message": wakeMsg, "scan": map[string]any{"transcript_path": smallTranscript}}})
		return origRead(f, off, limit)
	}
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "att-stale", "message": wakeMsg, "scan": map[string]any{"transcript_path": smallTranscript}}})
	if c, _, err := ScanAntigravityWakeSession(sessions, convID, "", now, time.Second); c || err != nil {
		readTranscriptChunk = origRead
		t.Fatalf("replaced attempt = %v, %v", c, err)
	}

	readTranscriptChunk = func(f *os.File, off, limit int64) ([]byte, error) {
		writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "att-ahead", "message": wakeMsg, "scan": map[string]any{"transcript_path": smallTranscript, "file_id": fid, "scanned_offset": sz + 999}}})
		return origRead(f, off, limit)
	}
	writeWakeTestDoc(t, wakePath, []map[string]any{{"id": "att-ahead", "message": wakeMsg, "scan": map[string]any{"transcript_path": smallTranscript}}})
	if c, _, err := ScanAntigravityWakeSession(sessions, convID, "", now, time.Second); c || err != nil {
		readTranscriptChunk = origRead
		t.Fatalf("ahead cursor = %v, %v", c, err)
	}
	readTranscriptChunk = origRead
}

func TestAntigravityHooksSkipFsyncAndRedundantPreInvocationWrites(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	enableAgyWake(t, configDir)
	asInteractive(t)
	const pid, startMS, convID = 6200, int64(88000), "conv-no-fsync"
	anc := func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: pid, StartMS: startMS, Name: "agy"}, nil
	}

	syncCalls := 0
	origSync := syncAntigravityTemp
	syncAntigravityTemp = func(f *os.File) error {
		syncCalls++
		return origSync(f)
	}
	t.Cleanup(func() { syncAntigravityTemp = origSync })

	// 1. SessionStart, PreInvocation, PostInvocation, Stop must not fsync inside hooks.
	for _, ev := range []struct {
		name    string
		payload map[string]any
	}{
		{"SessionStart", map[string]any{"conversationId": convID, "transcriptPath": "/tmp/t.jsonl"}},
		{"PreInvocation", map[string]any{"conversationId": convID, "transcriptPath": "/tmp/t.jsonl"}},
		{"PostInvocation", map[string]any{"conversationId": convID, "transcriptPath": "/tmp/t.jsonl"}},
		{"Stop", map[string]any{"conversationId": convID, "transcriptPath": "/tmp/t.jsonl", "fullyIdle": true, "terminationReason": "NO_TOOL_CALL", "executionNum": 1}},
	} {
		(Runner{
			ClientName: "antigravity",
			EventName:  ev.name,
			Stdin:      agyJSON(t, ev.payload),
			Getenv:     getenv,
			Ancestor:   anc,
			after:      never,
			logAfter:   never,
			lockClock:  stands,
		}).Run()
	}
	if syncCalls != 0 {
		t.Fatalf("hook path called syncAntigravityTemp %d times, want 0", syncCalls)
	}

	// 2. First PreInvocation clears Idle once; second PreInvocation with identical state writes nothing.
	origRename := renameAntigravityStateFile
	t.Cleanup(func() { renameAntigravityStateFile = origRename })
	writes := 0
	renameAntigravityStateFile = func(oldpath, newpath string) error {
		writes++
		return os.Rename(oldpath, newpath)
	}
	preRun := func(path string) {
		(Runner{
			ClientName: "antigravity",
			EventName:  "PreInvocation",
			Stdin:      agyJSON(t, map[string]any{"conversationId": convID, "transcriptPath": path}),
			Getenv:     getenv,
			Ancestor:   anc,
			after:      never,
			logAfter:   never,
			lockClock:  stands,
		}).Run()
	}
	preRun("/tmp/t.jsonl")
	if writes != 1 {
		t.Fatalf("PreInvocation after idle Stop wrote %d times, want 1", writes)
	}
	preRun("/tmp/t.jsonl")
	if writes != 1 {
		t.Fatalf("redundant PreInvocation wrote %d times, want still 1", writes)
	}
	preRun("/tmp/t2.jsonl")
	if writes != 2 {
		t.Fatalf("PreInvocation with changed transcriptPath wrote %d times, want 2", writes)
	}

	// 3. PublishAntigravityHelper (parent launcher) still fsyncs per ADR 028.
	if _, err := PublishAntigravityHelper(configDir, AntigravityHelperOwner{
		AgyPID:        pid,
		AgyStartMS:    startMS,
		HelperPID:     9901,
		HelperStartMS: 9902,
		SessionID:     convID,
		AttemptID:     "att-sync",
	}, func(int) (proc.Snapshot, bool) { return proc.Snapshot{}, false }); err != nil {
		t.Fatal(err)
	}
	if syncCalls != 1 {
		t.Fatalf("PublishAntigravityHelper sync calls = %d, want 1", syncCalls)
	}
}

func TestAntigravityPreInvocationReplacesUnreadableIdleState(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	m := antigravityHelpersMemory(configDir)
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}
	preInvocation := func(sessionID string) {
		t.Helper()
		out := (Runner{
			ClientName: "antigravity",
			EventName:  "PreInvocation",
			Stdin:      agyJSON(t, map[string]any{"conversationId": sessionID}),
			Getenv:     getenv,
			Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, errors.New("no agy") },
			after:      never,
			logAfter:   never,
			lockClock:  stands,
		}).Run()
		if out.Exit != 0 || string(out.Stdout) != "{\"decision\":\"allow\"}\n" || len(out.Stderr) != 0 {
			t.Fatalf("allow output = exit %d stdout %q stderr %q", out.Exit, out.Stdout, out.Stderr)
		}
	}

	preInvocation("conv-missing")
	if _, err := os.Stat(antigravityConvFile(m.dir, "conv-missing")); !errors.Is(err, os.ErrNotExist) {
		t.Fatalf("PreInvocation wrote absent conversation state without a transcript: %v", err)
	}

	const sessionID = "conv-unreadable"
	target := antigravityConvFile(m.dir, sessionID)
	idle := AntigravityConvState{Idle: true, TranscriptPath: "turn.jsonl", FileID: "file", IdleOffset: 42}
	if err := writeAntigravityJSON(m.dir, target, idle); err != nil {
		t.Fatal(err)
	}
	origRead := readAntigravityConvBytes
	t.Cleanup(func() { readAntigravityConvBytes = origRead })
	failRead := true
	readAntigravityConvBytes = func(path string) ([]byte, error) {
		if path == target && failRead {
			failRead = false
			return nil, &os.PathError{Op: "open", Path: path, Err: os.ErrPermission}
		}
		return origRead(path)
	}

	preInvocation(sessionID)
	if failRead {
		t.Fatal("PreInvocation did not encounter the injected read failure")
	}
	state, ok := ReadAntigravityConvState(configDir, sessionID)
	if !ok || state.Idle || state.FileID != "" || state.IdleOffset != 0 {
		t.Fatalf("PreInvocation did not replace unreadable idle state: %+v, %v", state, ok)
	}
}

func TestAntigravitySessionStartPrunesOrphanedTempAndStaleHelperFiles(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	helperDir := filepath.Join(configDir, antigravityHelperDirName)
	if err := os.MkdirAll(helperDir, 0o700); err != nil {
		t.Fatal(err)
	}

	now := time.Now()
	staleTmpOld := filepath.Join(helperDir, ".tmp-stale-old")
	freshTmp := filepath.Join(helperDir, ".tmp-fresh")
	staleJSON := filepath.Join(helperDir, "conv-stale.json")
	freshJSON := filepath.Join(helperDir, "123-456.json")
	lockFile := filepath.Join(helperDir, sessionsLock)

	for _, f := range []struct {
		path string
		age  time.Duration
	}{
		{staleTmpOld, 2 * time.Hour},
		{freshTmp, 5 * time.Minute},
		{staleJSON, memoryAge + time.Hour},
		{freshJSON, time.Hour},
		{lockFile, memoryAge + time.Hour},
	} {
		if err := os.WriteFile(f.path, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-f.age)
		if err := os.Chtimes(f.path, mt, mt); err != nil {
			t.Fatal(err)
		}
	}
	// Seed >pruneLimit extra stale temps so two passes prune everything boundedly.
	for i := range pruneLimit + 2 {
		p := filepath.Join(helperDir, fmt.Sprintf(".tmp-bulk-%03d", i))
		if err := os.WriteFile(p, []byte("{}\n"), 0o600); err != nil {
			t.Fatal(err)
		}
		mt := now.Add(-2 * time.Hour)
		if err := os.Chtimes(p, mt, mt); err != nil {
			t.Fatal(err)
		}
	}

	startHook := func(sess string) {
		(Runner{
			ClientName: "antigravity",
			EventName:  "SessionStart",
			Stdin:      agyJSON(t, map[string]any{"conversationId": sess}),
			Getenv:     getenv,
			Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, errors.New("no agy") },
			Now:        func() time.Time { return now },
			after:      never,
			logAfter:   never,
			lockClock:  stands,
		}).Run()
	}
	startHook("conv-prune-1")
	startHook("conv-prune-2")

	for _, gone := range []string{staleTmpOld, staleJSON, filepath.Join(helperDir, ".tmp-bulk-000")} {
		if _, err := os.Stat(gone); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale helper artifact %s to be pruned, stat err=%v", gone, err)
		}
	}
	for _, kept := range []string{freshTmp, freshJSON, lockFile} {
		if _, err := os.Stat(kept); err != nil {
			t.Fatalf("expected non-stale file %s to remain: %v", kept, err)
		}
	}

	// Expired deadline aborts stale removal without removing remaining files.
	lateTmp := filepath.Join(helperDir, ".tmp-deadline")
	if err := os.WriteFile(lateTmp, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	removeStaleAntigravityEntries(
		[]staleHelperEntry{{path: lateTmp, cutoff: now.Add(time.Hour)}},
		func() time.Time { return now },
		now,
	)
	if _, err := os.Stat(lateTmp); err != nil {
		t.Fatalf("expected deadline-expired prune to stop before removing %s: %v", lateTmp, err)
	}

	// If the deadline expires while scanning live references, keep the conversation.
	lateConv := antigravityConvFile(helperDir, "conv-deadline")
	if err := os.WriteFile(lateConv, []byte("{}\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	mono := now
	deadline := now.Add(time.Second)
	removeStaleAntigravityEntries(
		[]staleHelperEntry{{path: lateConv, cutoff: now.Add(time.Hour)}},
		func() time.Time {
			current := mono
			mono = deadline
			return current
		},
		deadline,
	)
	if _, err := os.Stat(lateConv); err != nil {
		t.Fatalf("expected conversation to survive an expired reference scan: %v", err)
	}
}

func TestAntigravitySessionStartKeepsStaleStateForLiveProcessIdentity(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	enableAgyWake(t, configDir)
	m := antigravityHelpersMemory(configDir)
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}

	const livePID, deadPID = 6200, 6201
	const liveStart, oldStart = int64(88000), int64(87000)
	origLookup := lookupAntigravityProc
	t.Cleanup(func() { lookupAntigravityProc = origLookup })
	lookupAntigravityProc = func(pid int) (proc.Snapshot, bool) {
		if pid == livePID {
			return proc.Snapshot{PID: pid, StartMS: liveStart}, true
		}
		return proc.Snapshot{}, false
	}

	owner := AntigravityHelperOwner{
		AgyPID: livePID, AgyStartMS: liveStart, HelperPID: 6300, HelperStartMS: 89000,
		SessionID: "conv-live", AttemptID: "att-live",
	}
	state := antigravityProcState{
		CurrentSessionID:     owner.SessionID,
		SupersededSessionIDs: []string{"conv-superseded"},
		Helper: &antigravityHelperRecord{
			Status: "live", PID: owner.HelperPID, StartMS: owner.HelperStartMS,
			SessionID: owner.SessionID, AttemptID: owner.AttemptID,
		},
	}
	livePath := antigravityProcFile(m.dir, livePID, liveStart)
	reusedPath := antigravityProcFile(m.dir, livePID, oldStart)
	deadPath := antigravityProcFile(m.dir, deadPID, oldStart)
	now := time.Now()
	old := now.Add(-memoryAge - time.Hour)
	for _, path := range []string{livePath, reusedPath, deadPath} {
		if err := writeAntigravityJSON(m.dir, path, state); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	out := (Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-new"}),
		Getenv:     getenv,
		Ancestor: func() (proc.Ancestor, error) {
			return proc.Ancestor{PID: 6202, StartMS: 90000, Name: "agy"}, nil
		},
		Now:       func() time.Time { return now },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if out.Exit != 0 || string(out.Stdout) != "{\"decision\":\"allow\"}\n" || len(out.Stderr) != 0 {
		t.Fatalf("allow output = exit %d stdout %q stderr %q", out.Exit, out.Stdout, out.Stderr)
	}
	if !VerifyAntigravityHelper(configDir, owner, nil) {
		t.Fatal("pruning invalidated the live process's helper")
	}
	kept, ok := readAntigravityProcFile(livePath)
	if !ok || len(kept.SupersededSessionIDs) != 1 || kept.SupersededSessionIDs[0] != "conv-superseded" {
		t.Fatalf("live process lost its superseded sessions: %+v, %v", kept, ok)
	}
	for _, path := range []string{reusedPath, deadPath} {
		if _, err := os.Stat(path); !errors.Is(err, os.ErrNotExist) {
			t.Fatalf("expected stale process state %s to be pruned, stat err=%v", path, err)
		}
	}
}

func TestAntigravitySessionStartKeepsStaleConversationsForLiveProcesses(t *testing.T) {
	configDir, _, getenv := agyTestEnv(t)
	m := antigravityHelpersMemory(configDir)
	if err := m.directory(); err != nil {
		t.Fatal(err)
	}

	const livePID, deadPID, newPID = 6200, 6201, 6202
	const liveStart, oldStart, newStart = int64(88000), int64(87000), int64(90000)
	origLookup := lookupAntigravityProc
	t.Cleanup(func() { lookupAntigravityProc = origLookup })
	lookupAntigravityProc = func(pid int) (proc.Snapshot, bool) {
		switch pid {
		case livePID:
			return proc.Snapshot{PID: pid, StartMS: liveStart}, true
		case newPID:
			return proc.Snapshot{PID: pid, StartMS: newStart}, true
		}
		return proc.Snapshot{}, false
	}

	now := time.Now()
	old := now.Add(-memoryAge - time.Hour)
	for _, p := range []struct {
		pid     int
		startMS int64
		state   antigravityProcState
	}{
		{livePID, liveStart, antigravityProcState{
			CurrentSessionID:     "conv-current",
			SupersededSessionIDs: []string{"conv-superseded"},
		}},
		{deadPID, oldStart, antigravityProcState{CurrentSessionID: "conv-dead"}},
		{livePID, oldStart, antigravityProcState{SupersededSessionIDs: []string{"conv-reused"}}},
	} {
		if err := writeAntigravityJSON(m.dir, antigravityProcFile(m.dir, p.pid, p.startMS), p.state); err != nil {
			t.Fatal(err)
		}
	}
	idle := AntigravityConvState{Idle: true, TranscriptPath: "turn.jsonl", FileID: "file", IdleOffset: 42}
	keep := []string{"conv-current", "conv-superseded", "conv-resumed"}
	prune := []string{"conv-orphan", "conv-dead", "conv-reused"}
	for _, id := range append(keep, prune...) {
		path := antigravityConvFile(m.dir, id)
		if err := writeAntigravityJSON(m.dir, path, idle); err != nil {
			t.Fatal(err)
		}
		if err := os.Chtimes(path, old, old); err != nil {
			t.Fatal(err)
		}
	}

	out := (Runner{
		ClientName: "antigravity",
		EventName:  "SessionStart",
		Stdin:      agyJSON(t, map[string]any{"conversationId": "conv-resumed"}),
		Getenv:     getenv,
		Ancestor: func() (proc.Ancestor, error) {
			return proc.Ancestor{PID: newPID, StartMS: newStart, Name: "agy"}, nil
		},
		Now:       func() time.Time { return now },
		after:     never,
		logAfter:  never,
		lockClock: stands,
	}).Run()
	if out.Exit != 0 || string(out.Stdout) != "{\"decision\":\"allow\"}\n" || len(out.Stderr) != 0 {
		t.Fatalf("allow output = exit %d stdout %q stderr %q", out.Exit, out.Stdout, out.Stderr)
	}
	for _, id := range keep {
		if state, ok := ReadAntigravityConvState(configDir, id); !ok || state != idle {
			t.Errorf("live process's conversation %q lost idle state: %+v, %v", id, state, ok)
		}
	}
	for _, id := range prune {
		if _, err := os.Stat(antigravityConvFile(m.dir, id)); !errors.Is(err, os.ErrNotExist) {
			t.Errorf("expected stale conversation %q to be pruned, stat err=%v", id, err)
		}
	}
}

func TestInspectAntigravityHelpersReportsOnlyRunningAgyProcesses(t *testing.T) {
	if states, err := InspectAntigravityHelpers("", nil); err != nil || len(states) != 0 {
		t.Fatalf("empty configDir = %+v, %v; want nil, nil", states, err)
	}
	missingDir := t.TempDir()
	if states, err := InspectAntigravityHelpers(missingDir, nil); err != nil || len(states) != 0 {
		t.Fatalf("missing helper dir = %+v, %v; want empty, nil", states, err)
	}

	obstructed := t.TempDir()
	if err := os.WriteFile(filepath.Join(obstructed, antigravityHelperDirName), []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := InspectAntigravityHelpers(obstructed, nil); err == nil {
		t.Fatal("non-directory antigravity-helpers did not report an error")
	}

	configDir := t.TempDir()
	helperDir := filepath.Join(configDir, antigravityHelperDirName)
	if err := os.MkdirAll(helperDir, 0o700); err != nil {
		t.Fatal(err)
	}

	// Non-canonical entries, conv files, lock/temp files, subdirectories, dead processes, and
	// reused PIDs with stale StartMS must be skipped without error.
	for _, name := range []string{sessionsLock, ".tmp-1", "conv-deadbeef.json", "01-100.json", "0-100.json", "10-0.json", "10-100.json.bak"} {
		if err := os.WriteFile(filepath.Join(helperDir, name), []byte("{}"), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Mkdir(filepath.Join(helperDir, "subdir"), 0o700); err != nil {
		t.Fatal(err)
	}

	procs := map[int]proc.Snapshot{
		100: {PID: 100, StartMS: 1000}, // live helper
		101: {PID: 101, StartMS: 1001}, // dead helper -> stopped
		102: {PID: 102, StartMS: 1002}, // live helper for old session -> stopped
		103: {PID: 103, StartMS: 1003}, // live helper with empty current session -> stopped
		104: {PID: 104, StartMS: 1004}, // arm_requested for current session -> arm_requested
		105: {PID: 105, StartMS: 1005}, // arm_requested for old session -> none
		106: {PID: 106, StartMS: 1006}, // failed latch -> failed
		107: {PID: 107, StartMS: 1007}, // no helper -> none
		108: {PID: 108, StartMS: 1008}, // invalid JSON -> unreadable
		109: {PID: 109, StartMS: 1009}, // directory in record's place -> unreadable
		110: {PID: 110, StartMS: 1010}, // unknown helper status -> unrecognized
		500: {PID: 500, StartMS: 5000}, // live helper PID for agy 100
		502: {PID: 502, StartMS: 5002}, // live helper PID for agy 102's previous session
		503: {PID: 503, StartMS: 5003}, // live helper PID for agy 103
	}
	lookup := func(pid int) (proc.Snapshot, bool) {
		snap, ok := procs[pid]
		return snap, ok
	}

	writeRec := func(pid int, startMS int64, st antigravityProcState) {
		t.Helper()
		if err := writeAntigravityJSON(helperDir, antigravityProcFile(helperDir, pid, startMS), st); err != nil {
			t.Fatal(err)
		}
	}
	// Ended agy process and PID-reused stale record must both be skipped.
	writeRec(99, 999, antigravityProcState{CurrentSessionID: "conv-dead", Helper: &antigravityHelperRecord{Status: "failed"}})
	writeRec(100, 999, antigravityProcState{CurrentSessionID: "conv-reused", Helper: &antigravityHelperRecord{Status: "failed"}})

	writeRec(110, 1010, antigravityProcState{CurrentSessionID: "conv-110", Helper: &antigravityHelperRecord{Status: "mystery"}})
	writeRec(107, 1007, antigravityProcState{CurrentSessionID: "conv-107"})
	writeRec(106, 1006, antigravityProcState{CurrentSessionID: "conv-106", Helper: &antigravityHelperRecord{Status: "failed"}})
	writeRec(105, 1005, antigravityProcState{CurrentSessionID: "conv-105-new", Helper: &antigravityHelperRecord{Status: "arm_requested", SessionID: "conv-105-old"}})
	writeRec(104, 1004, antigravityProcState{CurrentSessionID: "conv-104", Helper: &antigravityHelperRecord{Status: "arm_requested", SessionID: "conv-104"}})
	writeRec(103, 1003, antigravityProcState{Helper: &antigravityHelperRecord{Status: "live", PID: 503, StartMS: 5003}})
	writeRec(102, 1002, antigravityProcState{CurrentSessionID: "conv-102-new", Helper: &antigravityHelperRecord{Status: "live", PID: 502, StartMS: 5002, SessionID: "conv-102-old"}})
	writeRec(101, 1001, antigravityProcState{CurrentSessionID: "conv-101", Helper: &antigravityHelperRecord{Status: "live", PID: 501, StartMS: 5001, SessionID: "conv-101"}})
	writeRec(100, 1000, antigravityProcState{CurrentSessionID: "conv-100", Helper: &antigravityHelperRecord{Status: "live", PID: 500, StartMS: 5000, SessionID: "conv-100", AttemptID: "PRIVATE"}})
	if err := os.WriteFile(antigravityProcFile(helperDir, 108, 1008), []byte("{not-json"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.Mkdir(antigravityProcFile(helperDir, 109, 1009), 0o700); err != nil {
		t.Fatal(err)
	}

	got, err := InspectAntigravityHelpers(configDir, lookup)
	if err != nil {
		t.Fatalf("InspectAntigravityHelpers error: %v", err)
	}
	want := []AntigravityHelperState{
		{AgyPID: 100, Status: "live", HelperPID: 500, WaiterStatus: "none"},
		{AgyPID: 101, Status: "stopped", WaiterStatus: "none"},
		{AgyPID: 102, Status: "stopped", WaiterStatus: "none"},
		{AgyPID: 103, Status: "stopped", WaiterStatus: "none"},
		{AgyPID: 104, Status: "arm_requested", WaiterStatus: "none"},
		{AgyPID: 105, Status: "none", WaiterStatus: "none"},
		{AgyPID: 106, Status: "failed", WaiterStatus: "none"},
		{AgyPID: 107, Status: "none", WaiterStatus: "none"},
		{AgyPID: 108, Status: "unreadable", WaiterStatus: "unreadable"},
		{AgyPID: 109, Status: "unreadable", WaiterStatus: "unreadable"},
		{AgyPID: 110, Status: "unrecognized", WaiterStatus: "none"},
	}
	if !slices.Equal(got, want) {
		t.Fatalf("InspectAntigravityHelpers =\n%+v\nwant:\n%+v", got, want)
	}

	// Default nil lookup uses lookupAntigravityProc.
	origLookup := lookupAntigravityProc
	t.Cleanup(func() { lookupAntigravityProc = origLookup })
	lookupAntigravityProc = func(pid int) (proc.Snapshot, bool) {
		if pid == 106 {
			return proc.Snapshot{PID: 106, StartMS: 1006}, true
		}
		return proc.Snapshot{}, false
	}
	gotDefault, err := InspectAntigravityHelpers(configDir, nil)
	if err != nil || !slices.Equal(gotDefault, []AntigravityHelperState{{AgyPID: 106, Status: "failed", WaiterStatus: "none"}}) {
		t.Fatalf("default lookup = %+v, %v", gotDefault, err)
	}
}

func TestAntigravityMCPWakeStopLifecycleOwnershipAndDoctorState(t *testing.T) {
	if AntigravityMCPWakeEnabled("") {
		t.Fatal("empty configDir reported MCP wake enabled")
	}
	configDir, _, getenv := agyTestEnv(t)
	if AntigravityMCPWakeEnabled(configDir) {
		t.Fatal("missing marker reported MCP wake enabled")
	}
	for _, val := range []string{"on\n", "default\n", "off\n"} {
		if err := os.WriteFile(AntigravityWakePath(configDir), []byte(val), 0o600); err != nil {
			t.Fatal(err)
		}
		if AntigravityMCPWakeEnabled(configDir) {
			t.Fatalf("%q reported MCP wake enabled", val)
		}
	}
	for _, val := range []string{"default-mcp\n", "mcp\n"} {
		if err := os.WriteFile(AntigravityWakePath(configDir), []byte(val), 0o600); err != nil {
			t.Fatal(err)
		}
		if !AntigravityMCPWakeEnabled(configDir) || AntigravityWakeEnabled(configDir) {
			t.Fatalf("%q must enable MCP wake and disable detached helper wake", val)
		}
	}

	// PublishAntigravityWaiter, ClaimAntigravityWaitWake and ClearAntigravityWaiter contracts.
	if _, err := PublishAntigravityWaiter("", AntigravityWaiterOwner{}, nil); err == nil {
		t.Fatal("invalid waiter owner succeeded")
	}
	if _, err := ClaimAntigravityWaitWake(t.Context(), "", AntigravityWaiterOwner{}, "s", 1, 1, nil); err == nil {
		t.Fatal("invalid wake claim succeeded")
	}
	if err := ClearAntigravityWaiter("", AntigravityWaiterOwner{}); err != nil {
		t.Fatalf("empty ClearAntigravityWaiter = %v", err)
	}

	obstructed := t.TempDir()
	if err := os.WriteFile(filepath.Join(obstructed, antigravityHelperDirName), []byte("file"), 0o600); err != nil {
		t.Fatal(err)
	}
	ownerBase := AntigravityWaiterOwner{AgyPID: 200, AgyStartMS: 2000, MCPPID: 300, MCPStartMS: 3000, SessionID: "conv-a", WaitID: "w1"}
	if _, err := PublishAntigravityWaiter(obstructed, ownerBase, nil); err == nil {
		t.Fatal("obstructed helper dir allowed PublishAntigravityWaiter")
	}
	if _, err := ClaimAntigravityWaitWake(t.Context(), obstructed, ownerBase, "s", 1, 1, nil); err == nil {
		t.Fatal("obstructed helper dir allowed ClaimAntigravityWaitWake")
	}
	if err := ClearAntigravityWaiter(t.TempDir(), ownerBase); err != nil {
		t.Fatalf("ClearAntigravityWaiter on missing dir = %v", err)
	}

	procs := map[int]proc.Snapshot{
		200: {PID: 200, StartMS: 2000},
		201: {PID: 201, StartMS: 2001},
		202: {PID: 202, StartMS: 2002},
		203: {PID: 203, StartMS: 2003},
		204: {PID: 204, StartMS: 2004},
		205: {PID: 205, StartMS: 2005},
		206: {PID: 206, StartMS: 2006},
		207: {PID: 207, StartMS: 2007},
		208: {PID: 208, StartMS: 2008},
		209: {PID: 209, StartMS: 2009},
		210: {PID: 210, StartMS: 2010},
		211: {PID: 211, StartMS: 2011},
		212: {PID: 212, StartMS: 2012},
		213: {PID: 213, StartMS: 2013},
		214: {PID: 214, StartMS: 2014},
		215: {PID: 215, StartMS: 2015},
		216: {PID: 216, StartMS: 2016},
		300: {PID: 300, StartMS: 3000},
		301: {PID: 301, StartMS: 3001},
		302: {PID: 302, StartMS: 3002},
		310: {PID: 310, StartMS: 3010},
		311: {PID: 311, StartMS: 3011},
		312: {PID: 312, StartMS: 3012},
		313: {PID: 313, StartMS: 3013},
		314: {PID: 314, StartMS: 3014},
		316: {PID: 316, StartMS: 3016},
	}
	origLookup := lookupAntigravityProc
	t.Cleanup(func() { lookupAntigravityProc = origLookup })
	lookupAntigravityProc = func(pid int) (proc.Snapshot, bool) {
		snap, ok := procs[pid]
		return snap, ok
	}

	// Publish from MCP #1 (default nil lookup) succeeds; second live MCP #2 under --server sees duplicate.
	already, err := PublishAntigravityWaiter(configDir, ownerBase, nil)
	if err != nil || already {
		t.Fatalf("first PublishAntigravityWaiter = %v, %v", already, err)
	}
	ownerOther := AntigravityWaiterOwner{AgyPID: 201, AgyStartMS: 2001, MCPPID: 301, MCPStartMS: 3001, SessionID: "conv-a", WaitID: "w2"}
	already, err = PublishAntigravityWaiter(configDir, ownerOther, lookupAntigravityProc)
	if err != nil || !already {
		t.Fatalf("second live MCP PublishAntigravityWaiter = %v, %v; want already=true", already, err)
	}
	// A different conversation on the same agy process must not displace CurrentSessionID or Waiter.
	ownerNonRoot := AntigravityWaiterOwner{AgyPID: 200, AgyStartMS: 2000, MCPPID: 303, MCPStartMS: 3003, SessionID: "conv-sub", WaitID: "ws1"}
	already, err = PublishAntigravityWaiter(configDir, ownerNonRoot, lookupAntigravityProc)
	if err != nil || !already {
		t.Fatalf("non-root PublishAntigravityWaiter = %v, %v; want already=true", already, err)
	}
	stAfterNonRoot, _ := readAntigravityProcFile(antigravityProcFile(filepath.Join(configDir, antigravityHelperDirName), 200, 2000))
	if stAfterNonRoot.CurrentSessionID != "conv-a" || len(stAfterNonRoot.SupersededSessionIDs) != 0 || stAfterNonRoot.Waiter == nil || stAfterNonRoot.Waiter.WaitID != "w1" {
		t.Fatalf("non-root waiter mutated proc state: %+v", stAfterNonRoot)
	}
	// Another MCP process cannot claim a wake while ownerBase holds the live wait.
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, ownerOther, "st1", 5, 5, nil); err != nil || claimed {
		t.Fatalf("non-owner ClaimAntigravityWaitWake = %v, %v; want false, nil", claimed, err)
	}
	// Owner claims wake for (st1, 5) atomically; duplicate claim for same or older cursor is refused.
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, ownerBase, "st1", 5, 5, lookupAntigravityProc); err != nil || !claimed {
		t.Fatalf("owner ClaimAntigravityWaitWake = %v, %v; want true, nil", claimed, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, ownerBase, "st1", 5, 6, lookupAntigravityProc); err != nil || claimed {
		t.Fatalf("duplicate ClaimAntigravityWaitWake = %v, %v; want false, nil", claimed, err)
	}
	// Re-publish without AgyPID (e.g. daemon MCP under --server), verify ClearAntigravityWaiter checks WaitID.
	ownerConvOnly := AntigravityWaiterOwner{MCPPID: 302, MCPStartMS: 3002, SessionID: "conv-b", WaitID: "wb1"}
	if already, err := PublishAntigravityWaiter(configDir, ownerConvOnly, lookupAntigravityProc); err != nil || already {
		t.Fatalf("conv-only PublishAntigravityWaiter = %v, %v", already, err)
	}
	if err := ClearAntigravityWaiter(configDir, AntigravityWaiterOwner{MCPPID: 302, MCPStartMS: 3002, SessionID: "conv-b", WaitID: "wrong"}); err != nil {
		t.Fatalf("mismatched ClearAntigravityWaiter = %v", err)
	}
	convB, ok := ReadAntigravityConvState(configDir, "conv-b")
	if !ok || convB.Waiter == nil || convB.Waiter.WaitID != "wb1" {
		t.Fatalf("mismatched clear altered conv-b waiter: %+v, %v", convB, ok)
	}
	if err := ClearAntigravityWaiter(configDir, ownerConvOnly); err != nil {
		t.Fatalf("matching ClearAntigravityWaiter = %v", err)
	}
	convB, ok = ReadAntigravityConvState(configDir, "conv-b")
	if !ok || convB.Waiter != nil {
		t.Fatalf("matching clear left conv-b waiter: %+v, %v", convB, ok)
	}

	// Lock timeout errors on Publish/Claim/Clear when helper lock is held.
	m := antigravityHelpersMemory(configDir)
	unlockHeld, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		t.Fatal(err)
	}
	if _, err := PublishAntigravityWaiter(configDir, ownerBase, lookupAntigravityProc); err == nil {
		t.Fatal("PublishAntigravityWaiter ignored held lock")
	}
	if _, err := ClaimAntigravityWaitWake(t.Context(), configDir, ownerBase, "st1", 9, 9, lookupAntigravityProc); err == nil {
		t.Fatal("ClaimAntigravityWaitWake ignored held lock")
	}
	if err := ClearAntigravityWaiter(configDir, ownerBase); err == nil {
		t.Fatal("ClearAntigravityWaiter ignored held lock")
	}
	unlockHeld()

	// Write failure on Publish/Claim/Clear via createAntigravityTemp error.
	origCreate := createAntigravityTemp
	createAntigravityTemp = func(string, string) (*os.File, error) { return nil, errors.New("disk full") }
	if _, err := PublishAntigravityWaiter(configDir, ownerBase, lookupAntigravityProc); err == nil {
		t.Fatal("PublishAntigravityWaiter ignored write failure")
	}
	if _, err := ClaimAntigravityWaitWake(t.Context(), configDir, ownerBase, "st1", 9, 9, lookupAntigravityProc); err == nil {
		t.Fatal("ClaimAntigravityWaitWake ignored write failure")
	}
	createAntigravityTemp = origCreate
	if _, err := PublishAntigravityWaiter(configDir, ownerBase, lookupAntigravityProc); err != nil {
		t.Fatal(err)
	}
	createAntigravityTemp = func(string, string) (*os.File, error) { return nil, errors.New("disk full") }
	if err := ClearAntigravityWaiter(configDir, ownerBase); err == nil {
		t.Fatal("ClearAntigravityWaiter ignored write failure")
	}
	createAntigravityTemp = origCreate
	// Clear when only proc record matches (conv waiter already cleared) still reports proc write failure.
	if err := writeAntigravityJSON(m.dir, antigravityConvFile(m.dir, ownerBase.SessionID), AntigravityConvState{}); err != nil {
		t.Fatal(err)
	}
	createAntigravityTemp = func(string, string) (*os.File, error) { return nil, errors.New("disk full") }
	if err := ClearAntigravityWaiter(configDir, ownerBase); err == nil {
		t.Fatal("ClearAntigravityWaiter ignored proc write failure")
	}
	createAntigravityTemp = origCreate
	if err := ClearAntigravityWaiter(configDir, ownerBase); err != nil {
		t.Fatalf("ClearAntigravityWaiter proc cleanup = %v", err)
	}

	// InspectAntigravityHelpers classifies every waiter status including conv-owned waiters (--server).
	helperDir := m.dir
	writeRec := func(pid int, startMS int64, st antigravityProcState) {
		t.Helper()
		if err := writeAntigravityJSON(helperDir, antigravityProcFile(helperDir, pid, startMS), st); err != nil {
			t.Fatal(err)
		}
	}
	// 200: live waiter on proc record
	writeRec(200, 2000, antigravityProcState{CurrentSessionID: "conv-200", Waiter: &antigravityWaiterRecord{Status: "waiting", PID: 300, StartMS: 3000, SessionID: "conv-200", WaitID: "w"}})
	// 201: live waiter recorded only on conv-*.json (--server cross-process)
	writeRec(201, 2001, antigravityProcState{CurrentSessionID: "conv-201"})
	if err := writeAntigravityJSON(helperDir, antigravityConvFile(helperDir, "conv-201"), AntigravityConvState{Waiter: &antigravityWaiterRecord{Status: "waiting", PID: 301, StartMS: 3001, SessionID: "conv-201", WaitID: "w"}}); err != nil {
		t.Fatal(err)
	}
	// 202: dead waiter -> none
	writeRec(202, 2002, antigravityProcState{CurrentSessionID: "conv-202", Waiter: &antigravityWaiterRecord{Status: "waiting", PID: 999, StartMS: 9999, SessionID: "conv-202"}})
	// 203: ask_requested current session -> ask_requested
	writeRec(203, 2003, antigravityProcState{CurrentSessionID: "conv-203", Waiter: &antigravityWaiterRecord{Status: "ask_requested", SessionID: "conv-203"}})
	// 204: ask_requested old session -> none
	writeRec(204, 2004, antigravityProcState{CurrentSessionID: "conv-204-new", Waiter: &antigravityWaiterRecord{Status: "ask_requested", SessionID: "conv-204-old"}})
	// 205: not_waiting current session -> not_waiting
	writeRec(205, 2005, antigravityProcState{CurrentSessionID: "conv-205", Waiter: &antigravityWaiterRecord{Status: "not_waiting", SessionID: "conv-205"}})
	// 206: not_waiting old session -> none
	writeRec(206, 2006, antigravityProcState{CurrentSessionID: "conv-206-new", Waiter: &antigravityWaiterRecord{Status: "not_waiting", SessionID: "conv-206-old"}})
	// 207: unrecognized waiter status -> unrecognized
	writeRec(207, 2007, antigravityProcState{CurrentSessionID: "conv-207", Waiter: &antigravityWaiterRecord{Status: "mystery"}})
	// 208: zero-PID waiting record -> none (covers waiterAlive PID<=0 guard)
	writeRec(208, 2008, antigravityProcState{CurrentSessionID: "conv-208", Waiter: &antigravityWaiterRecord{Status: "waiting", SessionID: "conv-208"}})
	// 209: woken record (after in-turn immediate wake) -> none (not unrecognized)
	writeRec(209, 2009, antigravityProcState{CurrentSessionID: "conv-209", Waiter: &antigravityWaiterRecord{Status: "woken", SessionID: "conv-209"}})

	gotStates, err := InspectAntigravityHelpers(configDir, lookupAntigravityProc)
	if err != nil {
		t.Fatalf("InspectAntigravityHelpers = %v", err)
	}
	wantWaiters := []AntigravityHelperState{
		{AgyPID: 200, Status: "none", WaiterStatus: "waiting", WaiterPID: 300},
		{AgyPID: 201, Status: "none", WaiterStatus: "waiting", WaiterPID: 301},
		{AgyPID: 202, Status: "none", WaiterStatus: "none"},
		{AgyPID: 203, Status: "none", WaiterStatus: "ask_requested"},
		{AgyPID: 204, Status: "none", WaiterStatus: "none"},
		{AgyPID: 205, Status: "none", WaiterStatus: "not_waiting"},
		{AgyPID: 206, Status: "none", WaiterStatus: "none"},
		{AgyPID: 207, Status: "none", WaiterStatus: "unrecognized"},
		{AgyPID: 208, Status: "none", WaiterStatus: "none"},
		{AgyPID: 209, Status: "none", WaiterStatus: "none"},
	}
	if !slices.Equal(gotStates, wantWaiters) {
		t.Fatalf("InspectAntigravityHelpers waiter states =\n%+v\nwant:\n%+v", gotStates, wantWaiters)
	}

	// Stop hook in mcp mode: never requests detached helper, skips non-interactive, asks once when
	// no waiter is running, latches not_waiting if ignored, and stays quiet when waiter is live.
	origArgs, origTerm := clientArgs, clientTerminal
	t.Cleanup(func() { clientArgs, clientTerminal = origArgs, origTerm })
	clientArgs = func(int, int64) ([]string, error) { return []string{"agy", "-i", "hi"}, nil }
	clientTerminal = func(int, int64) (bool, error) { return true, nil }

	runStop := func(pid int, startMS int64, sessionID string, execNum int) Output {
		t.Helper()
		return (Runner{
			ClientName: "antigravity",
			EventName:  "Stop",
			Stdin: agyJSON(t, map[string]any{
				"conversationId":     sessionID,
				"fullyIdle":          true,
				"terminationReason":  "NO_TOOL_CALL",
				"executionNum":       execNum,
				"continuationActive": false,
			}),
			Getenv: getenv,
			Ancestor: func() (proc.Ancestor, error) {
				return proc.Ancestor{PID: pid, StartMS: startMS, Name: "agy"}, nil
			},
			after:     never,
			logAfter:  never,
			lockClock: stands,
		}).Run()
	}

	// Active waiter (via conv-*.json for pid 201) -> Stop allows without asking.
	if out := runStop(201, 2001, "conv-201", 0); string(out.Stdout) != "{}\n" {
		t.Fatalf("live waiter Stop output = %q, want {}", out.Stdout)
	}

	// Headless -p -> Stop does not ask.
	clientArgs = func(int, int64) ([]string, error) { return []string{"agy", "-p", "hi"}, nil }
	if out := runStop(202, 2002, "conv-202", 0); string(out.Stdout) != "{}\n" {
		t.Fatalf("headless Stop output = %q, want {}", out.Stdout)
	}

	// Interactive with no waiter -> Stop asks once for wait_for_attention (NOT detached helper),
	// asking for a short confirmation rather than empty output.
	clientArgs = func(int, int64) ([]string, error) { return []string{"agy", "-i", "hi"}, nil }
	askOut := runStop(202, 2002, "conv-202", 0)
	if !strings.Contains(string(askOut.Stdout), `"decision":"continue"`) ||
		!strings.Contains(string(askOut.Stdout), AntigravityWaitTool) ||
		strings.Contains(string(askOut.Stdout), "watch --client antigravity --wake") ||
		strings.Contains(string(askOut.Stdout), "without adding extra text") {
		t.Fatalf("mcp Stop ask output = %q", askOut.Stdout)
	}

	// Model ignored the ask -> next Stop latches not_waiting and allows.
	if out := runStop(202, 2002, "conv-202", 1); string(out.Stdout) != "{}\n" {
		t.Fatalf("ignored ask Stop output = %q, want {}", out.Stdout)
	}
	st202 := readAntigravityProcState(helperDir, 202, 2002)
	if st202.Waiter == nil || st202.Waiter.Status != "not_waiting" {
		t.Fatalf("expected not_waiting latch, got %+v", st202.Waiter)
	}

	// Subsequent idle Stop stays quiet once latched not_waiting.
	if out := runStop(202, 2002, "conv-202", 0); string(out.Stdout) != "{}\n" {
		t.Fatalf("latched Stop output = %q, want {}", out.Stdout)
	}

	// Mail already waiting at first Stop (executionNum 0): Stop asks -> model calls wait_for_attention
	// -> immediate wake marks waiter "woken" (preserved by defer ClearAntigravityWaiter) -> model
	// handles the mail and reaches Stop at executionNum 1 -> Stop asks again to re-arm the wait.
	askFirst := runStop(210, 2010, "conv-210", 0)
	if !strings.Contains(string(askFirst.Stdout), `"decision":"continue"`) || !strings.Contains(string(askFirst.Stdout), AntigravityWaitTool) {
		t.Fatalf("first Stop on conv-210 = %q", askFirst.Stdout)
	}
	owner210 := AntigravityWaiterOwner{AgyPID: 210, AgyStartMS: 2010, MCPPID: 310, MCPStartMS: 3010, SessionID: "conv-210", WaitID: "w210"}
	if already, err := PublishAntigravityWaiter(configDir, owner210, lookupAntigravityProc); err != nil || already {
		t.Fatalf("PublishAntigravityWaiter conv-210 = %v, %v", already, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, owner210, "st-210", 3, 3, lookupAntigravityProc); err != nil || !claimed {
		t.Fatalf("ClaimAntigravityWaitWake conv-210 = %v, %v", claimed, err)
	}
	// defer ClearAntigravityWaiter after immediate wake must preserve the "woken" marker.
	if err := ClearAntigravityWaiter(configDir, owner210); err != nil {
		t.Fatalf("ClearAntigravityWaiter conv-210 = %v", err)
	}
	askRearm := runStop(210, 2010, "conv-210", 1)
	if !strings.Contains(string(askRearm.Stdout), `"decision":"continue"`) || !strings.Contains(string(askRearm.Stdout), AntigravityWaitTool) {
		t.Fatalf("Stop at executionNum=1 after immediate wake = %q, want re-arm continue", askRearm.Stdout)
	}
	if conv210, ok := ReadAntigravityConvState(configDir, "conv-210"); !ok || conv210.Waiter != nil {
		t.Fatalf("conv-210 woken marker should clear on re-arm ask: %+v, %v", conv210, ok)
	}
	// If the model ignores the re-arm ask, executionNum 2 latches not_waiting instead of looping.
	if out := runStop(210, 2010, "conv-210", 2); string(out.Stdout) != "{}\n" {
		t.Fatalf("ignored re-arm Stop = %q, want {}", out.Stdout)
	}
	if st210 := readAntigravityProcState(helperDir, 210, 2010); st210.Waiter == nil || st210.Waiter.Status != "not_waiting" {
		t.Fatalf("expected not_waiting latch after ignored re-arm, got %+v", st210.Waiter)
	}

	// Non-wake exit (e.g. error/timeout) clears Waiter to nil instead of "woken", so executionNum 1
	// does NOT re-ask and cannot loop on a broken MCP call.
	_ = runStop(211, 2011, "conv-211", 0)
	owner211 := AntigravityWaiterOwner{AgyPID: 211, AgyStartMS: 2011, MCPPID: 311, MCPStartMS: 3011, SessionID: "conv-211", WaitID: "w211"}
	if _, err := PublishAntigravityWaiter(configDir, owner211, lookupAntigravityProc); err != nil {
		t.Fatalf("PublishAntigravityWaiter conv-211 = %v", err)
	}
	if err := ClearAntigravityWaiter(configDir, owner211); err != nil {
		t.Fatalf("ClearAntigravityWaiter conv-211 = %v", err)
	}
	if out := runStop(211, 2011, "conv-211", 1); string(out.Stdout) != "{}\n" {
		t.Fatalf("Stop at executionNum=1 after non-wake exit = %q, want {}", out.Stdout)
	}

	// Under `agy --server`, hooks write ask_requested to the TUI proc file while the daemon MCP
	// process (AgyPID == 0) publishes waiting only to conv-*.json. When Stop observes the live
	// conv waiter, it clears stale procState.Waiter so a later daemon exit does not falsely latch
	// not_waiting.
	askSrv := runStop(212, 2012, "conv-212", 0)
	if !strings.Contains(string(askSrv.Stdout), `"decision":"continue"`) || !strings.Contains(string(askSrv.Stdout), AntigravityWaitTool) {
		t.Fatalf("first Stop on conv-212 = %q", askSrv.Stdout)
	}
	owner212 := AntigravityWaiterOwner{MCPPID: 312, MCPStartMS: 3012, SessionID: "conv-212", WaitID: "w212"}
	if already, err := PublishAntigravityWaiter(configDir, owner212, lookupAntigravityProc); err != nil || already {
		t.Fatalf("PublishAntigravityWaiter conv-212 = %v, %v", already, err)
	}
	if out := runStop(212, 2012, "conv-212", 1); string(out.Stdout) != "{}\n" {
		t.Fatalf("ARMED Stop on conv-212 = %q, want {}", out.Stdout)
	}
	if st212 := readAntigravityProcState(helperDir, 212, 2012); st212.Waiter != nil {
		t.Fatalf("expected stale procState.Waiter cleared while conv waiter is live, got %+v", st212.Waiter)
	}
	if err := ClearAntigravityWaiter(configDir, owner212); err != nil {
		t.Fatalf("ClearAntigravityWaiter conv-212 = %v", err)
	}
	// After the daemon waiter later exits, the next idle turn (executionNum 0) asks cleanly instead
	// of latching not_waiting from the old ask_requested record.
	askSrvAgain := runStop(212, 2012, "conv-212", 0)
	if !strings.Contains(string(askSrvAgain.Stdout), `"decision":"continue"`) || !strings.Contains(string(askSrvAgain.Stdout), AntigravityWaitTool) {
		t.Fatalf("post-exit Stop on conv-212 = %q, want fresh continue ask", askSrvAgain.Stdout)
	}

	// Under `agy --server`, an immediate in-turn wake marks conv-*.json "woken" while the TUI
	// proc file still holds ask_requested. Stop at executionNum 1 must re-arm instead of latching
	// not_waiting, and a subsequent ignored ask still latches not_waiting.
	askSrvImm := runStop(213, 2013, "conv-213", 0)
	if !strings.Contains(string(askSrvImm.Stdout), `"decision":"continue"`) {
		t.Fatalf("first Stop on conv-213 = %q", askSrvImm.Stdout)
	}
	owner213 := AntigravityWaiterOwner{MCPPID: 313, MCPStartMS: 3013, SessionID: "conv-213", WaitID: "w213"}
	if already, err := PublishAntigravityWaiter(configDir, owner213, lookupAntigravityProc); err != nil || already {
		t.Fatalf("PublishAntigravityWaiter conv-213 = %v, %v", already, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, owner213, "st-213", 4, 4, lookupAntigravityProc); err != nil || !claimed {
		t.Fatalf("ClaimAntigravityWaitWake conv-213 = %v, %v", claimed, err)
	}
	if err := ClearAntigravityWaiter(configDir, owner213); err != nil {
		t.Fatalf("ClearAntigravityWaiter conv-213 = %v", err)
	}
	askSrvRearm := runStop(213, 2013, "conv-213", 1)
	if !strings.Contains(string(askSrvRearm.Stdout), `"decision":"continue"`) || !strings.Contains(string(askSrvRearm.Stdout), AntigravityWaitTool) {
		t.Fatalf("Stop at executionNum=1 after --server immediate wake = %q, want re-arm continue", askSrvRearm.Stdout)
	}
	if out := runStop(213, 2013, "conv-213", 2); string(out.Stdout) != "{}\n" {
		t.Fatalf("ignored re-arm Stop on conv-213 = %q, want {}", out.Stdout)
	}
	if st213 := readAntigravityProcState(helperDir, 213, 2013); st213.Waiter == nil || st213.Waiter.Status != "not_waiting" {
		t.Fatalf("expected not_waiting latch on conv-213 after ignored re-arm, got %+v", st213.Waiter)
	}

	runRawStop := func(pid int, startMS int64, stdin io.Reader) Output {
		t.Helper()
		return (Runner{
			ClientName: "antigravity",
			EventName:  "Stop",
			Stdin:      stdin,
			Getenv:     getenv,
			Ancestor: func() (proc.Ancestor, error) {
				return proc.Ancestor{PID: pid, StartMS: startMS, Name: "agy"}, nil
			},
			after:     never,
			logAfter:  never,
			lockClock: stands,
		}).Run()
	}

	// Real agy 1.6.4 capture (#924): executionNum 0 (continuationActive: false) asks -> background
	// wait_for_attention wakes immediately inside that Stop-continued turn -> second Stop arrives
	// with executionNum 1 and continuationActive: true -> Stop re-arms once, and an ignored re-arm
	// latches not_waiting with no third ask.
	rawStop0, err := os.ReadFile(filepath.Join("testdata", "antigravity", "stop_1.6.4.json"))
	if err != nil {
		t.Fatal(err)
	}
	rawStop1, err := os.ReadFile(filepath.Join("testdata", "antigravity", "stop_continuation_1.6.4.json"))
	if err != nil {
		t.Fatal(err)
	}
	const capturedConv = "21f3aaea-c98d-45f8-94ec-8b6eb57f8dd2"
	ask164First := runRawStop(214, 2014, strings.NewReader(string(rawStop0)))
	if !strings.Contains(string(ask164First.Stdout), `"decision":"continue"`) || !strings.Contains(string(ask164First.Stdout), AntigravityWaitTool) {
		t.Fatalf("first 1.6.4 Stop = %q", ask164First.Stdout)
	}
	owner214 := AntigravityWaiterOwner{AgyPID: 214, AgyStartMS: 2014, MCPPID: 314, MCPStartMS: 3014, SessionID: capturedConv, WaitID: "w214"}
	if already, err := PublishAntigravityWaiter(configDir, owner214, lookupAntigravityProc); err != nil || already {
		t.Fatalf("PublishAntigravityWaiter 214 = %v, %v", already, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, owner214, "st-214", 5, 5, lookupAntigravityProc); err != nil || !claimed {
		t.Fatalf("ClaimAntigravityWaitWake 214 = %v, %v", claimed, err)
	}
	if err := ClearAntigravityWaiter(configDir, owner214); err != nil {
		t.Fatalf("ClearAntigravityWaiter 214 = %v", err)
	}
	ask164Second := runRawStop(214, 2014, strings.NewReader(string(rawStop1)))
	if !strings.Contains(string(ask164Second.Stdout), `"decision":"continue"`) || !strings.Contains(string(ask164Second.Stdout), AntigravityWaitTool) {
		t.Fatalf("second 1.6.4 Stop (continuationActive=true after wake) = %q, want re-arm continue", ask164Second.Stdout)
	}
	if conv214, ok := ReadAntigravityConvState(configDir, capturedConv); !ok || conv214.Waiter != nil {
		t.Fatalf("captured conv woken marker should clear on re-arm ask: %+v, %v", conv214, ok)
	}
	// Ignored re-arm with continuationActive: true latches not_waiting and never asks a third time.
	if out := runRawStop(214, 2014, agyJSON(t, map[string]any{
		"conversationId":     capturedConv,
		"fullyIdle":          true,
		"terminationReason":  "NO_TOOL_CALL",
		"executionNum":       2,
		"continuationActive": true,
	})); string(out.Stdout) != "{}\n" {
		t.Fatalf("ignored 1.6.4 re-arm Stop = %q, want {}", out.Stdout)
	}
	if st214 := readAntigravityProcState(helperDir, 214, 2014); st214.Waiter == nil || st214.Waiter.Status != "not_waiting" {
		t.Fatalf("expected not_waiting latch on 214 after ignored re-arm, got %+v", st214.Waiter)
	}
	if out := runRawStop(214, 2014, strings.NewReader(string(rawStop0))); string(out.Stdout) != "{}\n" {
		t.Fatalf("latched 1.6.4 Stop = %q, want {}", out.Stdout)
	}

	// executionNum 0 with continuationActive: true and no woken marker must NOT ask.
	if out := runRawStop(215, 2015, agyJSON(t, map[string]any{
		"conversationId":     "conv-215",
		"fullyIdle":          true,
		"terminationReason":  "NO_TOOL_CALL",
		"executionNum":       0,
		"continuationActive": true,
	})); string(out.Stdout) != "{}\n" {
		t.Fatalf("executionNum=0 continuationActive=true without woken = %q, want {}", out.Stdout)
	}

	// If replacing conv-*.json fails while consuming "woken" (after procState wrote ask_requested),
	// Stop must suppress askContinue (fail open per D3) so a persistent conv write error never loops.
	if out := runStop(216, 2016, "conv-216", 0); !strings.Contains(string(out.Stdout), `"decision":"continue"`) {
		t.Fatalf("first Stop on conv-216 = %q", out.Stdout)
	}
	owner216 := AntigravityWaiterOwner{AgyPID: 216, AgyStartMS: 2016, MCPPID: 316, MCPStartMS: 3016, SessionID: "conv-216", WaitID: "w216"}
	if already, err := PublishAntigravityWaiter(configDir, owner216, lookupAntigravityProc); err != nil || already {
		t.Fatalf("PublishAntigravityWaiter conv-216 = %v, %v", already, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, owner216, "st-216", 6, 6, lookupAntigravityProc); err != nil || !claimed {
		t.Fatalf("ClaimAntigravityWaitWake conv-216 = %v, %v", claimed, err)
	}
	if err := ClearAntigravityWaiter(configDir, owner216); err != nil {
		t.Fatalf("ClearAntigravityWaiter conv-216 = %v", err)
	}
	origRename := renameAntigravityStateFile
	renameAntigravityStateFile = func(src, dst string) error {
		if strings.HasPrefix(filepath.Base(dst), "conv-") {
			return errors.New("conv write failure")
		}
		return os.Rename(src, dst)
	}
	stop216 := func() io.Reader {
		return agyJSON(t, map[string]any{
			"conversationId":     "conv-216",
			"fullyIdle":          true,
			"terminationReason":  "NO_TOOL_CALL",
			"executionNum":       1,
			"continuationActive": true,
		})
	}
	if out := runRawStop(216, 2016, stop216()); string(out.Stdout) != "{}\n" {
		renameAntigravityStateFile = origRename
		t.Fatalf("first failing-conv Stop on conv-216 = %q, want {}", out.Stdout)
	}
	if out := runRawStop(216, 2016, stop216()); string(out.Stdout) != "{}\n" {
		renameAntigravityStateFile = origRename
		t.Fatalf("second failing-conv Stop on conv-216 = %q, want {}", out.Stdout)
	}
	renameAntigravityStateFile = origRename
	failuresRaw, err := os.ReadFile(filepath.Join(configDir, "hook-failures.log"))
	if err != nil || strings.Count(string(failuresRaw), `"event":"Stop","stage":"antigravity"`) != 2 {
		t.Fatalf("expected 2 Stop failures recorded in hook-failures.log, got %q (err=%v)", failuresRaw, err)
	}
}

func TestPublishAntigravityWaiterRollsBackOnSecondWriteFailure(t *testing.T) {
	configDir := t.TempDir()
	helperDir := filepath.Join(configDir, antigravityHelperDirName)
	procs := map[int]proc.Snapshot{
		200: {PID: 200, StartMS: 2000},
		201: {PID: 201, StartMS: 2001},
		300: {PID: 300, StartMS: 3000},
	}
	lookup := func(pid int) (proc.Snapshot, bool) {
		snap, ok := procs[pid]
		return snap, ok
	}

	// Seed an existing conversation record and publish the running incumbent A.
	ownerA := AntigravityWaiterOwner{
		AgyPID:     200,
		AgyStartMS: 2000,
		MCPPID:     300,
		MCPStartMS: 3000,
		SessionID:  "conv-rb",
		WaitID:     "w-incumbent",
	}
	if already, err := PublishAntigravityWaiter(configDir, ownerA, lookup); err != nil || already {
		t.Fatalf("seed PublishAntigravityWaiter(A) = %v, %v", already, err)
	}
	convPath := antigravityConvFile(helperDir, ownerA.SessionID)
	seededConv, err := readAntigravityConvFile(convPath)
	if err != nil {
		t.Fatalf("read seeded conv: %v", err)
	}
	seededConv.TranscriptPath = "/tmp/conv-rb.jsonl"
	if err := writeAntigravityJSON(helperDir, convPath, seededConv); err != nil {
		t.Fatalf("write seeded conv metadata: %v", err)
	}

	origRename := renameAntigravityStateFile
	t.Cleanup(func() { renameAntigravityStateFile = origRename })

	procErr := errors.New("proc rename failed")
	procTarget := antigravityProcFile(helperDir, ownerA.AgyPID, ownerA.AgyStartMS)
	renameAntigravityStateFile = func(src, dst string) error {
		if dst == procTarget {
			return procErr
		}
		return os.Rename(src, dst)
	}

	// Replacement B writes conv-rb first, then fails the proc rename; conv-rb must roll back to A.
	ownerB := AntigravityWaiterOwner{
		AgyPID:     200,
		AgyStartMS: 2000,
		MCPPID:     300,
		MCPStartMS: 3000,
		SessionID:  "conv-rb",
		WaitID:     "w-replacement",
	}
	if already, err := PublishAntigravityWaiter(configDir, ownerB, lookup); !errors.Is(err, procErr) || already {
		t.Fatalf("PublishAntigravityWaiter(B) = %v, %v; want false, %v", already, err, procErr)
	}
	renameAntigravityStateFile = origRename

	convAfter, ok := ReadAntigravityConvState(configDir, ownerA.SessionID)
	if !ok || convAfter.Waiter == nil || convAfter.Waiter.WaitID != ownerA.WaitID || convAfter.TranscriptPath != "/tmp/conv-rb.jsonl" {
		t.Fatalf("conv-rb after second-write rollback = %+v, ok=%v; want incumbent WaitID=%q and preserved transcript path", convAfter, ok, ownerA.WaitID)
	}
	procAfter := readAntigravityProcState(helperDir, ownerA.AgyPID, ownerA.AgyStartMS)
	if procAfter.Waiter == nil || procAfter.Waiter.WaitID != ownerA.WaitID {
		t.Fatalf("proc state after second-write rollback = %+v; want incumbent WaitID=%q", procAfter.Waiter, ownerA.WaitID)
	}

	// Running incumbent A must still claim the next attention event exactly once.
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, ownerA, "st-rb", 1, 1, lookup); err != nil || !claimed {
		t.Fatalf("incumbent ClaimAntigravityWaitWake #1 = %v, %v; want true, nil", claimed, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), configDir, ownerA, "st-rb", 1, 1, lookup); err != nil || claimed {
		t.Fatalf("incumbent ClaimAntigravityWaitWake #2 = %v, %v; want false, nil", claimed, err)
	}

	// When no prior conv record existed, a second-write failure must remove the newly written conv file.
	procNewTarget := antigravityProcFile(helperDir, 201, 2001)
	renameAntigravityStateFile = func(src, dst string) error {
		if dst == procNewTarget {
			return procErr
		}
		return os.Rename(src, dst)
	}
	ownerNew := AntigravityWaiterOwner{
		AgyPID:     201,
		AgyStartMS: 2001,
		MCPPID:     300,
		MCPStartMS: 3000,
		SessionID:  "conv-rb-new",
		WaitID:     "w-new",
	}
	if already, err := PublishAntigravityWaiter(configDir, ownerNew, lookup); !errors.Is(err, procErr) || already {
		t.Fatalf("PublishAntigravityWaiter(new) = %v, %v; want false, %v", already, err, procErr)
	}
	renameAntigravityStateFile = origRename
	if _, ok := ReadAntigravityConvState(configDir, ownerNew.SessionID); ok {
		t.Fatalf("conv-rb-new should have been removed after second-write failure")
	}

	// If restoring the previous conv record also fails, both errors must be reported explicitly.
	if already, err := PublishAntigravityWaiter(configDir, ownerA, lookup); err != nil || already {
		t.Fatalf("re-seed PublishAntigravityWaiter(A) = %v, %v", already, err)
	}
	restoreErr := errors.New("conv restore rename failed")
	convRenames := 0
	renameAntigravityStateFile = func(src, dst string) error {
		if dst == procTarget {
			return procErr
		}
		if dst == convPath {
			convRenames++
			if convRenames == 2 {
				return restoreErr
			}
		}
		return os.Rename(src, dst)
	}
	_, err = PublishAntigravityWaiter(configDir, ownerB, lookup)
	renameAntigravityStateFile = origRename
	if !errors.Is(err, procErr) || !errors.Is(err, restoreErr) {
		t.Fatalf("PublishAntigravityWaiter(restore fail) err = %v; want both %v and %v", err, procErr, restoreErr)
	}
}

func TestAntigravityWaiterPreservesRecordOnReadFailure(t *testing.T) {
	dir := t.TempDir()
	owner := AntigravityWaiterOwner{
		AgyPID: 200, AgyStartMS: 2000, MCPPID: 300, MCPStartMS: 3000,
		SessionID: "conv-read-failure", WaitID: "incumbent",
	}
	if already, err := PublishAntigravityWaiter(dir, owner, nil); err != nil || already {
		t.Fatalf("publish incumbent = (%v, %v)", already, err)
	}
	helperDir := filepath.Join(dir, antigravityHelperDirName)
	convPath := antigravityConvFile(helperDir, owner.SessionID)
	before, err := os.ReadFile(convPath)
	if err != nil {
		t.Fatal(err)
	}
	origRead := readAntigravityConvBytes
	t.Cleanup(func() { readAntigravityConvBytes = origRead })
	readErr := errors.New("conversation temporarily unreadable")
	readAntigravityConvBytes = func(path string) ([]byte, error) {
		if path == convPath {
			return nil, readErr
		}
		return origRead(path)
	}
	candidate := owner
	candidate.WaitID = "candidate"
	if already, err := PublishAntigravityWaiter(dir, candidate, nil); already || !errors.Is(err, readErr) {
		t.Fatalf("publish candidate = (%v, %v), want read failure", already, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), dir, candidate, "stream", 1, 1, nil); claimed || !errors.Is(err, readErr) {
		t.Fatalf("claim wake = (%v, %v), want read failure", claimed, err)
	}
	after, err := os.ReadFile(convPath)
	if err != nil || !bytes.Equal(after, before) {
		t.Fatalf("read failure changed the incumbent conversation record: %v", err)
	}
	procState := readAntigravityProcState(helperDir, owner.AgyPID, owner.AgyStartMS)
	if !sameWaiterOwner(procState.Waiter, owner) {
		t.Fatalf("read failure changed the incumbent process record: %+v", procState)
	}
}

func TestAntigravityWaiterPreservesUnreadableProcessState(t *testing.T) {
	operations := []struct {
		name string
		run  func(context.Context, string, AntigravityWaiterOwner) (bool, error)
	}{
		{"publish", func(_ context.Context, dir string, owner AntigravityWaiterOwner) (bool, error) {
			owner.WaitID = "candidate"
			return PublishAntigravityWaiter(dir, owner, nil)
		}},
		{"claim", func(ctx context.Context, dir string, owner AntigravityWaiterOwner) (bool, error) {
			return ClaimAntigravityWaitWake(ctx, dir, owner, "stream", 2, 2, nil)
		}},
	}
	for _, operation := range operations {
		for _, failure := range []string{"read", "decode"} {
			t.Run(operation.name+"/"+failure, func(t *testing.T) {
				dir := t.TempDir()
				owner := AntigravityWaiterOwner{
					AgyPID: 200, AgyStartMS: 2000, MCPPID: 300, MCPStartMS: 3000,
					SessionID: "conv-proc-read-failure", WaitID: "incumbent",
				}
				if already, err := PublishAntigravityWaiter(dir, owner, nil); already || err != nil {
					t.Fatalf("publish incumbent = (%v, %v)", already, err)
				}
				helperDir := filepath.Join(dir, antigravityHelperDirName)
				convPath := antigravityConvFile(helperDir, owner.SessionID)
				before, err := os.ReadFile(convPath)
				if err != nil {
					t.Fatal(err)
				}
				procPath := antigravityProcFile(helperDir, owner.AgyPID, owner.AgyStartMS)
				preservedPath := procPath
				if failure == "read" {
					if err := os.Remove(procPath); err != nil {
						t.Fatal(err)
					}
					if err := os.Mkdir(procPath, 0o700); err != nil {
						t.Fatal(err)
					}
					preservedPath = filepath.Join(procPath, "preserve")
				}
				broken := []byte(`{"current_session_id":`)
				if err := os.WriteFile(preservedPath, broken, 0o600); err != nil {
					t.Fatal(err)
				}
				origRename := renameAntigravityStateFile
				t.Cleanup(func() { renameAntigravityStateFile = origRename })
				renameAntigravityStateFile = func(_, target string) error {
					t.Errorf("unexpected state write to %s", target)
					return errors.New("unexpected state write")
				}
				if accepted, err := operation.run(t.Context(), dir, owner); accepted || err == nil {
					t.Fatalf("%s with unreadable process state = (%v, %v), want an error", operation.name, accepted, err)
				}
				if raw, err := os.ReadFile(convPath); err != nil || !bytes.Equal(raw, before) {
					t.Fatalf("incumbent conversation record or wake cursor changed: %v", err)
				}
				if raw, err := os.ReadFile(preservedPath); err != nil || !bytes.Equal(raw, broken) {
					t.Fatalf("unreadable process state changed: %v", err)
				}
			})
		}
	}
}

func TestClaimAntigravityWaitWakeLeavesCanceledOrSupersededAttention(t *testing.T) {
	dir, _, getenv := agyTestEnv(t)
	owner := AntigravityWaiterOwner{
		AgyPID: 200, AgyStartMS: 2000, MCPPID: 300, MCPStartMS: 3000,
		SessionID: "conv-before-clear", WaitID: "incumbent",
	}
	if already, err := PublishAntigravityWaiter(dir, owner, nil); err != nil || already {
		t.Fatalf("publish incumbent = (%v, %v)", already, err)
	}
	convPath := antigravityConvFile(filepath.Join(dir, antigravityHelperDirName), owner.SessionID)
	origRead := readAntigravityConvBytes
	t.Cleanup(func() { readAntigravityConvBytes = origRead })
	ctx, cancel := context.WithCancel(t.Context())
	defer cancel()
	readAntigravityConvBytes = func(path string) ([]byte, error) {
		raw, err := origRead(path)
		if path == convPath {
			cancel() // Claim has acquired the helper lock and read the conversation.
		}
		return raw, err
	}
	if claimed, err := ClaimAntigravityWaitWake(ctx, dir, owner, "stream", 1, 1, nil); claimed || !errors.Is(err, context.Canceled) {
		t.Fatalf("canceled claim = (%v, %v)", claimed, err)
	}
	readAntigravityConvBytes = origRead
	checkIncumbent := func() {
		t.Helper()
		conv, ok := ReadAntigravityConvState(dir, owner.SessionID)
		if !ok || !sameWaiterOwner(conv.Waiter, owner) || conv.LastWokenCursor != 0 || conv.LastWokenStream != "" {
			t.Fatalf("claim altered the incumbent conversation: %+v", conv)
		}
	}
	checkIncumbent()

	// A real root SessionStart changes the process record before the old waiter claims.
	runner := (Runner{Getenv: getenv, Ancestor: func() (proc.Ancestor, error) {
		return proc.Ancestor{PID: owner.AgyPID, StartMS: owner.AgyStartMS, Name: "agy"}, nil
	}}).withHubProfile()
	const newSession = "conv-after-clear"
	runner.antigravityHook(t.Context(), Event{Client: ClientAntigravity, Kind: KindSessionStart, SessionID: newSession}, nil)
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), dir, owner, "stream", 1, 1, nil); claimed || err != nil {
		t.Fatalf("superseded claim = (%v, %v)", claimed, err)
	}
	checkIncumbent()
	owner.SessionID, owner.WaitID = newSession, "new-root"
	if already, err := PublishAntigravityWaiter(dir, owner, nil); err != nil || already {
		t.Fatalf("publish new root = (%v, %v)", already, err)
	}
	if claimed, err := ClaimAntigravityWaitWake(t.Context(), dir, owner, "stream", 1, 1, nil); !claimed || err != nil {
		t.Fatalf("new root claim = (%v, %v), want available attention", claimed, err)
	}
}

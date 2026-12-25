package hook

import (
	"bytes"
	"errors"
	"os"
	"path/filepath"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// asInteractive makes every client process an interactive session on a terminal, as the tests
// that are not about the mode need.
func asInteractive(t *testing.T) {
	t.Helper()
	readAs(t, []string{"client"}, nil, true, nil)
}

// grokProcess is the grok process a hook of Grok's interactive session finds above it.
func grokProcess() (proc.Ancestor, error) {
	return proc.Ancestor{PID: 3700, StartMS: 1794611214330, Name: "grok"}, nil
}

// readAs makes every client process have args and read a terminal, or fail with the errors given.
func readAs(t *testing.T, args []string, argsErr error, terminal bool, terminalErr error) *int {
	t.Helper()
	oldArgs, oldTerminal := clientArgs, clientTerminal
	t.Cleanup(func() { clientArgs, clientTerminal = oldArgs, oldTerminal })
	asked := 0
	clientArgs = func(int, int64) ([]string, error) { return args, argsErr }
	clientTerminal = func(int, int64) (bool, error) {
		asked++
		return terminal, terminalErr
	}
	return &asked
}

func TestAgyModeReadsEveryFlagForm(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want clientMode
	}{
		// The measured runs of agy 1.5.8.
		{[]string{"agy", "-p", "reply with exactly PONG", "--model", "gemini-3.8-flash-low"}, modePrint},
		{[]string{"agy", "--model", "gemini-3.8-flash-low"}, modeInput},
		{[]string{"agy", "-i", "reply with exactly PONG", "--model", "gemini-3.8-flash-low"}, modeInteractive},
		{[]string{"agy", "--dangerously-skip-permissions", "--conversation=988ac0fb-0e27-4a85-9ce0-44b99133be68"}, modeInput},
		// Resume aliases (-r, --resume) introduced in agy 1.5.16.
		{[]string{"agy", "-r", "988ac0fb-0e27-4a85-9ce0-44b99133be68"}, modeInput},
		{[]string{"agy", "--resume=988ac0fb-0e27-4a85-9ce0-44b99133be68"}, modeInput},
		{[]string{"agy", "-r", "988ac0fb-0e27-4a85-9ce0-44b99133be68", "-i", "wake check"}, modeInteractive},
		{[]string{"agy", "--resume", "988ac0fb-0e27-4a85-9ce0-44b99133be68", "-p", "x"}, modePrint},
		{[]string{"agy", "-r"}, modeUnknown},
		// Shared server and Web UI flags added by agy 1.6.4 (measured by parse errors).
		{[]string{"agy", "--hub"}, modeInput},
		{[]string{"agy", "--hub=true"}, modeInput},
		{[]string{"agy", "--hub", "--hub-port", "4400"}, modeInput},
		{[]string{"agy", "--hub=false", "--hub-port=4400"}, modeInput},
		{[]string{"agy", "--hub-port", "-p"}, modeInput},
		{[]string{"agy", "--hub-port"}, modeUnknown},
		{[]string{"agy", "--no-server"}, modeInput},
		{[]string{"agy", "--no-server=false", "-i", "wake check"}, modeInteractive},
		{[]string{"agy", "--server"}, modeInput},
		{[]string{"agy", "--server=true", "-c"}, modeInput},
		{[]string{"agy", "--hub", "-p", "x"}, modePrint},
		{[]string{"agy", "--no-server", "agentview"}, modeCommand},
		// Every spelling of print mode, the delegation bridges' among them.
		{[]string{"agy", "--print", "x"}, modePrint},
		{[]string{"agy", "--prompt=x"}, modePrint},
		{[]string{"agy", "-print=x"}, modePrint},
		{[]string{"agy", "--p=x"}, modePrint},
		{[]string{"agy", "--model", "m", "-p", "x"}, modePrint},
		{[]string{"agy", "-p", "x", "--not-a-flag"}, modePrint},
		// A value is the next argument even when it looks like a flag.
		{[]string{"agy", "--model", "-p"}, modeInput},
		{[]string{"agy", "-i", "-p"}, modeInteractive},
		{[]string{"agy", "--prompt-interactive=fix it", "-c"}, modeInteractive},
		{[]string{"agy", "agy"}, modeCommand},
		// Booleans, with or without a value.
		{[]string{"agy"}, modeInput},
		{[]string{"agy", "-c", "--continue=true", "--sandbox", "--remote-control=false"}, modeInput},
		// Subcommands, the protocol server among them, and what follows --.
		{[]string{"agy", "acp"}, modeCommand},
		{[]string{"agy", "mcp", "list"}, modeCommand},
		{[]string{"agy", "--model", "m", "acp"}, modeCommand},
		{[]string{"agy", "--", "acp"}, modeCommand},
		{[]string{"agy", "-"}, modeCommand},
		{[]string{"agy", "--"}, modeInput},
		// What agy itself refuses, or Iris does not know.
		{[]string{"agy", "--model"}, modeUnknown},
		{[]string{"agy", "---p=x"}, modeUnknown},
		{[]string{"agy", "--=x"}, modeUnknown},
		{[]string{"agy", "-=x"}, modeUnknown},
		{[]string{"agy", "--zz-undefined"}, modeUnknown},
	} {
		if got := agyMode(tc.args); got != tc.want {
			t.Errorf("%q: %d, want %d", tc.args, got, tc.want)
		}
	}
}

func TestGrokModeReadsEveryFlagForm(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want clientMode
	}{
		// The delegation bridge's form and an interactive session that resumed.
		{[]string{"grok", "--verbatim", "-p", "reply PONG"}, modePrint},
		{[]string{"grok", "--resume", "01a1add1-712e-7e22-a2a9-97ad1e9005b9"}, modeInput},
		// Every spelling of print mode.
		{[]string{"grok", "--single", "x"}, modePrint},
		{[]string{"grok", "--single=x"}, modePrint},
		{[]string{"grok", "--prompt-file", "prompt.md"}, modePrint},
		{[]string{"grok", "--prompt-json=[]"}, modePrint},
		{[]string{"grok", "-cp", "x"}, modePrint},
		{[]string{"grok", "-m", "grok-4.7", "-p", "x"}, modePrint},
		{[]string{"grok", "fix the bug", "--single", "x"}, modePrint},
		{[]string{"grok", "-w", "-p", "x"}, modePrint},
		{[]string{"grok", "--resume=s", "--single", "x"}, modePrint},
		// A short option with a value takes the rest of its group, or the next argument.
		{[]string{"grok", "-mp"}, modeInput},
		{[]string{"grok", "-m", "-p"}, modeInput},
		{[]string{"grok", "-s", "4f3c", "-c"}, modeInput},
		// An optional value is taken only from an argument that is not an option.
		{[]string{"grok", "-r"}, modeInput},
		{[]string{"grok", "-r", "abc", "--fullscreen"}, modeInput},
		{[]string{"grok", "-rabc"}, modeInput},
		{[]string{"grok", "-w", "name"}, modeInput},
		{[]string{"grok", "--worktree=name"}, modeInput},
		{[]string{"grok", "--worktree", "--verbatim"}, modeInput},
		{[]string{"grok", "-cvh"}, modeInput},
		// The first positional argument is a subcommand or the session's prompt.
		{[]string{"grok", "agent", "x"}, modeCommand},
		{[]string{"grok", "--model", "m", "mcp", "list"}, modeCommand},
		{[]string{"grok", "fix the bug"}, modeInput},
		{[]string{"grok", "fix", "agent", "serve"}, modeCommand},
		{[]string{"grok", "fix the bug", "--model", "m", "agent"}, modeCommand},
		{[]string{"grok", "fix", "two"}, modeUnknown},
		{[]string{"grok", "-"}, modeInput},
		{[]string{"grok", "--", "-p"}, modeInput},
		// Unified Grok Build 2.0.13, as launched for the captures in testdata/grok/unified-2.0.
		{[]string{"grok", "--trust", "--always-approve", "--no-alt-screen"}, modeInput},
		{[]string{"cursor-agent", "--trust", "--always-approve", "-p", "x"}, modePrint},
		{[]string{"grok", "--no-memory", "--memory-flush", "--system-prompt-file", "p.md"}, modeInput},
		// A 2.0-only subcommand starts no session, so only Grok 1.0's prompt reading reaches a hook.
		{[]string{"grok", "whoami"}, modeInput},
		{[]string{"grok", "--trust", "team"}, modeInput},
		// What Grok itself refuses, or Iris does not know.
		{[]string{"grok", "-m"}, modeUnknown},
		{[]string{"grok", "--model"}, modeUnknown},
		{[]string{"grok", "--zz-undefined"}, modeUnknown},
		{[]string{"grok", "-x"}, modeUnknown},
	} {
		if got := grokMode(tc.args); got != tc.want {
			t.Errorf("%q: %d, want %d", tc.args, got, tc.want)
		}
	}
}

// A session is interactive when its arguments say so, or when they leave it to the input and the
// input is a terminal. Anything else, including what cannot be read, gets no request.
func TestInteractiveReadsTheClientProcess(t *testing.T) {
	anc := proc.Ancestor{PID: 7, StartMS: 8, Name: "agy"}
	denied := errors.New("denied")
	for _, tc := range []struct {
		name        string
		args        []string
		argsErr     error
		terminal    bool
		terminalErr error
		want        bool
		why         string
		reads       int
	}{
		{"arguments refused", nil, denied, true, nil, false, "arguments unreadable", 0},
		{"no arguments", []string{}, nil, true, nil, false, "arguments unreadable", 0},
		{"print mode", []string{"agy", "-p", "x"}, nil, true, nil, false, "print mode", 0},
		{"subcommand", []string{"agy", "acp"}, nil, true, nil, false, "subcommand", 0},
		{"unknown flag", []string{"agy", "--zz"}, nil, true, nil, false, "unknown argument", 0},
		{"prompted", []string{"agy", "-i", "x"}, nil, false, nil, true, "", 0},
		{"input refused", []string{"agy"}, nil, true, denied, false, "input unreadable", 1},
		{"piped input", []string{"agy"}, nil, false, nil, false, "input is not a terminal", 1},
		{"terminal", []string{"agy"}, nil, true, nil, true, "", 1},
	} {
		reads := readAs(t, tc.args, tc.argsErr, tc.terminal, tc.terminalErr)
		ok, why := interactive(anc, agyMode)
		if ok != tc.want || why != tc.why || *reads != tc.reads {
			t.Errorf("%s: %v %q, %d terminal reads", tc.name, ok, why, *reads)
		}
	}
}

// The three Stop payloads of agy 1.5.8, from -p, a piped prompt and -i, are the same apart from
// their identities. Only the process tells them apart: print mode and a piped prompt get no
// request and no record, and an interactive session is asked once.
func TestAntigravityStopAsksOnlyAnInteractiveSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		capture  string
		args     []string
		terminal bool
		ask      bool
		why      string
	}{
		{"stop_print.json", "stop_print.json", []string{"agy", "-p", "reply with exactly PONG", "--model", "gemini-3.8-flash-low"}, false, false, "print mode"},
		{"stop_piped.json", "stop_piped.json", []string{"agy", "--model", "gemini-3.8-flash-low"}, false, false, "input is not a terminal"},
		{"stop_interactive.json", "stop_interactive.json", []string{"agy", "-i", "reply with exactly PONG", "--model", "gemini-3.8-flash-low"}, true, true, ""},
		{"stop_resume_tty", "stop_interactive.json", []string{"agy", "-r", "67c3ad56-e149-4fbb-aaf9-90195aaa42e5"}, true, true, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			configDir, token, getenv := agyTestEnv(t)
			enableAgyWake(t, configDir)
			readAs(t, tc.args, nil, tc.terminal, nil)
			payload, err := os.ReadFile(filepath.Join("testdata", "antigravity", tc.capture))
			if err != nil {
				t.Fatal(err)
			}
			const pid, start = 6019, int64(1794616885310)
			out := (Runner{
				ClientName: "antigravity",
				EventName:  "Stop",
				Stdin:      bytes.NewReader(payload),
				Getenv:     getenv,
				Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{PID: pid, StartMS: start, Name: "agy"}, nil },
				IrisPath:   func() string { return "/usr/local/bin/iris" },
				after:      never,
				logAfter:   never,
				lockClock:  stands,
			}).Run()
			asked := strings.Contains(string(out.Stdout), `"decision":"continue"`)
			state := readAntigravityProcState(antigravityHelpersMemory(configDir).dir, pid, start)
			requested := state.Helper != nil && state.Helper.Status == "arm_requested"
			if asked != tc.ask || requested != tc.ask {
				t.Fatalf("asked %v, requested %v: %s", asked, requested, out.Stdout)
			}
			seen, err := ReadRecentObservations(token, 10)
			if err != nil {
				t.Fatal(err)
			}
			notes := []string{}
			for _, f := range seen {
				notes = append(notes, f.Error)
			}
			want := []string{}
			if tc.why != "" {
				want = []string{wakeNotAsked + tc.why}
			}
			if !slices.Equal(notes, want) {
				t.Fatalf("observed %q, want %q", notes, want)
			}
		})
	}
}

// An idle Stop whose agy process cannot be found is not asked, and the observed log says why.
func TestAntigravityStopWithoutAnAgyProcessSaysWhy(t *testing.T) {
	configDir, token, getenv := agyTestEnv(t)
	enableAgyWake(t, configDir)
	asInteractive(t)
	payload, err := os.ReadFile(filepath.Join("testdata", "antigravity", "stop_interactive.json"))
	if err != nil {
		t.Fatal(err)
	}
	out := (Runner{
		ClientName: "antigravity",
		EventName:  "Stop",
		Stdin:      bytes.NewReader(payload),
		Getenv:     getenv,
		Ancestor:   func() (proc.Ancestor, error) { return proc.Ancestor{}, proc.ErrNotFound },
		IrisPath:   func() string { return "/usr/local/bin/iris" },
		after:      never,
		logAfter:   never,
		lockClock:  stands,
	}).Run()
	if strings.Contains(string(out.Stdout), `"decision":"continue"`) {
		t.Fatalf("asked without an agy process: %s", out.Stdout)
	}
	seen, err := ReadRecentObservations(token, 10)
	if err != nil || len(seen) != 1 || seen[0].Error != wakeNotAsked+"no agy process" {
		t.Fatalf("observed %+v, %v", seen, err)
	}
}

func TestKimiModeReadsEveryFlagForm(t *testing.T) {
	for _, tc := range []struct {
		args []string
		want clientMode
	}{
		// Kimi 2.6.1 rewrites its argv once it names itself, so these leave it to the input.
		{[]string{"kimi-code", "", ""}, modeInput},
		{[]string{"kimi-code", "", "", "", ""}, modeInput},
		// Anything else that is not readable as Kimi's grammar is unknown.
		{[]string{"kimi-code", "", "-p"}, modeUnknown},
		{[]string{"kimi"}, modeInput},
		{[]string{"kimi-code"}, modeInput},
		// Print mode in every spelling.
		{[]string{"kimi", "-p", "reply with exactly PONG"}, modePrint},
		{[]string{"kimi", "--prompt", "x"}, modePrint},
		{[]string{"kimi", "--prompt=x"}, modePrint},
		{[]string{"kimi", "-px"}, modePrint},
		{[]string{"kimi", "-cp", "x"}, modePrint},
		{[]string{"kimi", "-m", "kimi-code/k3.1-pro", "-p", "x"}, modePrint},
		// A value is the next argument even when it looks like an option.
		{[]string{"kimi", "-m", "-p"}, modeInput},
		{[]string{"kimi", "--model", "--prompt"}, modeInput},
		{[]string{"kimi", "-mp"}, modeInput},
		{[]string{"kimi", "--add-dir=/srv", "--plan", "-cy"}, modeInput},
		// An optional session id is taken only from an argument that is not an option.
		{[]string{"kimi", "-S", "session_638c5a91", "--yolo"}, modeInput},
		{[]string{"kimi", "-S", "-p", "x"}, modePrint},
		{[]string{"kimi", "--session=session_638c5a91"}, modeInput},
		{[]string{"kimi", "--session", "session_638c5a91", "--prompt", "x"}, modePrint},
		{[]string{"kimi", "-Ssession_638c5a91"}, modeInput},
		{[]string{"kimi", "--session"}, modeInput},
		// Subcommands, and what follows --.
		{[]string{"kimi", "acp"}, modeCommand},
		{[]string{"kimi", "-m", "m", "web"}, modeCommand},
		{[]string{"kimi", "--", "acp"}, modeCommand},
		{[]string{"kimi", "--"}, modeInput},
		// What Kimi itself refuses, or Iris does not know.
		{[]string{"kimi", "zzword"}, modeUnknown},
		{[]string{"kimi", "--plan=zz"}, modeUnknown},
		{[]string{"kimi", "-m"}, modeUnknown},
		{[]string{"kimi", "--model"}, modeUnknown},
		{[]string{"kimi", "--zz-undefined"}, modeUnknown},
		{[]string{"kimi", "-x"}, modeUnknown},
	} {
		if got := kimiMode(tc.args); got != tc.want {
			t.Errorf("%q: %d, want %d", tc.args, got, tc.want)
		}
	}
}

// Kimi's prompt hook asks only an interactive session. Its own input decides once the argv is
// rewritten, a readable -p never asks, and no request is recorded for a session not asked.
func TestKimiPromptAsksOnlyAnInteractiveSession(t *testing.T) {
	for _, tc := range []struct {
		name     string
		args     []string
		terminal bool
		ask      bool
		why      string
	}{
		{"rewritten, at a terminal", []string{"kimi-code", "", ""}, true, true, ""},
		{"rewritten, not at a terminal", []string{"kimi-code", "", ""}, false, false, "input is not a terminal"},
		{"readable print mode", []string{"kimi", "-p", "x"}, true, false, "print mode"},
		{"protocol server", []string{"kimi", "acp"}, true, false, "subcommand"},
	} {
		t.Run(tc.name, func(t *testing.T) {
			h := newKimiHarness(t)
			h.wake("on")
			h.start(kimiSession)
			readAs(t, tc.args, nil, tc.terminal, nil)
			out := h.prompt(kimiSession)
			if tc.ask {
				asked(t, out)
			} else {
				quiet(t, out)
				if r, _ := h.record(kimiSession); r.ArmRequestedMS != 0 {
					t.Fatalf("a request was recorded: %+v", r)
				}
			}
			seen, err := ReadRecentObservations(h.env("IRIS_TOKEN_FILE"), 10)
			if err != nil {
				t.Fatal(err)
			}
			notes := []string{}
			for _, f := range seen {
				notes = append(notes, f.Error)
			}
			want := []string{}
			if tc.why != "" {
				want = []string{wakeNotAsked + tc.why}
			}
			if !slices.Equal(notes, want) {
				t.Fatalf("observed %q, want %q", notes, want)
			}
		})
	}
	h := newKimiHarness(t)
	h.wake("on")
	h.start(kimiSession)
	h.anc = proc.Ancestor{}
	quiet(t, h.prompt(kimiSession))
	seen, err := ReadRecentObservations(h.env("IRIS_TOKEN_FILE"), 10)
	if err != nil || len(seen) != 1 || seen[0].Error != wakeNotAsked+"no kimi process" {
		t.Fatalf("observed %+v, %v", seen, err)
	}
}

func TestGrokStopAsksOnlyAnInteractiveSession(t *testing.T) {
	const printStop = "Stop-print.json"
	const tuiStop = "Stop-interactive.json"
	const prompt = "Reply with exactly PONG. Do not use tools."
	printArgs := []string{"grok", "--no-subagents", "--model", "grok-4.7-build-fast", "--max-turns", "2", "--permission-mode", "auto", "--verbatim", "-p", prompt}
	tuiArgs := []string{"grok", "--no-subagents", "--model", "grok-4.7-build-fast", prompt}
	for _, tc := range []struct {
		name    string
		fixture string
		process string
		args    []string
		noWake  string
		block   bool
		why     string
	}{
		{"print mode with a terminal", printStop, "grok", printArgs, "", false, "print mode"},
		{"headless agent", printStop, "grok", []string{"grok", "agent", "x"}, "", false, "subcommand"},
		{"not grok", tuiStop, "node", []string{"node"}, "", false, "no grok process"},
		{"interactive", tuiStop, "grok", tuiArgs, "", true, ""},
		{"print mode with interactive looking argv", printStop, "grok", tuiArgs, "1", false, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			payload, err := os.ReadFile(filepath.Join("testdata", "grok", tc.fixture))
			if err != nil {
				t.Fatal(err)
			}
			readAs(t, tc.args, nil, true, nil)
			env := grokGetenv(t, map[string]string{"IRIS_GROK_NO_WAKE": tc.noWake})
			var calls int
			out := (Runner{
				ClientName: "grok",
				EventName:  "Stop",
				Stdin:      bytes.NewReader(payload),
				Getenv:     env,
				Hub:        &countingHub{fn: func() { calls++ }},
				Find:       func(string) (gitinfo.Repo, error) { return gitinfo.Repo{}, gitinfo.ErrNotRepo },
				Ancestor: func() (proc.Ancestor, error) {
					a, err := grokProcess()
					a.Name = tc.process
					return a, err
				},
				after:     never,
				logAfter:  never,
				lockClock: stands,
			}).Run()
			wantOutput := "{}\n"
			if tc.block {
				wantOutput = string(grokBlock(grokWatchReason).Stdout)
			}
			if calls != 0 || out.Exit != 0 || string(out.Stdout) != wantOutput || len(out.Stderr) != 0 {
				t.Fatalf("Stop made %d hub calls, exited %d, and wrote stdout %q, stderr %q", calls, out.Exit, out.Stdout, out.Stderr)
			}
			seen, err := ReadRecentObservations(env("IRIS_TOKEN_FILE"), 10)
			if err != nil {
				t.Fatal(err)
			}
			notes := []string{}
			for _, f := range seen {
				notes = append(notes, f.Error)
			}
			want := []string{}
			if tc.why != "" {
				want = []string{wakeNotAsked + tc.why}
			}
			if !slices.Equal(notes, want) {
				t.Fatalf("observed %q, want %q", notes, want)
			}
		})
	}
}

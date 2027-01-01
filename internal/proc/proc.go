// Package proc identifies the process that launched a hook.
// The walk records the nearest non-shell ancestor and stops at the first
// client process: continuing past that client bound the wrong session.
package proc

import (
	"errors"
	"os"
	"os/exec"
	"path"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"
	"time"
)

// ErrNotFound means the walk ran out of ancestors before it found one.
var ErrNotFound = errors.New("no ancestor process")

// ErrExecutableDeleted means a live process's executable was unlinked after start and could
// not be opened from its running image.
var ErrExecutableDeleted = errors.New("process executable was deleted")

type grokEvidence uint8

const (
	grokUnchecked grokEvidence = iota
	grokAbsent
	grokMatched
)

// Ancestor is the process a hook records at session start.
// Exe and Launcher are the executable path and a launcher argv entry when the OS provided them.
// Either may be empty: macOS can refuse kern.procargs2, and Windows does not read a command line
// on this walk, so an index.js argument is invisible there.
type Ancestor struct {
	PID      int
	PPID     int
	Name     string
	StartMS  int64 // Unix epoch milliseconds, 0 when the OS does not say
	Exe      string
	Launcher string
	grok     grokEvidence
}

// Snapshot is one process as seen by the walk.
type Snapshot struct {
	PID      int
	PPID     int
	Name     string
	StartMS  int64
	Exe      string
	Launcher string
	grok     grokEvidence
}

// Lookup returns one live process using the same platform evidence as the ancestor walk.
func Lookup(pid int) (Snapshot, bool) { return lookupOS(pid) }

// SelfStartTime reports when the current process started according to the OS, or false when
// unavailable. Hook timings call it lazily on failure so successful hooks do no extra syscall.
func SelfStartTime() (time.Time, bool) { return selfStartTimeOS() }

// Args returns the arguments of the live process (pid, startMS), argv[0] first. The identity is
// checked before and after the read, so a reused pid never lends its arguments. A process can
// rewrite its own arguments; Iris reads them only to tell a client's interactive session from a
// print-mode run (ADR 031).
func Args(pid int, startMS int64) ([]string, error) {
	return identified(pid, startMS, lookupOS, argsOS)
}

// ReadsTerminal reports whether the live process (pid, startMS) takes its input from a terminal.
// Linux and Windows read the process's own standard input; on Windows, its StandardInput is read
// through its PEB and duplicated. macOS offers no cheap view of another process's input, so there
// it reports whether the process itself has a controlling terminal. On macOS that counts a client
// whose input was redirected at a terminal as reading from it (ADR 031).
func ReadsTerminal(pid int, startMS int64) (bool, error) {
	return identified(pid, startMS, lookupOS, readsTerminalOS)
}

// identified reads one fact of the live process (pid, startMS). It checks the identity before and
// after the read, so a pid reused in between does not answer for the process.
func identified[T any](pid int, startMS int64, get func(int) (Snapshot, bool), read func(int) (T, error)) (T, error) {
	var zero T
	same := func() bool {
		s, ok := get(pid)
		return ok && s.StartMS == startMS
	}
	if pid <= 0 || startMS <= 0 || !same() {
		return zero, ErrNotFound
	}
	v, err := read(pid)
	if err != nil {
		return zero, err
	}
	if !same() {
		return zero, ErrNotFound
	}
	return v, nil
}

// Executable resolves the verified regular-file executable of a live process matching (pid, startMS).
func Executable(pid int, startMS int64) (string, error) {
	return executableFrom(pid, startMS, lookupOS, executableOS, os.Stat)
}

func executableFrom(
	pid int,
	startMS int64,
	get func(int) (Snapshot, bool),
	readExe func(int, Snapshot) (string, error),
	stat func(string) (os.FileInfo, error),
) (string, error) {
	img, err := openExecutableFrom(pid, startMS, get, readExe, stat, func(int, int64, string, func(int) (Snapshot, bool)) (*ProcessExecutable, error) {
		return nil, ErrNotFound
	})
	if err != nil {
		return "", err
	}
	return img.Path, nil
}

// OpenExecutable resolves the verified regular-file executable of a live process matching
// (pid, startMS). On Linux, when /proc/<pid>/exe ends in " (deleted)", it opens /proc/<pid>/exe,
// verifies a regular file via fstat, rechecks (pid, startMS), and returns a descriptor-backed
// handle whose Command runs that descriptor via ExtraFiles and /proc/self/fd/3 rather than a
// path on disk. On other platforms a deleted executable path returns ErrExecutableDeleted.
func OpenExecutable(pid int, startMS int64) (*ProcessExecutable, error) {
	return openExecutableFrom(pid, startMS, lookupOS, executableOS, os.Stat, openDeletedExeOS)
}

func openExecutableFrom(
	pid int,
	startMS int64,
	get func(int) (Snapshot, bool),
	readExe func(int, Snapshot) (string, error),
	stat func(string) (os.FileInfo, error),
	openDeleted func(int, int64, string, func(int) (Snapshot, bool)) (*ProcessExecutable, error),
) (*ProcessExecutable, error) {
	if pid <= 0 || startMS <= 0 {
		return nil, ErrNotFound
	}
	snap, ok := get(pid)
	if !ok || snap.StartMS != startMS {
		return nil, ErrNotFound
	}
	exe, err := readExe(pid, snap)
	if err != nil || exe == "" || !filepath.IsAbs(exe) {
		return nil, ErrNotFound
	}
	if strings.HasSuffix(exe, " (deleted)") {
		return openDeleted(pid, startMS, exe, get)
	}
	info, err := stat(exe)
	if err != nil || !info.Mode().IsRegular() {
		return nil, ErrNotFound
	}
	after, ok := get(pid)
	if !ok || after.StartMS != startMS {
		return nil, ErrNotFound
	}
	return &ProcessExecutable{Path: exe}, nil
}

// Detached is a process that StartDetached created. Release forgets it and leaves it running;
// Kill stops it and waits for it. Call either Release or Kill, once.
type Detached struct {
	PID     int
	Release func()
	Kill    func()
}

// StartDetached starts exe with args and env detached from the caller, with its standard streams
// discarded, as a child of the live process (pid, startMS). It refuses, before anything starts,
// when that process no longer matches.
//
// On Windows the process is created under (pid, startMS) instead of the caller, so it takes that
// process's job and token rather than the caller's. A command that agy runs sits in a job that
// ends with the command and forbids breakaway, and on a desktop of its own that ends with it too
// (ADR 028). So when the caller's desktop is not its window station's Default desktop, where agy
// runs, the process is placed there; a desktop that cannot be read that way refuses the start. On
// Unix the caller stays the parent: a new session already separates the process, and (pid,
// startMS) is only checked.
func StartDetached(exe string, args, env []string, pid int, startMS int64) (Detached, error) {
	return startDetachedOS(exe, args, env, pid, startMS)
}

// NoConsole starts cmd without a console. On Windows a console program started by a process
// that has none, such as the detached Antigravity helper, would otherwise get a console window of
// its own on the user's desktop. Without one it runs unseen, and the pipes set on cmd still carry
// its output. On Unix it leaves cmd unchanged.
func NoConsole(cmd *exec.Cmd) { noConsoleOS(cmd) }

// Terminate stops a live process only when its platform identity still matches (pid, startMS).
func Terminate(pid int, startMS int64) error {
	return terminateFrom(pid, startMS, lookupOS, terminateOS)
}

func terminateFrom(
	pid int,
	startMS int64,
	get func(int) (Snapshot, bool),
	kill func(int, int64) error,
) error {
	if pid <= 0 || startMS <= 0 {
		return ErrNotFound
	}
	snap, ok := get(pid)
	if !ok || snap.StartMS != startMS {
		return ErrNotFound
	}
	return kill(pid, startMS)
}

// Nearest returns the ancestor of the current process that Iris records.
func Nearest() (Ancestor, error) { return nearest(os.Getpid(), lookupOS, os.Getenv) }

// NearestWithoutMarkers walks like Nearest but ignores Cursor's marker pair, so an
// unresolved agent without executable evidence stays an unidentified boundary rather than
// borrowing Cursor's markers from an outer terminal.
func NearestWithoutMarkers() (Ancestor, error) { return nearest(os.Getpid(), lookupOS, nil) }
func nearest(self int, get func(int) (Snapshot, bool), getenv func(string) string) (Ancestor, error) {
	s, ok := NearestFrom(self, get, getenv)
	if !ok {
		return Ancestor{}, ErrNotFound
	}
	return Ancestor(s), nil
}

// NearestFrom walks parents of self using get and getenv. Shells are skipped. The first
// recognized client process or unidentified agent boundary wins, so a parent client is never
// chosen over the session that actually spawned the hook. When the chain has no client, the
// nearest non-shell ancestor is returned. The chain ends at a parent that has exited, also if
// another process has its PID by now.
func NearestFrom(self int, get func(int) (Snapshot, bool), getenv func(string) string) (Snapshot, bool) {
	cur, ok := get(self)
	if !ok {
		return Snapshot{}, false
	}
	pid := cur.PPID
	var fallback *Snapshot
	for range 64 {
		if pid <= 1 {
			break
		}
		p, ok := get(pid)
		if !ok || replaced(cur, p) {
			break
		}
		if !isShell(p.Name) {
			if fallback == nil {
				cp := p
				fallback = &cp
			}
			if p.grok == grokUnchecked && grokAlias(p.Name) {
				_, p.grok = evidenceClientResolved(p)
			}
			// A resolved alias is a client. An unresolved agent is still a boundary:
			// walking through it bound the wrong session.
			if _, known := ClientNameOf(p, getenv); known || AgentAlias(p.Name) {
				return p, true
			}
		}
		if p.PPID == pid || p.PPID <= 0 {
			break
		}
		cur, pid = p, p.PPID
	}
	if fallback != nil {
		return *fallback, true
	}
	return Snapshot{}, false
}

func isShell(name string) bool {
	switch baseName(name) {
	case "sh", "bash", "dash", "ash", "zsh", "fish", "ksh", "csh", "tcsh", "cmd", "powershell", "pwsh", "busybox":
		return true
	default:
		return false
	}
}

// grokAlias reports a launch name that unified Grok Build's agent-host answers to besides grok:
// the generic agent, Cursor's former cursor-agent, and agent-host itself. Only executable
// evidence makes such a process Grok.
func grokAlias(name string) bool {
	switch baseName(name) {
	case "agent", "cursor-agent", "agent-host":
		return true
	default:
		return false
	}
}

// AgentAlias reports the generic alias Cursor's launcher and Grok's binary share,
// which unrelated tools can also use. It is a process boundary even when the
// executable does not identify a client.
func AgentAlias(name string) bool { return baseName(name) == "agent" }

// CursorEnvironment reports the marker pair Cursor supplies to a cross-loaded Claude hook.
func CursorEnvironment(getenv func(string) string) bool {
	return getenv != nil && getenv("CURSOR_PROJECT_DIR") != "" && getenv("CURSOR_VERSION") != ""
}

// ClientNameWithEnv also recognizes Cursor's generic agent alias, but only with its marker pair.
func ClientNameWithEnv(name string, getenv func(string) string) (string, bool) {
	return ClientNameOf(Snapshot{Name: name}, getenv)
}

// ClientNameOf resolves a process from its name, executable and launcher argument.
// The generic agent alias is Cursor or Grok only when that evidence says so.
// Cursor's marker pair still applies when the executable does not, and never
// relabels a process the executable already identified.
func ClientNameOf(s Snapshot, getenv func(string) string) (string, bool) {
	// Grok's executable comes first: unified Grok Build answers to cursor-agent too.
	// The evidence is read once, so an unresolved alias pays for one symlink lookup.
	evidence, _ := evidenceClientResolved(s)
	if evidence == "grok" {
		return evidence, true
	}
	if client, ok := ClientName(s.Name); ok {
		return client, true
	}
	if evidence != "" {
		return evidence, true
	}
	if AgentAlias(s.Name) && CursorEnvironment(getenv) {
		return "cursor", true
	}
	return "", false
}

// evidenceClientResolved reads the executable and one launcher argument.
// Positive executable evidence wins. Under a Grok alias, an observed .grok/bin/agent or
// .grok/bin/agent-host, a .grok/downloads/grok-<ver>-<os>-<arch> or agent-host-<ver>-<os>-<arch>
// binary, or a symlink resolving to any of those, is Grok whatever argv says. Under any
// other name, such as a Windows image name, only an unresolved agent-host path counts, so no other
// process pays for a symlink lookup and Grok 1.0's download keeps needing its alias.
// Cursor's index.js launcher counts only when the executable is node or unknown. A bare agent
// is not a client.
func evidenceClientResolved(s Snapshot) (string, grokEvidence) {
	exe := cleanExe(s.Exe)
	ev := s.grok
	if grokAlias(s.Name) {
		if ev == grokUnchecked {
			ev = grokAbsent
			if grokExecutable(exe) {
				ev = grokMatched
			}
		}
		if ev == grokMatched {
			return "grok", ev
		}
	} else if grokHostPath(exe) {
		return "grok", grokMatched
	}
	if cursorExecutable(exe) {
		return "cursor", ev
	}
	if (exe == "" || baseName(exe) == "node") && cursorIndex(s.Launcher) {
		return "cursor", ev
	}
	return "", ev
}

func cleanExe(exe string) string {
	return strings.TrimSuffix(exe, " (deleted)")
}

func cursorExecutable(exe string) bool {
	switch baseName(exe) {
	case "cursor-agent":
		return true
	case "node":
		return underCursorVersions(exe)
	default:
		return false
	}
}

func cursorIndex(p string) bool {
	return cursorVersionParts(p, true)
}

func underCursorVersions(p string) bool {
	return cursorVersionParts(p, false)
}

func pathParts(p string) []string {
	p = path.Clean(strings.ToLower(strings.ReplaceAll(p, "\\", "/")))
	return strings.Split(p, "/")
}

func cursorVersionParts(p string, index bool) bool {
	parts := pathParts(p)
	for i := 0; i+3 < len(parts); i++ {
		if parts[i] == "cursor-agent" && parts[i+1] == "versions" && (!index || (i+4 == len(parts) && parts[i+3] == "index.js")) {
			return true
		}
	}
	return false
}

// evalSymlinks resolves symlinks in an executable path. Tests replace it.
var evalSymlinks = filepath.EvalSymlinks

// grokDownloadBinary names Grok 1.0's grok-<ver>-<os>-<arch> and unified Grok Build 2.0's
// agent-host-<ver>-<os>-<arch>, as installed under .grok/downloads.
var grokDownloadBinary = regexp.MustCompile(`^(grok|agent-host)-[0-9][0-9a-z.-]*-[a-z]+-[a-z0-9_]+$`)

func grokExecutable(exe string) bool {
	if exe == "" {
		return false
	}
	if grokPath(exe) {
		return true
	}
	resolved, err := evalSymlinks(exe)
	if err != nil {
		return false
	}
	// Grok 2.0 installs .grok/bin/agent-host as a copy on some hosts, so a launcher that links
	// to it is Grok as much as one that links to the versioned download.
	return grokPath(resolved)
}

// grokPath matches a Grok executable by its path alone, without resolving symlinks.
func grokPath(exe string) bool {
	return exe != "" && (grokBinAgent(exe) || grokDownloadPath(exe))
}

// grokHostPath matches unified Grok Build's own agent-host binary by its path alone.
func grokHostPath(exe string) bool {
	if !grokPath(exe) {
		return false
	}
	base := baseName(exe)
	return base == "agent-host" || strings.HasPrefix(base, "agent-host-")
}

func grokBinAgent(exe string) bool {
	parts := pathParts(exe)
	n := len(parts)
	if n < 3 || parts[n-3] != ".grok" || parts[n-2] != "bin" {
		return false
	}
	switch strings.TrimSuffix(parts[n-1], ".exe") {
	case "agent", "agent-host":
		return true
	default:
		return false
	}
}

func grokDownloadPath(exe string) bool {
	parts := pathParts(exe)
	n := len(parts)
	if n < 3 || parts[n-3] != ".grok" || parts[n-2] != "downloads" {
		return false
	}
	base := strings.TrimSuffix(parts[n-1], ".exe")
	return grokDownloadBinary.MatchString(base)
}

func launcherArg(args []string) string {
	for _, arg := range args {
		if cursorIndex(arg) {
			return arg
		}
	}
	return ""
}

// resolveVisibleName retitles a generic alias, or Cursor's node, when evidence
// names a client. A process that already carries a client name keeps it.
func resolveVisibleName(name, exe, launcher string) string {
	visible, _ := resolveVisible(name, exe, launcher)
	return visible
}

func resolveVisible(name, exe, launcher string) (string, grokEvidence) {
	client, ev := evidenceClientResolved(Snapshot{Name: name, Exe: exe, Launcher: launcher})
	if client == "grok" {
		return client, ev
	}
	if _, named := ClientName(name); named {
		return name, grokAbsent
	}
	if client == "cursor" {
		return "cursor-agent", ev
	}
	return name, ev
}

// commandIdentity is Linux's view of a process: argv[0] when it has one, otherwise
// the kernel comm, retitled when the executable or a launcher argument resolves an alias.
func commandIdentity(comm, argv0, exe string, args []string) (name, cleaned, launcher string) {
	name, cleaned, launcher, _ = resolveCommandIdentity(comm, argv0, exe, args)
	return name, cleaned, launcher
}

func resolveCommandIdentity(comm, argv0, exe string, args []string) (name, cleaned, launcher string, ev grokEvidence) {
	name = comm
	if argv0 != "" {
		name = argv0
	}
	cleaned = cleanExe(exe)
	launcher = launcherArg(args)
	name, ev = resolveVisible(name, cleaned, launcher)
	return name, cleaned, launcher, ev
}

// promotedProcessName is macOS's view. p_comm stays in place unless argv[0] names a
// client or the executable resolves an alias. An unidentified agent is kept as "agent"
// so the walk does not continue through p_comm "node".
func promotedProcessName(comm, argv0, exe, launcher string) string {
	name, _ := resolvePromotedProcessName(comm, argv0, exe, launcher)
	return name
}

func resolvePromotedProcessName(comm, argv0, exe, launcher string) (string, grokEvidence) {
	subject := argv0
	if subject == "" {
		subject = comm
	}
	// Grok's executable comes first, since unified Grok Build is also launched as cursor-agent.
	client, ev := evidenceClientResolved(Snapshot{Name: subject, Exe: exe, Launcher: launcher})
	if client == "grok" {
		return client, ev
	}
	// A title that is already a client stays that title. Evidence is applied
	// afterwards, so a path that only looks like a client is not reduced to its basename.
	if _, named := ClientName(argv0); named {
		return baseName(argv0), grokAbsent
	}
	if _, named := ClientName(subject); !named && client == "cursor" {
		return "cursor-agent", ev
	}
	if AgentAlias(argv0) {
		return "agent", ev
	}
	return comm, ev
}

// ClientName maps a client process's executable name to Iris's client name.
func ClientName(name string) (string, bool) {
	switch baseName(name) {
	case "claude":
		return "claude", true
	case "codex":
		return "codex", true
	case "copilot":
		return "copilot", true
	case "cursor", "cursor-agent":
		return "cursor", true
	case "agy", "antigravity":
		return "antigravity", true
	case "grok":
		return "grok", true
	case "kimi", "kimi-code":
		return "kimi", true
	default:
		return "", false
	}
}

func baseName(name string) string {
	name = strings.ReplaceAll(name, "\\", "/")
	name = strings.ToLower(path.Base(name))
	name = strings.TrimSuffix(name, ".exe")
	return name
}

// SingleSession recognizes only measured single-session launchers. In particular,
// the Codex app-server and Cursor IDE are deliberately excluded.
func SingleSession(a Ancestor, client string) bool {
	return singleSession(a, client, os.ReadFile)
}

// singleSession reads the command line from /proc, so a Codex process is never
// recognized on Windows or macOS and its session binds by another rung.
func singleSession(a Ancestor, client string, read func(string) ([]byte, error)) bool {
	switch client {
	case "cursor":
		return baseName(a.Name) == "cursor-agent"
	case "antigravity":
		return baseName(a.Name) == "antigravity" || baseName(a.Name) == "agy"
	case "kimi":
		return baseName(a.Name) == "kimi" || baseName(a.Name) == "kimi-code"
	case "codex":
		if baseName(a.Name) != "codex" {
			return false
		}
		raw, err := read("/proc/" + strconv.Itoa(a.PID) + "/cmdline")
		if err != nil {
			return false
		}
		args := strings.Split(string(raw), "\x00")
		// Only an unambiguous command position is positive evidence. A value of
		// --config (or a prompt) containing "exec" must not classify app-server.
		return len(args) > 1 && args[1] == "exec"
	}
	return false
}

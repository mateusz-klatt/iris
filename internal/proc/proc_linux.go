//go:build linux

package proc

import (
	"encoding/binary"
	"os"
	"strconv"
	"strings"
	"sync"
	"time"

	"golang.org/x/sys/unix"
)

func lookupOS(pid int) (Snapshot, bool) {
	if pid <= 0 {
		return Snapshot{}, false
	}
	status, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/status")
	if err != nil {
		return Snapshot{}, false
	}
	ppid, _ := strconv.Atoi(statusValue(status, "PPid:"))
	comm := statusValue(status, "Name:")
	state, start, err := statEvidence(pid)
	if err == nil && (state == "Z" || state == "X" || state == "x") {
		return Snapshot{}, false
	}
	// /proc/<pid>/cmdline and /proc/<pid>/exe are the evidence this OS has.
	// A deleted executable's " (deleted)" suffix is removed for identity only;
	// OpenExecutable still sees the raw link.
	args, _ := argsOS(pid)
	argv0 := ""
	if len(args) > 0 {
		argv0 = args[0]
	}
	exe, _ := os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
	name, exe, launcher, ev := resolveCommandIdentity(comm, argv0, exe, args)
	return Snapshot{PID: pid, PPID: ppid, Name: name, StartMS: start, Exe: exe, Launcher: launcher, grok: ev}, true
}

func selfStartTimeOS() (time.Time, bool) {
	return linuxStartTime(os.ReadFile, unix.ClockGettime, time.Now)
}

func linuxStartTime(read func(string) ([]byte, error), clockGettime func(int32, *unix.Timespec) error, now func() time.Time) (time.Time, bool) {
	raw, err := read("/proc/self/stat")
	if err != nil {
		return time.Time{}, false
	}
	_, _, ticks, err := parseStat(string(raw))
	if err != nil || ticks < 0 {
		return time.Time{}, false
	}
	start := time.Duration(ticks*1000/clkTck(read)) * time.Millisecond
	// Match the boot-relative start ticks against the current uptime. /proc/stat's
	// whole-second boot timestamp is too coarse for startup timings.
	var uptime unix.Timespec
	if err := clockGettime(unix.CLOCK_BOOTTIME, &uptime); err != nil {
		return time.Time{}, false
	}
	age := time.Duration(uptime.Nano()) - start
	if age < 0 {
		return time.Time{}, false
	}
	return now().Round(0).Add(-age), true
}

func executableOS(pid int, _ Snapshot) (string, error) {
	return os.Readlink("/proc/" + strconv.Itoa(pid) + "/exe")
}

func argsOS(pid int) ([]string, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/cmdline")
	if err != nil {
		return nil, err
	}
	return splitArgs(b)
}

// splitArgs splits a NUL-separated argument block, which ends with a NUL. A kernel process or a
// zombie has none.
func splitArgs(b []byte) ([]string, error) {
	if len(b) == 0 {
		return nil, ErrNotFound
	}
	return strings.Split(strings.TrimSuffix(string(b), "\x00"), "\x00"), nil
}

func readsTerminalOS(pid int) (bool, error) {
	target, err := os.Readlink("/proc/" + strconv.Itoa(pid) + "/fd/0")
	if err != nil {
		return false, err
	}
	return terminalPath(target), nil
}

// terminalPath reports whether a descriptor's link names a terminal: a pseudo-terminal, a
// virtual console or serial line, or the console. A pipe, a socket, a file and /dev/null are not.
func terminalPath(target string) bool {
	return strings.HasPrefix(target, "/dev/pts/") || strings.HasPrefix(target, "/dev/tty") || target == "/dev/console"
}

func statusValue(status []byte, key string) string {
	for _, line := range strings.Split(string(status), "\n") {
		if strings.HasPrefix(line, key) {
			return strings.TrimSpace(line[len(key):])
		}
	}
	return ""
}

func statEvidence(pid int) (string, int64, error) {
	b, err := os.ReadFile("/proc/" + strconv.Itoa(pid) + "/stat")
	if err != nil {
		return "", 0, err
	}
	return statEvidenceFrom(string(b), clock)
}

func statEvidenceFrom(stat string, clock func() (int64, int64, error)) (string, int64, error) {
	state, _, ticks, err := parseStat(stat)
	if err != nil {
		return "", 0, err
	}
	boot, clk, err := clock()
	if err != nil {
		return "", 0, err
	}
	return state, (boot*clk + ticks) * 1000 / clk, nil
}

func startFrom(stat string, clock func() (int64, int64, error)) (int64, error) {
	_, start, err := statEvidenceFrom(stat, clock)
	return start, err
}

func parseStat(s string) (state string, ppid int, startTicks int64, err error) {
	end := strings.LastIndex(s, ")")
	if end < 0 || end+2 >= len(s) {
		return "", 0, 0, os.ErrInvalid
	}
	fields := strings.Fields(s[end+2:])
	// Fields after comm: state is 0, ppid is 1, starttime is 19 (proc field 22).
	if len(fields) < 20 {
		return "", 0, 0, os.ErrInvalid
	}
	state = fields[0]
	ppid, err = strconv.Atoi(fields[1])
	if err != nil {
		return "", 0, 0, err
	}
	startTicks, err = strconv.ParseInt(fields[19], 10, 64)
	return state, ppid, startTicks, err
}

var (
	clockOnce sync.Once
	clockBoot int64
	clockTick int64
	clockErr  error
)

func clock() (boot, tick int64, err error) {
	clockOnce.Do(func() {
		clockBoot, clockErr = bootTime(os.ReadFile)
		clockTick = clkTck(os.ReadFile)
	})
	return clockBoot, clockTick, clockErr
}

func bootTime(read func(string) ([]byte, error)) (int64, error) {
	b, err := read("/proc/stat")
	if err != nil {
		return 0, err
	}
	for _, line := range strings.Split(string(b), "\n") {
		if strings.HasPrefix(line, "btime ") {
			return strconv.ParseInt(strings.TrimSpace(line[len("btime "):]), 10, 64)
		}
	}
	return 0, os.ErrNotExist
}

// clkTck reads AT_CLKTCK from the auxiliary vector. Linux exposes /proc
// starttime in these ticks. 100 is the userspace ABI default.
func clkTck(read func(string) ([]byte, error)) int64 {
	const atClkTck = 17
	b, err := read("/proc/self/auxv")
	if err != nil {
		return 100
	}
	word := strconv.IntSize / 8
	for i := 0; i+2*word <= len(b); i += 2 * word {
		key := auxWord(b[i : i+word])
		val := auxWord(b[i+word : i+2*word])
		if key == atClkTck && val > 0 {
			return int64(val)
		}
		if key == 0 {
			break
		}
	}
	return 100
}

func auxWord(b []byte) uint64 {
	if len(b) == 8 {
		return binary.NativeEndian.Uint64(b)
	}
	return uint64(binary.NativeEndian.Uint32(b))
}

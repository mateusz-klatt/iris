//go:build windows

package proc

import (
	"strings"
	"time"
	"unsafe"

	"golang.org/x/sys/windows"
)

// stillActive is STILL_ACTIVE, the exit code Windows reports for a process that has not exited.
const stillActive = 259

func lookupOS(pid int) (Snapshot, bool) {
	if pid <= 0 {
		return Snapshot{}, false
	}
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return Snapshot{}, false
	}
	// This query-only handle owns no pending writes; closing it cannot affect the snapshot.
	defer func() { _ = windows.CloseHandle(h) }()
	// An exited process keeps its process object, start time included, for as long as anyone
	// holds a handle to it, so opening it does not prove it runs. Like a zombie on Linux, it is
	// not running. A process that itself exited with code 259 is indistinguishable from a running
	// one here; Windows documents that limit of the exit code.
	var code uint32
	if windows.GetExitCodeProcess(h, &code) == nil && code != stillActive {
		return Snapshot{}, false
	}

	var info windows.PROCESS_BASIC_INFORMATION
	var n uint32
	// Without a parent the walk stops here, which is the safe outcome of a failed query.
	_ = windows.NtQueryInformationProcess(h, int32(windows.ProcessBasicInformation), unsafe.Pointer(&info), uint32(unsafe.Sizeof(info)), &n)
	// The image path is the executable. The command line is not read on this walk,
	// so an index.js launcher argument is invisible; an agent image with no Cursor
	// or Grok path stays an unidentified boundary.
	image := imageName(h)
	visible, ev := resolveVisible(image, image, "")
	snap := Snapshot{
		PID:  pid,
		PPID: int(info.InheritedFromUniqueProcessId),
		Name: visible,
		Exe:  image,
		grok: ev,
	}
	if started, ok := startTime(h); ok {
		snap.StartMS = started.UnixMilli()
	}
	return snap, true
}

// replaced reports whether p is another process that only has the PID of child's parent. Windows keeps that PID
// in child after the parent has exited, and it gives the PID to a later process. Such a process started after
// child. A start that isn't known proves nothing. Neither does one in the future: the clock was set back since
// then, so the order of the two starts says nothing.
func replaced(child, p Snapshot) bool {
	return child.StartMS > 0 && p.StartMS > child.StartMS && p.StartMS <= time.Now().UnixMilli()
}

func imageName(h windows.Handle) string {
	buf := make([]uint16, 32768)
	size := uint32(len(buf))
	if err := windows.QueryFullProcessImageName(h, 0, &buf[0], &size); err != nil || size == 0 {
		return ""
	}
	return windows.UTF16ToString(buf[:size])
}

func executableOS(_ int, s Snapshot) (string, error) {
	// A resolved alias retitles Name to grok or cursor-agent. The image path
	// stays on Exe, which is what a restart must open. A snapshot that still
	// carries the image only in Name keeps that path.
	if s.Exe != "" {
		return s.Exe, nil
	}
	return s.Name, nil
}

// queryCommandLine is NtQueryInformationProcess for ProcessCommandLineInformation, which fills
// buf with a counted UTF-16 string and its text. Tests replace it.
var queryCommandLine = func(h windows.Handle, buf []byte) error {
	var n uint32
	return windows.NtQueryInformationProcess(h, int32(windows.ProcessCommandLineInformation), unsafe.Pointer(&buf[0]), uint32(len(buf)), &n)
}

// argsOS splits the process's command line by CommandLineToArgvW's rules. A command line holds at
// most 32767 UTF-16 code units, so the buffer fits it with its header.
func argsOS(pid int) ([]string, error) {
	h, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION, false, uint32(pid))
	if err != nil {
		return nil, err
	}
	// This query-only handle owns no pending writes; closing it cannot affect the result.
	defer func() { _ = windows.CloseHandle(h) }()
	buf := make([]byte, 64<<10+int(unsafe.Sizeof(windows.NTUnicodeString{})))
	if err := queryCommandLine(h, buf); err != nil {
		return nil, err
	}
	return splitCommandLine((*windows.NTUnicodeString)(unsafe.Pointer(&buf[0])).String())
}

// splitCommandLine splits a command line by CommandLineToArgvW's rules. A doubled quote is
// refused: runtimes disagree about it, Rust's (Grok's) among them, so the split could hide a flag
// (ADR 031).
func splitCommandLine(line string) ([]string, error) {
	if line == "" || strings.Contains(line, `""`) {
		return nil, ErrNotFound
	}
	return windows.DecomposeCommandLine(line)
}

// The process and handle operations are package-level seams for failures that tests cannot
// otherwise induce in a live child.
var (
	queryBasicInformation = func(h windows.Handle, info *windows.PROCESS_BASIC_INFORMATION) error {
		var n uint32
		return windows.NtQueryInformationProcess(h, int32(windows.ProcessBasicInformation), unsafe.Pointer(info), uint32(unsafe.Sizeof(*info)), &n)
	}
	readProcessMemory = windows.ReadProcessMemory
	duplicateHandle   = windows.DuplicateHandle
	getFileType       = windows.GetFileType
	getConsoleMode    = windows.GetConsoleMode
	processTimes      = windows.GetProcessTimes
)

func selfStartTimeOS() (time.Time, bool) { return startTime(windows.CurrentProcess()) }

// startTime is when the process of h started. A query that fails leaves a zero Filetime, which would read as the
// year 2185.
func startTime(h windows.Handle) (time.Time, bool) {
	var created, exit, kernel, user windows.Filetime
	if err := processTimes(h, &created, &exit, &kernel, &user); err != nil || created == (windows.Filetime{}) {
		return time.Time{}, false
	}
	return time.Unix(0, created.Nanoseconds()), true
}

// readsTerminalOS reports whether pid's own standard input is a console input handle. A null or
// invalid handle is not a terminal. GetConsoleMode on a duplicated console handle may succeed only
// when the caller shares that console; in ADR 031's Windows control the hook of an interactive agy
// got a positive answer. Without a shared console the answer is false, so Iris does not ask
// for wake.
func readsTerminalOS(pid int) (bool, error) {
	process, err := windows.OpenProcess(windows.PROCESS_QUERY_LIMITED_INFORMATION|windows.PROCESS_VM_READ|windows.PROCESS_DUP_HANDLE, false, uint32(pid))
	if err != nil {
		return false, err
	}
	// The process handle and the duplicated input handle own no pending writes.
	defer func() { _ = windows.CloseHandle(process) }()

	var info windows.PROCESS_BASIC_INFORMATION
	if err := queryBasicInformation(process, &info); err != nil {
		return false, err
	}
	// ProcessParameters is an address in the other process. It stays a uintptr: held in a Go
	// pointer type, a value that happened to fall inside this process's heap could make the
	// garbage collector fail fatally.
	var parameters uintptr
	parametersAddress := uintptr(unsafe.Pointer(info.PebBaseAddress)) + unsafe.Offsetof(windows.PEB{}.ProcessParameters)
	if err := readProcessMemory(process, parametersAddress, (*byte)(unsafe.Pointer(&parameters)), unsafe.Sizeof(parameters), nil); err != nil {
		return false, err
	}
	var input windows.Handle
	inputAddress := parameters + unsafe.Offsetof(windows.RTL_USER_PROCESS_PARAMETERS{}.StandardInput)
	if err := readProcessMemory(process, inputAddress, (*byte)(unsafe.Pointer(&input)), unsafe.Sizeof(input), nil); err != nil {
		return false, err
	}
	if input == 0 || input == windows.InvalidHandle {
		return false, nil
	}

	var duplicated windows.Handle
	if err := duplicateHandle(process, input, windows.CurrentProcess(), &duplicated, 0, false, windows.DUPLICATE_SAME_ACCESS); err != nil {
		return false, err
	}
	defer func() { _ = windows.CloseHandle(duplicated) }()
	kind, err := getFileType(duplicated)
	if err != nil || kind != windows.FILE_TYPE_CHAR {
		return false, nil
	}
	var mode uint32
	if err := getConsoleMode(duplicated, &mode); err != nil {
		return false, nil
	}
	return true, nil
}

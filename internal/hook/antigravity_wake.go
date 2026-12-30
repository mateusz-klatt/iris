package hook

import (
	"bytes"
	"cmp"
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path"
	"path/filepath"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

// AntigravityWakeFileName is the local wake marker beside hub.token.
const AntigravityWakeFileName = "antigravity-wake"

// AntigravityWaitTool is the read-only MCP tool used by the opt-in Antigravity background wait mode.
const AntigravityWaitTool = "wait_for_attention"

const (
	antigravityHelperDirName    = "antigravity-helpers"
	antigravityHelperLockBudget = time.Second
	antigravityTempAge          = time.Hour
	maxSupersededSessions       = 16
	antigravityScanPassBudget   = 4 << 20
	antigravityMaxLineBytes     = 64 << 10
)

var (
	createAntigravityTemp      = os.CreateTemp
	syncAntigravityTemp        = func(f *os.File) error { return f.Sync() }
	lookupAntigravityProc      = proc.Lookup
	terminateAntigravityProc   = proc.Terminate
	irisExecutablePath         = os.Executable
	pinnedAntigravityConfigDir = hubclient.PinnedConfigDir
	readAntigravityConvBytes   = readAntigravityStateFile
	readTranscriptChunk        = func(f *os.File, off, limit int64) ([]byte, error) {
		return io.ReadAll(io.NewSectionReader(f, off, limit))
	}
	antigravityScanLimit int64 = antigravityScanPassBudget
	antigravityLineLimit       = antigravityMaxLineBytes
)

// AntigravityWakePath returns the path to the Antigravity wake marker inside configDir.
func AntigravityWakePath(configDir string) string {
	return filepath.Join(configDir, AntigravityWakeFileName)
}

// AntigravityWakeEnabled reports whether Antigravity wake is enabled ("on" or "default").
// Missing, unreadable, "off", "mcp" or "default-mcp" markers report false so the detached helper never runs
// alongside the background MCP waiting tool.
func AntigravityWakeEnabled(configDir string) bool {
	if configDir == "" {
		return false
	}
	raw, err := os.ReadFile(AntigravityWakePath(configDir))
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(raw)) {
	case "on", "default":
		return true
	default:
		return false
	}
}

// AntigravityMCPWakeEnabled reports whether Antigravity's local wake marker selects the
// background MCP waiting tool, by choice ("mcp") or by default ("default-mcp"), instead of the detached wake helper.
func AntigravityMCPWakeEnabled(configDir string) bool {
	if configDir == "" {
		return false
	}
	raw, err := os.ReadFile(AntigravityWakePath(configDir))
	if err != nil {
		return false
	}
	switch strings.TrimSpace(string(raw)) {
	case "mcp", "default-mcp":
		return true
	default:
		return false
	}
}

// AntigravityHelperOwner identifies one detached wake helper instance for a host agy process.
type AntigravityHelperOwner struct {
	AgyPID        int
	AgyStartMS    int64
	HelperPID     int
	HelperStartMS int64
	SessionID     string
	AttemptID     string
}

// AntigravityWaiterOwner identifies one in-flight wait_for_attention MCP tool call for a host
// agy process.
type AntigravityWaiterOwner struct {
	AgyPID     int
	AgyStartMS int64
	MCPPID     int
	MCPStartMS int64
	SessionID  string
	WaitID     string
}

// AntigravityHelperState is the read-only wake helper and MCP waiter status recorded for one
// running agy process. Untrusted fields such as session, attempt or wait IDs are omitted so
// diagnostics cannot echo them.
type AntigravityHelperState struct {
	AgyPID       int
	Status       string // "live", "stopped", "arm_requested", "failed", "none", "unreadable", "unrecognized"
	HelperPID    int    // set only when Status == "live"
	WaiterStatus string // "waiting", "ask_requested", "not_waiting", "none", "unreadable", "unrecognized"
	WaiterPID    int    // set only when WaiterStatus == "waiting"
}

// AntigravityConvState tracks idle state, transcript metadata, and optional cross-process
// MCP waiting-tool ownership for one Antigravity conversation.
type AntigravityConvState struct {
	Idle            bool                     `json:"idle"`
	TranscriptPath  string                   `json:"transcript_path,omitempty"`
	FileID          string                   `json:"file_id,omitempty"`
	IdleOffset      int64                    `json:"idle_offset,omitempty"`
	Waiter          *antigravityWaiterRecord `json:"waiter,omitempty"`
	LastWokenStream string                   `json:"last_woken_stream,omitempty"`
	LastWokenCursor int64                    `json:"last_woken_cursor,omitempty"`
}

// AntigravityScanCursor is the incremental forward transcript cursor for an outstanding wake attempt.
type AntigravityScanCursor struct {
	TranscriptPath string `json:"transcript_path"`
	FileID         string `json:"file_id,omitempty"`
	ScannedOffset  int64  `json:"scanned_offset"`
	SkippingLine   bool   `json:"skipping_line,omitempty"`
}

type antigravityProcState struct {
	CurrentSessionID     string                   `json:"current_session_id,omitempty"`
	SupersededSessionIDs []string                 `json:"superseded_session_ids,omitempty"`
	Helper               *antigravityHelperRecord `json:"helper,omitempty"`
	Waiter               *antigravityWaiterRecord `json:"waiter,omitempty"`
}

type antigravityHelperRecord struct {
	Status    string `json:"status"`
	PID       int    `json:"helper_pid,omitempty"`
	StartMS   int64  `json:"helper_start_ms,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	AttemptID string `json:"attempt_id,omitempty"`
}

type antigravityWaiterRecord struct {
	Status    string `json:"status"`
	PID       int    `json:"mcp_pid,omitempty"`
	StartMS   int64  `json:"mcp_start_ms,omitempty"`
	SessionID string `json:"session_id,omitempty"`
	WaitID    string `json:"wait_id,omitempty"`
}

func antigravityHelpersMemory(configDir string) fileMemory {
	return fileMemory{
		dir:      filepath.Join(configDir, antigravityHelperDirName),
		now:      time.Now,
		restrict: protectPath,
	}
}

func antigravityProcFile(dir string, pid int, startMS int64) string {
	return filepath.Join(dir, fmt.Sprintf("%d-%d.json", pid, startMS))
}

func antigravityConvFile(dir, sessionID string) string {
	sum := sha256.Sum256([]byte("antigravity\x00" + sessionID))
	return filepath.Join(dir, "conv-"+hex.EncodeToString(sum[:16])+".json")
}

func readAntigravityStateFile(path string) ([]byte, error) {
	f, err := openAntigravityStateFile(path)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	return io.ReadAll(f)
}

func readAntigravityProcFile(path string) (antigravityProcState, bool) {
	raw, err := readAntigravityStateFile(path)
	if err != nil {
		return antigravityProcState{}, false
	}
	var st antigravityProcState
	if json.Unmarshal(raw, &st) != nil {
		return antigravityProcState{}, false
	}
	return st, true
}

func readAntigravityProcState(dir string, pid int, startMS int64) antigravityProcState {
	st, _ := readAntigravityProcFile(antigravityProcFile(dir, pid, startMS))
	return st
}

func readAntigravityConvFile(path string) (AntigravityConvState, error) {
	raw, err := readAntigravityConvBytes(path)
	if err != nil {
		return AntigravityConvState{}, err
	}
	var st AntigravityConvState
	if err := json.Unmarshal(raw, &st); err != nil {
		return AntigravityConvState{}, err
	}
	return st, nil
}

// ReadAntigravityConvState reads the hook-recorded idle and transcript state for sessionID.
func ReadAntigravityConvState(configDir, sessionID string) (AntigravityConvState, bool) {
	if configDir == "" || !validGrokSession(sessionID) {
		return AntigravityConvState{}, false
	}
	st, err := readAntigravityConvFile(antigravityConvFile(filepath.Join(configDir, antigravityHelperDirName), sessionID))
	return st, err == nil
}

func writeAntigravityJSON(dir, target string, v any) error {
	return writeAntigravityJSONMode(dir, target, v, time.Time{}, time.Now, true)
}

func writeAntigravityJSONDeadline(dir, target string, v any, deadline time.Time, now func() time.Time) error {
	return writeAntigravityJSONMode(dir, target, v, deadline, now, true)
}

// Hook state files are local atomic snapshots replaced by rename, matching sessionMemory; skipping
// fsync keeps hook writes sub-millisecond so ext4 journal flushes cannot stall antigravity-helpers/.lock.
func writeAntigravityHookJSONDeadline(dir, target string, v any, deadline time.Time, now func() time.Time) error {
	return writeAntigravityJSONMode(dir, target, v, deadline, now, false)
}

func writeAntigravityJSONMode(dir, target string, v any, deadline time.Time, now func() time.Time, syncTemp bool) error {
	// State structs hold only strings, ints and bools, so Marshal cannot fail.
	raw, _ := json.Marshal(v)
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	f, err := createAntigravityTemp(dir, ".tmp-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmp)
		}
	}()
	if deadlineExpired(now, deadline) {
		_ = f.Close()
		return os.ErrDeadlineExceeded
	}
	_, err = f.Write(append(raw, '\n'))
	if err == nil && syncTemp {
		if deadlineExpired(now, deadline) {
			_ = f.Close()
			return os.ErrDeadlineExceeded
		}
		err = syncAntigravityTemp(f)
	}
	if closeErr := f.Close(); err == nil {
		err = closeErr
	}
	if err == nil {
		if deadlineExpired(now, deadline) {
			return os.ErrDeadlineExceeded
		}
		err = protectPath(tmp)
	}
	if err == nil {
		if renameAntigravityStateFile != nil {
			if deadlineExpired(now, deadline) {
				err = os.ErrDeadlineExceeded
			} else {
				err = renameAntigravityStateFile(tmp, target)
			}
		} else {
			err = replaceSessionFileDeadline(tmp, target, deadline, true, now, nil)
		}
	}
	if err == nil {
		cleanup = false
	}
	return err
}

type staleHelperEntry struct {
	path   string
	cutoff time.Time
}

func collectStaleAntigravityEntries(dir string, now time.Time) []staleHelperEntry {
	entries, _ := os.ReadDir(dir)
	stateCutoff := now.Add(-memoryAge)
	tempCutoff := now.Add(-antigravityTempAge)
	var stale []staleHelperEntry
	for _, e := range entries {
		if len(stale) == pruneLimit {
			break
		}
		name := e.Name()
		if name == sessionsLock || e.IsDir() {
			continue
		}
		cutoff := stateCutoff
		if strings.HasPrefix(name, ".tmp-") {
			cutoff = tempCutoff
		}
		if info, err := e.Info(); err == nil && info.ModTime().Before(cutoff) {
			stale = append(stale, staleHelperEntry{path: filepath.Join(dir, name), cutoff: cutoff})
		}
	}
	return stale
}

func removeStaleAntigravityEntries(stale []staleHelperEntry, mono func() time.Time, deadline time.Time) {
	var liveConvs map[string]bool
	for _, s := range stale {
		if deadlineExpired(mono, deadline) {
			return
		}
		if liveConvs == nil && strings.HasPrefix(filepath.Base(s.path), "conv-") {
			// Read references under the helper lock, after SessionStart publishes its binding.
			liveConvs = liveAntigravityConvFiles(filepath.Dir(s.path), mono, deadline)
			if deadlineExpired(mono, deadline) {
				return
			}
		}
		if liveConvs[s.path] {
			continue
		}
		if info, err := lstatSessionFile(s.path); err == nil && info.ModTime().Before(s.cutoff) &&
			!antigravityProcFileAlive(s.path) && !deadlineExpired(mono, deadline) {
			_ = removeSessionFile(s.path)
		}
	}
}

func liveAntigravityConvFiles(dir string, mono func() time.Time, deadline time.Time) map[string]bool {
	entries, _ := os.ReadDir(dir)
	live := make(map[string]bool)
	for _, entry := range entries {
		if deadlineExpired(mono, deadline) {
			break
		}
		path := filepath.Join(dir, entry.Name())
		if entry.Type().IsRegular() && antigravityProcFileAlive(path) {
			state, _ := readAntigravityProcFile(path)
			if state.CurrentSessionID != "" {
				live[antigravityConvFile(dir, state.CurrentSessionID)] = true
			}
			for _, id := range state.SupersededSessionIDs {
				live[antigravityConvFile(dir, id)] = true
			}
		}
	}
	return live
}

func parseAntigravityProcFileName(name string) (pid int, startMS int64, ok bool) {
	if _, err := fmt.Sscanf(name, "%d-%d.json", &pid, &startMS); err != nil ||
		pid <= 0 || startMS <= 0 || fmt.Sprintf("%d-%d.json", pid, startMS) != name {
		return 0, 0, false
	}
	return pid, startMS, true
}

func antigravityProcFileAlive(path string) bool {
	pid, startMS, ok := parseAntigravityProcFileName(filepath.Base(path))
	if !ok {
		return false
	}
	snap, ok := lookupAntigravityProc(pid)
	return ok && snap.StartMS == startMS
}

func readAntigravityHelperDir(dir string) ([]os.DirEntry, error) {
	entries, err := os.ReadDir(dir)
	if err != nil {
		// On Windows, ReadDir on a regular file wraps ERROR_PATH_NOT_FOUND, which matches
		// os.ErrNotExist; Lstat distinguishes a missing directory from a non-directory entry.
		if errors.Is(err, os.ErrNotExist) {
			if _, statErr := os.Lstat(dir); errors.Is(statErr, os.ErrNotExist) {
				return nil, nil
			}
		}
		return nil, err
	}
	return entries, nil
}

func waiterAlive(w *antigravityWaiterRecord, lookup func(int) (proc.Snapshot, bool)) bool {
	if w == nil || w.Status != "waiting" || w.PID <= 0 || w.StartMS <= 0 {
		return false
	}
	snap, ok := lookup(w.PID)
	return ok && snap.StartMS == w.StartMS
}

func classifyAntigravityWaiter(dir string, st antigravityProcState, lookup func(int) (proc.Snapshot, bool)) (string, int) {
	if st.CurrentSessionID != "" {
		if conv, err := readAntigravityConvFile(antigravityConvFile(dir, st.CurrentSessionID)); err == nil &&
			conv.Waiter != nil && conv.Waiter.SessionID == st.CurrentSessionID && waiterAlive(conv.Waiter, lookup) {
			return "waiting", conv.Waiter.PID
		}
	}
	if st.Waiter == nil {
		return "none", 0
	}
	sameSession := st.CurrentSessionID != "" && st.Waiter.SessionID == st.CurrentSessionID
	switch st.Waiter.Status {
	case "waiting":
		if sameSession && waiterAlive(st.Waiter, lookup) {
			return "waiting", st.Waiter.PID
		}
		return "none", 0
	case "ask_requested":
		if sameSession {
			return "ask_requested", 0
		}
		return "none", 0
	case "not_waiting":
		if sameSession {
			return "not_waiting", 0
		}
		return "none", 0
	case "woken":
		return "none", 0
	default:
		return "unrecognized", 0
	}
}

func classifyAntigravityHelper(dir string, pid int, st antigravityProcState, readable bool, lookup func(int) (proc.Snapshot, bool)) AntigravityHelperState {
	if !readable {
		return AntigravityHelperState{AgyPID: pid, Status: "unreadable", WaiterStatus: "unreadable"}
	}
	waiterStatus, waiterPID := classifyAntigravityWaiter(dir, st, lookup)
	res := AntigravityHelperState{AgyPID: pid, WaiterStatus: waiterStatus, WaiterPID: waiterPID}
	if st.Helper == nil {
		res.Status = "none"
		return res
	}
	switch st.Helper.Status {
	case "live":
		if st.CurrentSessionID != "" && st.Helper.SessionID == st.CurrentSessionID && helperAlive(st.Helper, lookup) {
			res.Status = "live"
			res.HelperPID = st.Helper.PID
			return res
		}
		res.Status = "stopped"
		return res
	case "arm_requested":
		if st.CurrentSessionID != "" && st.Helper.SessionID == st.CurrentSessionID {
			res.Status = "arm_requested"
			return res
		}
		res.Status = "none"
		return res
	case "failed":
		res.Status = "failed"
		return res
	default:
		res.Status = "unrecognized"
		return res
	}
}

// InspectAntigravityHelpers inspects recorded Antigravity wake helper state under configDir for
// currently running agy processes, sorted by AgyPID. Ended agy records are skipped. It is
// read-only and never acquires the helper lock.
func InspectAntigravityHelpers(configDir string, lookup func(int) (proc.Snapshot, bool)) ([]AntigravityHelperState, error) {
	if configDir == "" {
		return nil, nil
	}
	if lookup == nil {
		lookup = lookupAntigravityProc
	}
	dir := filepath.Join(configDir, antigravityHelperDirName)
	entries, err := readAntigravityHelperDir(dir)
	if err != nil {
		return nil, err
	}
	var out []AntigravityHelperState
	for _, e := range entries {
		pid, startMS, ok := parseAntigravityProcFileName(e.Name())
		if !ok {
			continue
		}
		snap, alive := lookup(pid)
		if !alive || snap.StartMS != startMS {
			continue
		}
		var st antigravityProcState
		var readable bool
		if e.Type().IsRegular() {
			st, readable = readAntigravityProcFile(filepath.Join(dir, e.Name()))
		}
		out = append(out, classifyAntigravityHelper(dir, pid, st, readable, lookup))
	}
	slices.SortFunc(out, func(a, b AntigravityHelperState) int {
		return cmp.Compare(a.AgyPID, b.AgyPID)
	})
	return out, nil
}

func helperAlive(h *antigravityHelperRecord, lookup func(int) (proc.Snapshot, bool)) bool {
	if h == nil || h.Status != "live" || h.PID <= 0 || h.StartMS <= 0 {
		return false
	}
	snap, ok := lookup(h.PID)
	return ok && snap.StartMS == h.StartMS
}

// ReadAntigravitySession returns the authoritative current_session_id for (agyPID, agyStartMS)
// and whether a live helper already owns that conversation.
func ReadAntigravitySession(configDir string, agyPID int, agyStartMS int64, lookup func(int) (proc.Snapshot, bool)) (string, bool) {
	if configDir == "" || agyPID <= 0 || agyStartMS <= 0 {
		return "", false
	}
	if lookup == nil {
		lookup = lookupAntigravityProc
	}
	dir := filepath.Join(configDir, antigravityHelperDirName)
	st := readAntigravityProcState(dir, agyPID, agyStartMS)
	if st.CurrentSessionID == "" {
		return "", false
	}
	live := st.Helper != nil && st.Helper.SessionID == st.CurrentSessionID && helperAlive(st.Helper, lookup)
	return st.CurrentSessionID, live
}

// PublishAntigravityHelper durably records a newly spawned detached helper under the helper lock
// without ever overwriting an already-live helper for the current conversation.
func PublishAntigravityHelper(configDir string, owner AntigravityHelperOwner, lookup func(int) (proc.Snapshot, bool)) (bool, error) {
	if configDir == "" || owner.AgyPID <= 0 || owner.AgyStartMS <= 0 || owner.HelperPID <= 0 || owner.HelperStartMS <= 0 || !validGrokSession(owner.SessionID) || owner.AttemptID == "" {
		return false, errors.New("invalid antigravity helper owner")
	}
	if lookup == nil {
		lookup = lookupAntigravityProc
	}
	m := antigravityHelpersMemory(configDir)
	if err := m.directory(); err != nil {
		return false, err
	}
	// Helper lifecycle writes keep an acquisition-only lock budget (no post-lock hold deadline).
	unlock, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		return false, err
	}
	var oldPID int
	var oldStart int64
	alreadyLive := false
	err = func() error {
		defer unlock()
		st := readAntigravityProcState(m.dir, owner.AgyPID, owner.AgyStartMS)
		if st.CurrentSessionID != owner.SessionID {
			return errors.New("antigravity session is not active on this process")
		}
		if st.Helper != nil && st.Helper.SessionID == owner.SessionID && helperAlive(st.Helper, lookup) {
			alreadyLive = true
			return nil
		}
		if st.Helper != nil && st.Helper.Status == "live" && st.Helper.SessionID != owner.SessionID && st.Helper.PID > 0 && st.Helper.StartMS > 0 {
			oldPID, oldStart = st.Helper.PID, st.Helper.StartMS
		}
		st.Helper = &antigravityHelperRecord{
			Status:    "live",
			PID:       owner.HelperPID,
			StartMS:   owner.HelperStartMS,
			SessionID: owner.SessionID,
			AttemptID: owner.AttemptID,
		}
		return writeAntigravityJSON(m.dir, antigravityProcFile(m.dir, owner.AgyPID, owner.AgyStartMS), st)
	}()
	if oldPID > 0 {
		_ = terminateAntigravityProc(oldPID, oldStart)
	}
	return alreadyLive, err
}

// FailAntigravityHelper conditionally records failed for (agyPID, agyStartMS) when sessionID is
// the active current_session_id and no live helper owns that current session.
func FailAntigravityHelper(configDir string, agyPID int, agyStartMS int64, sessionID string, lookup func(int) (proc.Snapshot, bool)) error {
	if configDir == "" || agyPID <= 0 || agyStartMS <= 0 || !validGrokSession(sessionID) {
		return errors.New("invalid antigravity helper failure target")
	}
	if lookup == nil {
		lookup = lookupAntigravityProc
	}
	m := antigravityHelpersMemory(configDir)
	if err := m.directory(); err != nil {
		return err
	}
	// Helper lifecycle writes keep an acquisition-only lock budget (no post-lock hold deadline).
	unlock, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		return err
	}
	defer unlock()
	st := readAntigravityProcState(m.dir, agyPID, agyStartMS)
	if st.CurrentSessionID != sessionID {
		return nil
	}
	if st.Helper != nil && st.Helper.SessionID == st.CurrentSessionID && helperAlive(st.Helper, lookup) {
		return nil
	}
	st.Helper = &antigravityHelperRecord{Status: "failed"}
	return writeAntigravityJSON(m.dir, antigravityProcFile(m.dir, agyPID, agyStartMS), st)
}

// VerifyAntigravityHelper reports whether wake remains enabled, the host agy process is alive,
// current_session_id still equals owner.SessionID, and the helper record still names owner.
func VerifyAntigravityHelper(configDir string, owner AntigravityHelperOwner, lookup func(int) (proc.Snapshot, bool)) bool {
	if !AntigravityWakeEnabled(configDir) || owner.AgyPID <= 0 || owner.AgyStartMS <= 0 {
		return false
	}
	if lookup == nil {
		lookup = lookupAntigravityProc
	}
	snap, ok := lookup(owner.AgyPID)
	if !ok || snap.StartMS != owner.AgyStartMS {
		return false
	}
	st := readAntigravityProcState(filepath.Join(configDir, antigravityHelperDirName), owner.AgyPID, owner.AgyStartMS)
	return st.CurrentSessionID == owner.SessionID &&
		st.Helper != nil &&
		st.Helper.Status == "live" &&
		st.Helper.PID == owner.HelperPID &&
		st.Helper.StartMS == owner.HelperStartMS &&
		st.Helper.SessionID == owner.SessionID &&
		st.Helper.AttemptID == owner.AttemptID
}

// CleanupAntigravityHelper removes the helper entry on (agyPID, agyStartMS) only if it still
// carries owner's exact (HelperPID, HelperStartMS, AttemptID).
func CleanupAntigravityHelper(configDir string, owner AntigravityHelperOwner) error {
	if configDir == "" || owner.AgyPID <= 0 || owner.AgyStartMS <= 0 {
		return nil
	}
	m := antigravityHelpersMemory(configDir)
	if _, err := os.Stat(m.dir); err != nil {
		return nil
	}
	// Helper cleanup keeps an acquisition-only lock budget (no post-lock hold deadline).
	unlock, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		return err
	}
	defer unlock()
	st := readAntigravityProcState(m.dir, owner.AgyPID, owner.AgyStartMS)
	if st.Helper == nil || st.Helper.Status != "live" ||
		st.Helper.PID != owner.HelperPID || st.Helper.StartMS != owner.HelperStartMS || st.Helper.AttemptID != owner.AttemptID {
		return nil
	}
	st.Helper = nil
	return writeAntigravityJSON(m.dir, antigravityProcFile(m.dir, owner.AgyPID, owner.AgyStartMS), st)
}

func sameWaiterOwner(w *antigravityWaiterRecord, owner AntigravityWaiterOwner) bool {
	return w != nil && w.Status == "waiting" &&
		w.PID == owner.MCPPID && w.StartMS == owner.MCPStartMS && w.WaitID == owner.WaitID
}

// PublishAntigravityWaiter records an active wait_for_attention MCP tool call for owner.SessionID.
// When another live iris mcp process (such as the second instance under `agy --server`) already
// holds the wait for that conversation, alreadyWaiting is true and the existing waiter stays active.
func PublishAntigravityWaiter(configDir string, owner AntigravityWaiterOwner, lookup func(int) (proc.Snapshot, bool)) (bool, error) {
	if configDir == "" || owner.MCPPID <= 0 || owner.MCPStartMS <= 0 || !validGrokSession(owner.SessionID) || owner.WaitID == "" {
		return false, errors.New("invalid antigravity waiter owner")
	}
	if lookup == nil {
		lookup = lookupAntigravityProc
	}
	m := antigravityHelpersMemory(configDir)
	if err := m.directory(); err != nil {
		return false, err
	}
	unlock, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		return false, err
	}
	defer unlock()

	var procState antigravityProcState
	hasProc := owner.AgyPID > 0 && owner.AgyStartMS > 0
	if hasProc {
		procState = readAntigravityProcState(m.dir, owner.AgyPID, owner.AgyStartMS)
		if procState.CurrentSessionID != "" && procState.CurrentSessionID != owner.SessionID {
			return true, nil
		}
	}
	convPath := antigravityConvFile(m.dir, owner.SessionID)
	conv, convErr := readAntigravityConvFile(convPath)
	hadConv := convErr == nil
	prevConv := conv
	if conv.Waiter != nil && conv.Waiter.SessionID == owner.SessionID &&
		(conv.Waiter.PID != owner.MCPPID || conv.Waiter.StartMS != owner.MCPStartMS) &&
		waiterAlive(conv.Waiter, lookup) {
		return true, nil
	}
	rec := &antigravityWaiterRecord{
		Status:    "waiting",
		PID:       owner.MCPPID,
		StartMS:   owner.MCPStartMS,
		SessionID: owner.SessionID,
		WaitID:    owner.WaitID,
	}
	conv.Waiter = rec
	if err := writeAntigravityJSON(m.dir, convPath, conv); err != nil {
		return false, err
	}
	if hasProc {
		if procState.CurrentSessionID == "" {
			procState.CurrentSessionID = owner.SessionID
		}
		procState.Waiter = rec
		if err := writeAntigravityJSON(m.dir, antigravityProcFile(m.dir, owner.AgyPID, owner.AgyStartMS), procState); err != nil {
			var restoreErr error
			if hadConv {
				restoreErr = writeAntigravityJSON(m.dir, convPath, prevConv)
			} else {
				restoreErr = os.Remove(convPath)
			}
			return false, errors.Join(err, restoreErr)
		}
	}
	return false, nil
}

// ClaimAntigravityWaitWake atomically claims a single wake for (stream, cursor) on owner.SessionID
// under the helper lock so two MCP processes (for example under `agy --server`) cannot both wake
// the same conversation for the same attention identity.
func ClaimAntigravityWaitWake(configDir string, owner AntigravityWaiterOwner, stream string, cursor, highWater int64, lookup func(int) (proc.Snapshot, bool)) (bool, error) {
	if configDir == "" || !validGrokSession(owner.SessionID) || stream == "" || cursor <= 0 {
		return false, errors.New("invalid antigravity wake claim")
	}
	if lookup == nil {
		lookup = lookupAntigravityProc
	}
	m := antigravityHelpersMemory(configDir)
	if err := m.directory(); err != nil {
		return false, err
	}
	unlock, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		return false, err
	}
	defer unlock()

	convPath := antigravityConvFile(m.dir, owner.SessionID)
	conv, _ := readAntigravityConvFile(convPath)
	if conv.Waiter != nil && !sameWaiterOwner(conv.Waiter, owner) && waiterAlive(conv.Waiter, lookup) {
		return false, nil
	}
	if conv.LastWokenStream == stream && conv.LastWokenCursor <= highWater && cursor <= conv.LastWokenCursor {
		return false, nil
	}
	conv.LastWokenStream = stream
	conv.LastWokenCursor = cursor
	wokenRec := &antigravityWaiterRecord{Status: "woken", SessionID: owner.SessionID}
	conv.Waiter = wokenRec
	if err := writeAntigravityJSON(m.dir, convPath, conv); err != nil {
		return false, err
	}
	if owner.AgyPID > 0 && owner.AgyStartMS > 0 {
		st := readAntigravityProcState(m.dir, owner.AgyPID, owner.AgyStartMS)
		if sameWaiterOwner(st.Waiter, owner) {
			st.Waiter = wokenRec
			_ = writeAntigravityJSON(m.dir, antigravityProcFile(m.dir, owner.AgyPID, owner.AgyStartMS), st)
		}
	}
	return true, nil
}

// ClearAntigravityWaiter removes the waiting record for owner only if it still carries owner's
// exact (MCPPID, MCPStartMS, WaitID).
func ClearAntigravityWaiter(configDir string, owner AntigravityWaiterOwner) error {
	return replaceAntigravityWaiter(configDir, owner, nil)
}

// RestoreAntigravityWaiter replaces the waiting record for owner with previous only where it still
// carries owner's exact (MCPPID, MCPStartMS, WaitID). When previous is not a valid waiter for
// owner.SessionID, it clears owner's record instead.
func RestoreAntigravityWaiter(configDir string, owner, previous AntigravityWaiterOwner) error {
	if previous.MCPPID <= 0 || previous.MCPStartMS <= 0 || previous.SessionID != owner.SessionID || previous.WaitID == "" {
		return ClearAntigravityWaiter(configDir, owner)
	}
	return replaceAntigravityWaiter(configDir, owner, &antigravityWaiterRecord{
		Status:    "waiting",
		PID:       previous.MCPPID,
		StartMS:   previous.MCPStartMS,
		SessionID: previous.SessionID,
		WaitID:    previous.WaitID,
	})
}

func replaceAntigravityWaiter(configDir string, owner AntigravityWaiterOwner, replacement *antigravityWaiterRecord) error {
	if configDir == "" || !validGrokSession(owner.SessionID) {
		return nil
	}
	m := antigravityHelpersMemory(configDir)
	if _, err := os.Stat(m.dir); err != nil {
		return nil
	}
	unlock, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		return err
	}
	defer unlock()

	convPath := antigravityConvFile(m.dir, owner.SessionID)
	var firstErr error
	if conv, err := readAntigravityConvFile(convPath); err == nil && sameWaiterOwner(conv.Waiter, owner) {
		conv.Waiter = replacement
		firstErr = writeAntigravityJSON(m.dir, convPath, conv)
	}
	if owner.AgyPID > 0 && owner.AgyStartMS > 0 {
		st := readAntigravityProcState(m.dir, owner.AgyPID, owner.AgyStartMS)
		if sameWaiterOwner(st.Waiter, owner) {
			st.Waiter = replacement
			if werr := writeAntigravityJSON(m.dir, antigravityProcFile(m.dir, owner.AgyPID, owner.AgyStartMS), st); werr != nil && firstErr == nil {
				firstErr = werr
			}
		}
	}
	return firstErr
}

// StopAntigravityWakeHelpers terminates any live recorded Antigravity wake helpers under configDir
// and clears their owned helper entries.
func StopAntigravityWakeHelpers(configDir string) error {
	if configDir == "" {
		return nil
	}
	m := antigravityHelpersMemory(configDir)
	entries, err := readAntigravityHelperDir(m.dir)
	if err != nil {
		return err
	}
	type candidate struct {
		path string
		rec  antigravityHelperRecord
	}
	var targets []candidate
	for _, e := range entries {
		name := e.Name()
		if e.IsDir() || strings.HasPrefix(name, "conv-") || !strings.HasSuffix(name, ".json") {
			continue
		}
		full := filepath.Join(m.dir, name)
		st, ok := readAntigravityProcFile(full)
		if !ok || st.Helper == nil || st.Helper.Status != "live" {
			continue
		}
		targets = append(targets, candidate{path: full, rec: *st.Helper})
	}
	if len(targets) == 0 {
		return nil
	}
	var firstErr error
	for _, t := range targets {
		if err := terminateAntigravityProc(t.rec.PID, t.rec.StartMS); err != nil && !errors.Is(err, proc.ErrNotFound) && firstErr == nil {
			firstErr = err
		}
	}
	// Helper teardown keeps an acquisition-only lock budget (no post-lock hold deadline).
	unlock, err := m.lockAcquire(acquireOnly(antigravityHelperLockBudget))
	if err != nil {
		if firstErr != nil {
			return firstErr
		}
		return err
	}
	defer unlock()
	for _, t := range targets {
		st, ok := readAntigravityProcFile(t.path)
		if !ok || st.Helper == nil || st.Helper.Status != "live" {
			continue
		}
		if st.Helper.PID == t.rec.PID && st.Helper.StartMS == t.rec.StartMS && st.Helper.AttemptID == t.rec.AttemptID {
			st.Helper = nil
			if werr := writeAntigravityJSON(m.dir, t.path, st); werr != nil && firstErr == nil {
				firstErr = werr
			}
		}
	}
	return firstErr
}

func pushSupersededSession(list []string, sessionID string) []string {
	if sessionID == "" {
		return list
	}
	out := make([]string, 0, len(list)+1)
	for _, id := range list {
		if id != sessionID {
			out = append(out, id)
		}
	}
	out = append(out, sessionID)
	if len(out) > maxSupersededSessions {
		out = out[len(out)-maxSupersededSessions:]
	}
	return out
}

func removeSession(list []string, sessionID string) []string {
	if len(list) == 0 {
		return nil
	}
	out := make([]string, 0, len(list))
	for _, id := range list {
		if id != sessionID {
			out = append(out, id)
		}
	}
	if len(out) == 0 {
		return nil
	}
	return out
}

func safeAntigravityIrisPath(p string) bool {
	if p == "" {
		return false
	}
	for i := 0; i < len(p); i++ {
		b := p[i]
		if b < 0x20 || b == 0x7f || b == '"' {
			return false
		}
	}
	return true
}

func isPlainIrisPath(p, goos string) bool {
	for i := 0; i < len(p); i++ {
		b := p[i]
		switch {
		case b >= 'a' && b <= 'z', b >= 'A' && b <= 'Z', b >= '0' && b <= '9':
		case b == '_' || b == '-' || b == '.' || b == '/':
		case goos == "windows" && (b == '\\' || b == ':'):
		default:
			return false
		}
	}
	return true
}

func quoteAntigravityIrisPath(p, goos string) (string, bool) {
	if !safeAntigravityIrisPath(p) {
		return "", false
	}
	if isPlainIrisPath(p, goos) {
		return p, true
	}
	if goos == "windows" {
		return `"` + p + `"`, true
	}
	return "'" + strings.ReplaceAll(p, "'", `'\''`) + "'", true
}

const antigravityMCPWaitReason = "Iris attention wait is not running (this asks once; it cannot force execution): call the `" + AntigravityWaitTool + "` tool on the `iris` MCP server once (it runs in the background and returns when new mail or a freed claim arrives), then reply with a short confirmation (such as `ARMED`)."

func antigravityWakeReason(quotedIris string) string {
	cmd := quotedIris + " watch --client antigravity --wake"
	return "Iris wake helper request (this asks once; it cannot force execution): call `run_command` synchronously (`IsDaemon: false`, `WaitMsBeforeAsync: 5000`, and `BypassSandbox: true` when `BypassSandbox` is available) with `CommandLine` set to `" + cmd + "`, then reply with one short closing sentence."
}

func isIrisBinaryName(p string) bool {
	base := strings.ToLower(path.Base(strings.ReplaceAll(p, "\\", "/")))
	return strings.TrimSuffix(base, ".exe") == "iris"
}

func isAntigravityWakeCommand(cmd, irisPath string) bool {
	tokens, ok := splitWakeCommandTokens(cmd)
	if !ok || len(tokens) != 5 {
		return false
	}
	if tokens[1] != "watch" || tokens[2] != "--client" || tokens[3] != "antigravity" || tokens[4] != "--wake" {
		return false
	}
	return tokens[0] != "" && (tokens[0] == irisPath || isIrisBinaryName(tokens[0]))
}

func splitWakeCommandTokens(cmd string) ([]string, bool) {
	var tokens []string
	var cur strings.Builder
	inToken := false
	for i := 0; i < len(cmd); {
		b := cmd[i]
		switch {
		case b == ' ' || b == '\t':
			if inToken {
				tokens = append(tokens, cur.String())
				cur.Reset()
				inToken = false
			}
			i++
		case b == '\'':
			inToken = true
			i++
			end := strings.IndexByte(cmd[i:], '\'')
			if end < 0 {
				return nil, false
			}
			cur.WriteString(cmd[i : i+end])
			i += end + 1
		case b == '"':
			inToken = true
			i++
			end := strings.IndexByte(cmd[i:], '"')
			if end < 0 {
				return nil, false
			}
			cur.WriteString(cmd[i : i+end])
			i += end + 1
		case b == '\\' && i+1 < len(cmd) && cmd[i+1] == '\'':
			inToken = true
			cur.WriteByte('\'')
			i += 2
		case b < 0x20 || b == 0x7f || strings.IndexByte(";&|><`$()", b) >= 0:
			return nil, false
		default:
			inToken = true
			cur.WriteByte(b)
			i++
		}
	}
	if inToken {
		tokens = append(tokens, cur.String())
	}
	return tokens, true
}

func (r Runner) goos() string {
	if r.GOOS != "" {
		return r.GOOS
	}
	return runtime.GOOS
}

func (r Runner) irisBinaryPath() string {
	if r.IrisPath != nil {
		return r.IrisPath()
	}
	exe, err := irisExecutablePath()
	if err != nil {
		return ""
	}
	return exe
}

func (r Runner) antigravityTokenPath() string {
	token, err := r.tokenPath()
	if err != nil {
		return ""
	}
	return token
}

// tokenPath is this run's token path, read from the run's one profile snapshot, so every file
// beside the token follows the same client.json read as the hub requests do. A run without an
// environment has no profile and no token path.
func (r Runner) tokenPath() (string, error) {
	if r.profile == nil {
		return "", nil
	}
	return r.profile.TokenPath()
}

func (r Runner) antigravityConfigMatchesPinned(configDir string) bool {
	fn := r.PinnedConfigDir
	if fn == nil {
		fn = pinnedAntigravityConfigDir
	}
	pinnedDir, err := fn()
	if err != nil || pinnedDir == "" {
		return false
	}
	ca, cb := filepath.Clean(configDir), filepath.Clean(pinnedDir)
	if r.goos() == "windows" {
		return strings.EqualFold(ca, cb)
	}
	return ca == cb
}

func (r Runner) antigravityAncestor() (proc.Ancestor, bool) {
	r.timings.BeginLocal(hubclient.LocalClientProc)
	defer r.timings.EndLocal(hubclient.LocalClientProc)
	ancestor := r.Ancestor
	if ancestor == nil {
		ancestor = plainAncestor
	}
	a, err := ancestor()
	if err != nil || a.PID <= 0 || a.StartMS <= 0 || !proc.SingleSession(a, "antigravity") {
		return proc.Ancestor{}, false
	}
	return a, true
}

// antigravityHook keeps the wake helper's state and, at a Stop that ends an idle turn, asks the
// model to start the helper. Only an interactive session is asked (ADR 031); for any other, note
// gets the reason, and no request is recorded.
func (r Runner) antigravityHook(ctx context.Context, ev Event, note func(string)) (Output, bool) {
	if ev.Client != ClientAntigravity || ev.ParentSessionID != "" || ev.SessionID == CanarySession || !validGrokSession(ev.SessionID) {
		return Output{}, false
	}
	r.timings.BeginLocal(hubclient.LocalState)
	defer r.timings.EndLocal(hubclient.LocalState)
	tokenPath := r.antigravityTokenPath()
	if tokenPath == "" {
		return Output{}, false
	}
	configDir := filepath.Dir(tokenPath)
	anc, hasAnc := r.antigravityAncestor()
	pinnedMatch := ev.Kind == KindStop && r.antigravityConfigMatchesPinned(configDir)
	wakeOn := pinnedMatch && AntigravityWakeEnabled(configDir)
	mcpWakeOn := pinnedMatch && AntigravityMCPWakeEnabled(configDir)

	var stopFileID string
	var stopFileSize int64
	if ev.Kind == KindStop && ev.TranscriptPath != "" {
		if f, id, sz, err := openRegularTranscript(ev.TranscriptPath); err == nil {
			stopFileID = id
			stopFileSize = sz
			_ = f.Close()
		}
	}

	m := antigravityHelpersMemory(configDir)
	m.timings = r.timings
	writeDeadline := lockDeadlineFromCtx(ctx)
	if err := m.directory(); err != nil {
		return Output{}, false
	}
	var stale []staleHelperEntry
	if ev.Kind == KindSessionStart {
		stale = collectStaleAntigravityEntries(m.dir, r.now())
	}
	// Keep v0.1.15's acquisition-only lock budget. The outer hook deadline bounds the writes.
	unlock, err := m.lockAcquire(acquireOnly(hookLockBudget))
	if err != nil {
		return Output{}, false
	}

	var oldPID int
	var oldStart int64
	var askOut Output
	askContinue := false
	superseded := false
	var persistErr error

	func() {
		defer unlock()
		var procState antigravityProcState
		procDirty := false
		if hasAnc {
			procState = readAntigravityProcState(m.dir, anc.PID, anc.StartMS)
			if ev.Kind == KindSessionStart {
				if procState.CurrentSessionID != ev.SessionID {
					procState.SupersededSessionIDs = pushSupersededSession(procState.SupersededSessionIDs, procState.CurrentSessionID)
					procState.SupersededSessionIDs = removeSession(procState.SupersededSessionIDs, ev.SessionID)
					procState.CurrentSessionID = ev.SessionID
					procDirty = true
				}
			} else if slices.Contains(procState.SupersededSessionIDs, ev.SessionID) {
				superseded = true
				return
			} else if procState.CurrentSessionID != ev.SessionID {
				procState.SupersededSessionIDs = pushSupersededSession(procState.SupersededSessionIDs, procState.CurrentSessionID)
				procState.CurrentSessionID = ev.SessionID
				procDirty = true
			}
		}

		convPath := antigravityConvFile(m.dir, ev.SessionID)
		convState, convReadErr := readAntigravityConvFile(convPath)
		convDirty := false

		switch ev.Kind {
		case KindSessionStart, KindPostInvocation:
			if ev.TranscriptPath != "" && convState.TranscriptPath != ev.TranscriptPath {
				convState.TranscriptPath = ev.TranscriptPath
				convDirty = true
			}
		case KindPreInvocation:
			// A failed read can hide an idle marker; overwrite it before the turn starts.
			convDirty = convReadErr != nil && !sessionPathAbsent(convPath, convReadErr)
			if ev.TranscriptPath != "" && convState.TranscriptPath != ev.TranscriptPath {
				convState.TranscriptPath = ev.TranscriptPath
				convDirty = true
			}
			if convState.Idle || convState.FileID != "" || convState.IdleOffset != 0 {
				convState.Idle = false
				convState.FileID = ""
				convState.IdleOffset = 0
				convDirty = true
			}
		case KindPostTool:
			if hasAnc && ev.ToolName == "run_command" && isAntigravityWakeCommand(ev.Command, r.irisBinaryPath()) {
				if procState.Helper == nil || procState.Helper.SessionID != ev.SessionID || !helperAlive(procState.Helper, lookupAntigravityProc) {
					procState.Helper = &antigravityHelperRecord{Status: "failed"}
					procDirty = true
				}
			}
		case KindStop:
			idleStop := (wakeOn || mcpWakeOn) && ev.AgyStop != nil && ev.AgyStop.FullyIdle && ev.AgyStop.TerminationReason == "NO_TOOL_CALL"
			if idleStop && !hasAnc {
				note(wakeNotAsked + "no agy process")
			}
			if hasAnc && idleStop {
				if wakeOn {
					liveForSession := procState.Helper != nil && procState.Helper.SessionID == ev.SessionID && helperAlive(procState.Helper, lookupAntigravityProc)
					switch {
					case liveForSession:
					case procState.Helper != nil && procState.Helper.Status == "failed":
					case procState.Helper != nil && procState.Helper.Status == "arm_requested" && procState.Helper.SessionID == ev.SessionID:
						procState.Helper = &antigravityHelperRecord{Status: "failed"}
						procDirty = true
					case ev.AgyStop.ExecutionNum == 0 && !ev.AgyStop.ContinuationActive:
						if ok, why := interactive(anc, agyMode); !ok {
							note(wakeNotAsked + why)
						} else if quoted, ok := quoteAntigravityIrisPath(r.irisBinaryPath(), r.goos()); ok {
							if procState.Helper != nil && procState.Helper.Status == "live" && procState.Helper.SessionID != ev.SessionID && procState.Helper.PID > 0 && procState.Helper.StartMS > 0 {
								oldPID, oldStart = procState.Helper.PID, procState.Helper.StartMS
							}
							procState.Helper = &antigravityHelperRecord{
								Status:    "arm_requested",
								SessionID: ev.SessionID,
							}
							procDirty = true
							askContinue = true
							askOut = Output{Stdout: jsonLine(agyDec{Decision: "continue", Reason: antigravityWakeReason(quoted)})}
						}
					}
				} else {
					waitingForSession := (procState.Waiter != nil && procState.Waiter.SessionID == ev.SessionID && waiterAlive(procState.Waiter, lookupAntigravityProc)) ||
						(convState.Waiter != nil && convState.Waiter.SessionID == ev.SessionID && waiterAlive(convState.Waiter, lookupAntigravityProc))
					wokenForSession := (procState.Waiter != nil && procState.Waiter.Status == "woken" && procState.Waiter.SessionID == ev.SessionID) ||
						(convState.Waiter != nil && convState.Waiter.Status == "woken" && convState.Waiter.SessionID == ev.SessionID)
					switch {
					case waitingForSession:
						if procState.Waiter != nil && procState.Waiter.Status != "waiting" && procState.Waiter.SessionID == ev.SessionID {
							procState.Waiter = nil
							procDirty = true
						}
					case procState.Waiter != nil && procState.Waiter.Status == "not_waiting" && procState.Waiter.SessionID == ev.SessionID:
					case !wokenForSession && procState.Waiter != nil && procState.Waiter.Status == "ask_requested" && procState.Waiter.SessionID == ev.SessionID:
						procState.Waiter = &antigravityWaiterRecord{Status: "not_waiting", SessionID: ev.SessionID}
						procDirty = true
					case (ev.AgyStop.ExecutionNum == 0 && !ev.AgyStop.ContinuationActive) || wokenForSession:
						if ok, why := interactive(anc, agyMode); !ok {
							note(wakeNotAsked + why)
						} else {
							procState.Waiter = &antigravityWaiterRecord{
								Status:    "ask_requested",
								SessionID: ev.SessionID,
							}
							procDirty = true
							askContinue = true
							askOut = Output{Stdout: jsonLine(agyDec{Decision: "continue", Reason: antigravityMCPWaitReason})}
						}
					}
				}
			}
			if ev.TranscriptPath != "" {
				convState.TranscriptPath = ev.TranscriptPath
			}
			if !askContinue && ev.AgyStop != nil && ev.AgyStop.FullyIdle {
				convState.Idle = true
				convState.FileID = stopFileID
				convState.IdleOffset = stopFileSize
			} else {
				convState.Idle = false
				convState.FileID = ""
				convState.IdleOffset = 0
			}
			convDirty = true
		}

		if procDirty {
			if err := writeAntigravityHookJSONDeadline(m.dir, antigravityProcFile(m.dir, anc.PID, anc.StartMS), procState, writeDeadline, m.monoClock()); err != nil {
				// The current session and an arm marker live in this file. A failed replace
				// leaves the previous contents in place. Stop must not ask again, and the
				// hook still allows (D3). The failure is recorded once the lock is released,
				// which is what doctor reports as a hook that failed open.
				askContinue = false
				persistErr = err
			}
		}
		wokenConsumed := askContinue && convState.Waiter != nil && convState.Waiter.Status == "woken" && convState.Waiter.SessionID == ev.SessionID
		if wokenConsumed {
			convState.Waiter = nil
		}
		if convDirty {
			if err := writeAntigravityHookJSONDeadline(m.dir, convPath, convState, writeDeadline, m.monoClock()); err != nil {
				if wokenConsumed {
					askContinue = false
				}
				if persistErr == nil {
					persistErr = err
				}
			}
		}
		if len(stale) > 0 {
			removeStaleAntigravityEntries(stale, m.monoClock(), writeDeadline)
		}
	}()
	if persistErr != nil {
		r.recordFailure("antigravity", persistErr, nil)
	}

	if superseded {
		return Output{}, false
	}
	if oldPID > 0 {
		_ = terminateAntigravityProc(oldPID, oldStart)
	}
	if ev.Kind == KindPostInvocation {
		_, _, _ = ScanAntigravityWakeSession(NewSessions(tokenPath), ev.SessionID, ev.TranscriptPath, r.now(), hookLockBudget)
	}
	if askContinue {
		return askOut, true
	}
	return Output{}, false
}

type antigravityScanTarget struct {
	AttemptID      string
	Message        string
	ObservedStored AntigravityScanCursor
	Cursor         AntigravityScanCursor
}

type antigravityScanPass struct {
	AttemptID          string
	Matched            bool
	ObservedStored     AntigravityScanCursor
	RotatedOrTruncated bool
	HasMore            bool
	Next               AntigravityScanCursor
}

func attemptClosed(a map[string]json.RawMessage) bool {
	if attemptTime(a, "consumed_ms") != 0 {
		return true
	}
	ans := attemptText(a, "answer")
	return ans == "failed" || ans == "aborted"
}

func readAntigravityScanTarget(wakePath, transcriptHint string) (antigravityScanTarget, bool) {
	d, ok := readWake(wakePath)
	if !ok || len(d.attempts) == 0 {
		return antigravityScanTarget{}, false
	}
	newest := d.attempts[len(d.attempts)-1]
	if attemptClosed(newest) {
		return antigravityScanTarget{}, false
	}
	id := attemptText(newest, "id")
	msg := attemptText(newest, "message")
	if id == "" || msg == "" {
		return antigravityScanTarget{}, false
	}
	var stored AntigravityScanCursor
	_ = json.Unmarshal(newest["scan"], &stored)
	cur := stored
	if transcriptHint != "" && transcriptHint != cur.TranscriptPath {
		cur = AntigravityScanCursor{TranscriptPath: transcriptHint}
	}
	if cur.TranscriptPath == "" {
		return antigravityScanTarget{}, false
	}
	return antigravityScanTarget{AttemptID: id, Message: msg, ObservedStored: stored, Cursor: cur}, true
}

func runAntigravityScanPass(target antigravityScanTarget, sessionID string) (antigravityScanPass, bool) {
	f, fileID, size, err := openRegularTranscript(target.Cursor.TranscriptPath)
	if err != nil {
		return antigravityScanPass{}, false
	}
	defer func() { _ = f.Close() }()

	rotatedOrTruncated := target.Cursor.FileID == "" || fileID != target.Cursor.FileID || size < target.Cursor.ScannedOffset
	startOffset := target.Cursor.ScannedOffset
	skipping := target.Cursor.SkippingLine
	if rotatedOrTruncated {
		startOffset = 0
		skipping = false
	}

	buf, err := readTranscriptChunk(f, startOffset, antigravityScanLimit)
	if err != nil {
		return antigravityScanPass{}, false
	}

	offset := startOffset
	rem := buf
	for len(rem) > 0 {
		nl := bytes.IndexByte(rem, '\n')
		if skipping {
			if nl >= 0 {
				offset += int64(nl + 1)
				rem = rem[nl+1:]
				skipping = false
				continue
			}
			offset += int64(len(rem))
			break
		}
		if nl >= 0 {
			line := rem[:nl]
			if len(line) <= antigravityLineLimit && matchesAntigravityWakeLine(line, sessionID, target.Message) {
				return antigravityScanPass{AttemptID: target.AttemptID, Matched: true}, true
			}
			offset += int64(nl + 1)
			rem = rem[nl+1:]
			continue
		}
		if len(rem) > antigravityLineLimit {
			skipping = true
			offset += int64(len(rem))
		}
		break
	}

	return antigravityScanPass{
		AttemptID:          target.AttemptID,
		ObservedStored:     target.ObservedStored,
		RotatedOrTruncated: rotatedOrTruncated,
		HasMore:            startOffset+int64(len(buf)) < size,
		Next: AntigravityScanCursor{
			TranscriptPath: target.Cursor.TranscriptPath,
			FileID:         fileID,
			ScannedOffset:  offset,
			SkippingLine:   skipping,
		},
	}, true
}

const antigravitySystemPreamble = "The following is a <SYSTEM_MESSAGE> not actually sent by the user. It is provided by the system as important information to pay attention to.\n\n"

func matchesAntigravityWakeLine(line []byte, sessionID, wantMessage string) bool {
	var step struct {
		Source  string `json:"source"`
		Type    string `json:"type"`
		Content string `json:"content"`
	}
	if json.Unmarshal(line, &step) != nil || step.Source != "SYSTEM" || step.Type != "SYSTEM_MESSAGE" {
		return false
	}
	body := strings.TrimPrefix(step.Content, antigravitySystemPreamble)
	body, ok := strings.CutPrefix(body, "<SYSTEM_MESSAGE>\n")
	if !ok {
		return false
	}
	body, ok = strings.CutSuffix(body, "\n</SYSTEM_MESSAGE>")
	if !ok {
		return false
	}
	rest, ok := strings.CutPrefix(body, "[Message] timestamp=")
	if !ok {
		return false
	}
	ts, rest, ok := strings.Cut(rest, " ")
	if !ok || ts == "" || strings.ContainsAny(ts, "\t\r\n") {
		return false
	}
	rest, ok = strings.CutPrefix(rest, "sender=")
	if !ok {
		return false
	}
	sender, rest, ok := strings.Cut(rest, " ")
	if !ok || (sender != sessionID && sender != "system") {
		return false
	}
	rest, ok = strings.CutPrefix(rest, "priority=")
	if !ok {
		return false
	}
	prio, rest, ok := strings.Cut(rest, " ")
	if !ok || prio == "" || strings.ContainsAny(prio, "\t\r\n") {
		return false
	}
	payload, ok := strings.CutPrefix(rest, "content=")
	return ok && payload == wantMessage
}

func shouldAdvanceAntigravityCursor(stored AntigravityScanCursor, pass antigravityScanPass) bool {
	if pass.RotatedOrTruncated {
		return stored == pass.ObservedStored
	}
	return stored.TranscriptPath == pass.Next.TranscriptPath &&
		stored.FileID == pass.Next.FileID &&
		pass.Next.FileID != "" &&
		(pass.Next.ScannedOffset > stored.ScannedOffset ||
			(pass.Next.ScannedOffset == stored.ScannedOffset && pass.Next.SkippingLine && !stored.SkippingLine))
}

// ScanAntigravityWakeSession executes one bounded (<= 4 MiB) lock-free forward scan pass on
// sessionID's transcript and merges consumption or monotonic cursor progress by attempt.ID.
func ScanAntigravityWakeSession(s *Sessions, sessionID, transcriptHint string, now time.Time, budget time.Duration) (consumed, hasMore bool, err error) {
	if s == nil || !validGrokSession(sessionID) {
		return false, false, nil
	}
	wakePath := s.WakePath("antigravity", sessionID)
	target, ok := readAntigravityScanTarget(wakePath, transcriptHint)
	if !ok {
		return false, false, nil
	}
	pass, ok := runAntigravityScanPass(target, sessionID)
	if !ok {
		return false, false, nil
	}
	if !pass.Matched && !pass.RotatedOrTruncated && pass.Next == target.Cursor {
		return false, false, nil
	}
	if err := s.Protect(); err != nil {
		return false, false, err
	}
	tmp, err := prepareSessionFile(s.memory.dir, "", s.memory.restrict)
	if err != nil {
		return false, false, err
	}
	defer func() {
		if tmp != "" {
			_ = os.Remove(tmp)
		}
	}()
	// Wake cursor/consumption updates keep v0.1.15's acquisition-only lock budget (no hold deadline).
	unlock, err := s.Lock(budget)
	if err != nil {
		return false, false, err
	}
	defer unlock()

	d, ok := readWake(wakePath)
	if !ok || len(d.attempts) == 0 {
		return false, false, nil
	}
	newest := d.attempts[len(d.attempts)-1]
	if attemptText(newest, "id") != pass.AttemptID || attemptClosed(newest) {
		return false, false, nil
	}
	if pass.Matched {
		newest["consumed_ms"] = json.RawMessage(strconv.FormatInt(now.UnixMilli(), 10))
		d.forget(now.Add(-memoryAge))
		return true, false, s.memory.replacePrepared(&tmp, wakePath, d.encode())
	}
	var stored AntigravityScanCursor
	_ = json.Unmarshal(newest["scan"], &stored)
	if !shouldAdvanceAntigravityCursor(stored, pass) {
		return false, false, nil
	}
	// AntigravityScanCursor holds only strings, int64 and bool, so Marshal cannot fail.
	rawScan, _ := json.Marshal(pass.Next)
	newest["scan"] = rawScan
	return false, pass.HasMore, s.memory.replacePrepared(&tmp, wakePath, d.encode())
}

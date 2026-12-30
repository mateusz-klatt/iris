package hook

import (
	"bytes"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"net/url"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"github.com/mateusz-klatt/iris/internal/gitinfo"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/proc"
)

const (
	failureLogLimit      = 64 << 10
	failureLogBudget     = 50 * time.Millisecond
	failureConfigBudget  = 15 * time.Millisecond
	failureStartupBudget = 5 * time.Millisecond
)

// Failure is a payload-free diagnostic for doctor. Time is in UTC.
type Failure struct {
	Time   time.Time `json:"time"`
	Client string    `json:"client"`
	Event  string    `json:"event"`
	Stage  string    `json:"stage"`
	Error  string    `json:"error"`
	// Shape is set only when a payload could not be decoded, so the next such line says which
	// tool and fields the client sent. It holds names, never values, and stays in this local
	// log: a doctor bundle, which is built field by field, carries none of it.
	Shape *PayloadShape `json:"shape,omitempty"`
	// Key names the cause of an observation that repeats while nothing changes, as a digest. An
	// entry whose client, text and key the log has from the last repeatWindow is not written
	// again (#747). It stays in this local log too.
	Key string `json:"key,omitempty"`
	// Timings reports where a failed or late hook spent its time, in whole milliseconds. It holds
	// only fixed phase names and non-negative integers, never URLs, paths, or error text.
	Timings *hubclient.RequestTimings `json:"timings,omitempty"`
}

// repeatWindow is much shorter than the 24 hours doctor looks back, so doctor still shows a cause
// for at least 23 hours after it was last seen, unless newer entries have pushed it out of the log
// or of the number doctor reads. Doctor counts entries that say the same for one cause once.
const repeatWindow = time.Hour

// PayloadShape is the tool a payload named and its top-level field names, each bounded.
type PayloadShape struct {
	Tool string   `json:"tool,omitempty"`
	Keys []string `json:"keys,omitempty"`
}

// shapeKeys bounds how many field names a shape keeps.
const shapeKeys = 32

// payloadShape reads the shape of a payload that is a JSON object, and nil for any other.
func payloadShape(payload []byte) *PayloadShape {
	var top map[string]json.RawMessage
	if json.Unmarshal(payload, &top) != nil || top == nil {
		return nil
	}
	shape := &PayloadShape{}
	for key, raw := range top {
		shape.Keys = append(shape.Keys, boundedLabel(key))
		var name string
		if shape.Tool == "" && slices.Contains([]string{"tool_name", "toolName", "tool"}, key) && json.Unmarshal(raw, &name) == nil {
			shape.Tool = boundedLabel(name)
		}
	}
	slices.Sort(shape.Keys)
	if len(shape.Keys) > shapeKeys {
		shape.Keys = shape.Keys[:shapeKeys]
	}
	return shape
}

// Degraded reports whether f shows only a shell reconcile that ran past its budget, as a big
// or cold worktree or a loaded machine makes git status do. The hook still answered and the
// command still ran; only that one reconciliation was skipped. Any other failure shows the
// hook itself is broken.
func (f Failure) Degraded() bool {
	return strings.HasPrefix(f.Stage, "shell ") && (f.Error == shellOverBudget || f.Error == shellScopeUnknown)
}

// Skipped reports whether f shows only a session-file operation that a hook skipped, as when
// the sessions directory's lock was held past its budget. The hook's allow or deny was
// unaffected. Skipping may delay an attention note, a wake's consumption or the cleanup of
// session files (ADR 017).
func (f Failure) Skipped() bool { return f.Stage == stageSessionFiles }

// ShellReceiptLost reports a shell baseline receipt that could not be saved or read.
// The hook still answers normally, and an after hook without a receipt only sets a baseline.
func (f Failure) ShellReceiptLost() bool {
	return f.Stage == stageShellReceipt && (f.Error == shellReceiptWriteFailed || f.Error == shellReceiptReadFailed)
}

const (
	stageShellReceipt       = "shell receipt"
	shellReceiptWriteFailed = "could not save shell receipt"
	shellReceiptReadFailed  = "could not read shell receipt"
)

// stageObserved marks an entry that is not a failure: something doctor should report, such
// as an unknown tool or a cross-load, while the hook still did its work (gap review C4).
const stageObserved = "observed"

// Observed reports whether f is such an observation rather than a failure.
func (f Failure) Observed() bool { return f.Stage == stageObserved }

// shellOverBudget is what a shell reconcile records when it runs past ReconcileDeadline.
const shellOverBudget = "shell reconciliation passed its deadline"

type hookFailure string

func (e hookFailure) Error() string { return string(e) }

// Timeout reports whether e is a transient lock-budget timeout so callers outside package hook
// (such as binding) can distinguish bounded evidence-lock deadlines from malformed proof without
// treating failSessionsLock as os.ErrDeadlineExceeded in hook failure logs.
func (e hookFailure) Timeout() bool { return e == failSessionsLock }

// The hook's own failures. Each is a fixed text with nothing from a payload in it.
const (
	failPanic         hookFailure = "panic during hook execution"
	failPanicShell    hookFailure = "panic during shell reconciliation"
	failUnknownClient hookFailure = "unknown hook client"
	failNoHub         hookFailure = "hub client is not configured"
	failNoPaths       hookFailure = "edit tool has no usable paths"
	failBadTouch      hookFailure = "hub returned an invalid touch action"
	failBadProcessDir hookFailure = "hook process directory is not an absolute directory"
	// failSessionsLock reports that the sessions directory's lock was not taken within its
	// budget, so the operation that needed it was skipped (ADR 017).
	failSessionsLock hookFailure = "sessions directory lock held past its budget"
)

// HubForbidden is what a hook logs on a member's own computer in a repository where the member may
// not write (ADR 051).
const HubForbidden = "hub request failed: forbidden"

// hubCodes are the hub error codes a failure may name; any other code is left out.
var hubCodes = []string{"unauthorized", "forbidden", "bad_request", "not_found", "conflict", "key_reused", "unbound", "ambiguous", "lost", "too_large"}

// fixedFailures are the failure texts that carry no variable part.
var fixedFailures = []string{
	string(failPanic), string(failPanicShell), string(failUnknownClient), string(failNoHub),
	string(failNoPaths), string(failBadTouch), string(failBadProcessDir), string(failSessionsLock), string(errRestoreFloor), shellOverBudget, shellScopeUnknown, errNoSession.Error(),
	shellReceiptWriteFailed, shellReceiptReadFailed,
	"hook deadline exceeded", "hook operation canceled", "incomplete hook input or hub response",
	"hub request failed",
	"hub request failed: too_large (" + hubclient.LimitClaim + ")",
	"hub request failed: too_large (" + hubclient.LimitRequestBody + ")",
	"hub request failed: too_large (unknown)",
	failHubRedirect, failHubTooLarge, failHubNoExecution, failHubNoAction, failStatusTooLarge, gitinfo.ErrGitRoot.Error(),
	hubclient.ErrInvalidHostID.Error(), failHostBindingRequired, failHostMismatch, failExecutionUnavailable,
}

// The hub client's own failures that carry no hub error envelope, each logged as a fixed text.
const (
	failHubRedirect    = "hub answered with a redirect"
	failHubTooLarge    = "hub response too large"
	failHubNoExecution = "hub returned no execution id"
	failHubNoAction    = "hub returned no action"
	failStatusTooLarge = "git status output exceeds cap"
	// failHubStatus prefixes the status code of an answer without an envelope, from the hub or
	// from a proxy in front of it, as during a deploy.
	failHubStatus = "hub answered HTTP "
)

const (
	failHubUnauthorized      = "hub request failed: unauthorized"
	failHostBindingRequired  = failHubUnauthorized + " (host_binding_required)"
	failHostMismatch         = failHubUnauthorized + " (host_mismatch)"
	failExecutionUnavailable = failHubUnauthorized + " (execution_unavailable)"
)

// stages are the stages a run records a failure or an observation at.
var stages = []string{
	"client", "decode", "antigravity", "repository", "hub", "session", "end", "paths", "touch",
	"shell repository", "shell scope", "shell status", "shell session", "shell reconcile", stageShellReceipt, stageSessionFiles, stageObserved,
}

// stageSessionFiles is a run's work on its session's files under the sessions directory's lock:
// the told state, the wake file and pruning (ADR 017).
const stageSessionFiles = "session files"

// FailureCategory maps a logged failure's text onto a fixed set of categories, with
// "other" for anything else. The log is a file on disk: an older iris, another process or
// a person may have written lines failureText would never produce, so a reader that shows
// them to someone else trusts only this mapping, never the text.
func FailureCategory(text string) string {
	if slices.Contains(fixedFailures, text) {
		return text
	}
	if code, ok := strings.CutPrefix(text, "hub request failed: "); ok && slices.Contains(hubCodes, code) {
		return text
	}
	if code, ok := strings.CutPrefix(text, failHubStatus); ok && httpCode(code) {
		return text
	}
	for _, prefix := range []string{"invalid JSON field type", "invalid JSON", "dependency failure"} {
		if strings.HasPrefix(text, prefix+" ") {
			return prefix
		}
	}
	if slices.Contains(errnoTexts(), text) {
		return text
	}
	return "other"
}

// FailureStage maps a logged stage onto the stages a run records, with "other" for
// anything else, for the reason FailureCategory gives.
func FailureStage(stage string) string {
	if slices.Contains(stages, stage) {
		return stage
	}
	return "other"
}

// httpCode reports whether s is a three-digit HTTP status code, as failureText writes it.
func httpCode(s string) bool {
	n, err := strconv.Atoi(s)
	return err == nil && len(s) == 3 && n >= 100 && n <= 599
}

// errnoTexts are this platform's texts for the low system error numbers, which failureText
// records as they are.
var errnoTexts = sync.OnceValue(func() []string {
	texts := make([]string, 0, 255)
	for n := syscall.Errno(1); n < 256; n++ {
		texts = append(texts, n.Error())
	}
	return texts
})

type runState struct {
	mu    sync.Mutex
	stage string
	err   error
	// receipt is the doctor canary's proof that Iris ran, for stderr; see canaryReceipt.
	receipt []byte
	// observed holds what this run saw for doctor without failing; see Failure.Observed.
	observed []string
	// causes holds the Failure.Key of each observed text that has one.
	causes map[string]string
	// shape is the payload's shape when it could not be decoded; see Failure.Shape.
	shape          *PayloadShape
	mandatory      bool
	mandatoryStage string
	mandatoryErr   error
	localVeto      bool
	// A receipt loss is reported only if the shell hook has no other failure.
	shellReceiptLoss string
	// answer is the output of a shell reconcile that has ended; see answered.
	answer *Output
}

func (s *runState) shaped(shape *PayloadShape) { s.mu.Lock(); s.shape = shape; s.mu.Unlock() }
func (s *runState) payloadShape() *PayloadShape {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shape
}

func (s *runState) observe(text string) {
	s.mu.Lock()
	s.observed = append(s.observed, text)
	s.mu.Unlock()
}

// observeCause is observe for something every run sees again until its cause changes.
func (s *runState) observeCause(text, key string) {
	s.mu.Lock()
	if s.causes == nil {
		s.causes = map[string]string{}
	}
	s.causes[text] = key
	s.mu.Unlock()
	// Last, so that a run that answers at its deadline never finds the text without its key.
	s.observe(text)
}
func (s *runState) cause(text string) string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.causes[text]
}
func (s *runState) observations() []string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return slices.Clone(s.observed)
}

func (s *runState) received(b []byte) { s.mu.Lock(); s.receipt = b; s.mu.Unlock() }

// answered keeps the output of a shell reconcile. Run gives it at the hook's own deadline, so nothing
// that the hook still does for the worktree's scope can lose it (ADR 018).
func (s *runState) answered(out Output) { s.mu.Lock(); s.answer = &out; s.mu.Unlock() }
func (s *runState) ready() (Output, bool) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.answer == nil {
		return Output{}, false
	}
	return *s.answer, true
}

func (s *runState) at(stage string) { s.mu.Lock(); s.stage = stage; s.mu.Unlock() }
func (s *runState) enterMandatory(stage string) {
	s.mu.Lock()
	s.stage = stage
	s.mandatory = true
	s.mandatoryStage = stage
	s.mu.Unlock()
}
func (s *runState) leaveMandatory() { s.mu.Lock(); s.mandatory = false; s.mu.Unlock() }
func (s *runState) failMandatory(err error) {
	s.mu.Lock()
	s.mandatory = false
	if s.mandatoryErr == nil {
		s.mandatoryErr = err
	}
	if s.err == nil {
		s.err = err
	}
	s.mu.Unlock()
}
func (s *runState) mandatoryStatus(timeoutErr error) (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mandatoryErr != nil {
		return s.mandatoryStage, s.mandatoryErr
	}
	if s.mandatory {
		s.mandatoryErr = timeoutErr
		s.mandatory = false
		s.stage = s.mandatoryStage
		if s.err == nil {
			s.err = timeoutErr
		}
		return s.mandatoryStage, timeoutErr
	}
	return "", nil
}
func (s *runState) setLocalVeto() { s.mu.Lock(); s.localVeto = true; s.mu.Unlock() }
func (s *runState) hasLocalVeto() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.localVeto
}
func (s *runState) fail(err error, out Output) Output {
	if err == errEndedGeneration || err == errDamagedEndMarker || err == errLocalProofDamaged {
		return out // the local refusal already recorded a path in the observation log
	}
	s.mu.Lock()
	if s.mandatoryErr == nil {
		s.err = err
	}
	s.mu.Unlock()
	return out
}
func (s *runState) snapshot() (string, error) {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.mandatoryErr != nil {
		return s.mandatoryStage, s.mandatoryErr
	}
	return s.stage, s.err
}
func (s *runState) lostShellReceipt(reason string) {
	s.mu.Lock()
	s.shellReceiptLoss = reason
	s.mu.Unlock()
}

func (s *runState) receiptLoss() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.shellReceiptLoss
}

func (s *runState) receiptLine() []byte { s.mu.Lock(); defer s.mu.Unlock(); return s.receipt }

// failureText deliberately excludes dependency-provided messages: JSON errors,
// filesystem paths, hub replies and panic values may contain untrusted payload data.
func failureText(err error) string {
	if errors.Is(err, context.DeadlineExceeded) || errors.Is(err, os.ErrDeadlineExceeded) {
		return "hook deadline exceeded"
	}
	if errors.Is(err, context.Canceled) {
		return "hook operation canceled"
	}
	if errors.Is(err, errNoSession) {
		return errNoSession.Error()
	}
	if errors.Is(err, hubclient.ErrInvalidHostID) {
		return hubclient.ErrInvalidHostID.Error()
	}
	var own hookFailure
	if errors.As(err, &own) {
		return own.Error()
	}
	var syntax *json.SyntaxError
	if errors.As(err, &syntax) {
		return fmt.Sprintf("invalid JSON at byte %d", syntax.Offset)
	}
	var mismatch *json.UnmarshalTypeError
	if errors.As(err, &mismatch) {
		return fmt.Sprintf("invalid JSON field type at byte %d", mismatch.Offset)
	}
	var hub *hubclient.Error
	if errors.As(err, &hub) {
		switch hub.Code {
		case "unauthorized":
			return unauthorizedFailure(hub)
		case "too_large":
			return tooLargeFailure(hub.Limit())
		}
		if slices.Contains(hubCodes, hub.Code) {
			return "hub request failed: " + hub.Code
		}
		return "hub request failed"
	}
	var status *hubclient.StatusError
	if errors.As(err, &status) {
		return failHubStatus + strconv.Itoa(status.Code)
	}
	for _, known := range []struct {
		err  error
		text string
	}{
		{hubclient.ErrRedirect, failHubRedirect},
		{hubclient.ErrResponseTooLarge, failHubTooLarge},
		{hubclient.ErrNoExecution, failHubNoExecution},
		{hubclient.ErrNoAction, failHubNoAction},
		{gitinfo.ErrStatusTooLarge, failStatusTooLarge},
		{gitinfo.ErrGitRoot, gitinfo.ErrGitRoot.Error()},
	} {
		if errors.Is(err, known.err) {
			return known.text
		}
	}
	var pathErr *os.PathError
	if errors.As(err, &pathErr) {
		return failureText(pathErr.Err)
	}
	var urlErr *url.Error
	if errors.As(err, &urlErr) {
		return failureText(urlErr.Err)
	}
	var netErr *net.OpError
	if errors.As(err, &netErr) {
		return failureText(netErr.Err)
	}
	var errno syscall.Errno
	if errors.As(err, &errno) {
		return errno.Error()
	}
	if errors.Is(err, io.EOF) || errors.Is(err, io.ErrUnexpectedEOF) {
		return "incomplete hook input or hub response"
	}
	return fmt.Sprintf("dependency failure (%T)", err)
}

func unauthorizedFailure(hub *hubclient.Error) string {
	raw, _ := hub.Details.(json.RawMessage)
	var details struct {
		Reason string `json:"reason"`
	}
	if json.Unmarshal(raw, &details) != nil {
		return failHubUnauthorized
	}
	switch details.Reason {
	case "host_binding_required":
		return failHostBindingRequired
	case "host_mismatch":
		return failHostMismatch
	case "execution_unavailable":
		return failExecutionUnavailable
	default:
		return failHubUnauthorized
	}
}

func tooLargeFailure(limit string) string {
	switch limit {
	case hubclient.LimitClaim, hubclient.LimitRequestBody:
		return "hub request failed: too_large (" + limit + ")"
	default:
		return "hub request failed: too_large (unknown)"
	}
}
func (r Runner) recordFailure(stage string, err error, shape *PayloadShape) {
	r.record(stage, failureText(err), shape)
}

func (r Runner) recordFailureDeadline(ctx context.Context, stage string, err error, shape *PayloadShape) {
	r.recordEntriesDeadline(ctx, Failure{Stage: stage, Error: failureText(err), Shape: shape})
}

// logTokenPath resolves the token file whose directory holds hook-failures.log without
// blocking indefinitely on a stalled client.json. IRIS_TOKEN_FILE wins over client.json,
// so client.json is not read when it is set. Otherwise client.json may relocate token_file,
// so it is read within failureConfigBudget; if that stalls, logging falls back to the
// default token directory. When client.json is unreadable or stalled, an entry lands beside
// the default token path rather than any relocated token_file inside it. Within a run, the
// read is the run's own profile snapshot, so client.json is read at most once per run.
func (r Runner) logTokenPath() (string, error) {
	if r.profile != nil {
		return r.profile.boundedTokenFile(failureConfigBudget, r.configAfter)
	}
	return (hubclient.EnvConfig{Getenv: r.Getenv, ReadFile: r.readConfig}).BoundedTokenPath(failureConfigBudget, r.configAfter)
}

// record appends an entry to the log doctor reads, within the log's small budget.
func (r Runner) record(stage, text string, shape *PayloadShape) {
	r.recordEntries(Failure{Stage: stage, Error: text, Shape: shape})
}

// recordEntries shares the log budget when a single run has both a failure and an observation.
func (r Runner) recordEntries(entries ...Failure) {
	r.recordEntriesDeadline(context.Background(), entries...)
}

// readStartupMS gives the optional OS lookup its own short wait so a stuck or panicking lookup
// can leave startup_ms out while the rest of the entry is still written.
func (r Runner) readStartupMS(budget time.Duration) *int64 {
	procStart := r.ProcessStart
	if procStart == nil {
		procStart = proc.SelfStartTime
	}
	result := make(chan *int64, 1)
	go func() {
		defer close(result)
		defer func() { _ = recover() }()
		if created, ok := procStart(); ok && !created.IsZero() && !r.MainAt.Before(created) {
			ms := r.MainAt.Sub(created).Milliseconds()
			result <- &ms
		}
	}()
	select {
	case ms := <-result:
		return ms
	case <-time.After(budget):
		return nil
	}
}

func (r Runner) recordEntriesDeadline(ctx context.Context, entries ...Failure) {
	budget := failureLogBudget
	var logDeadline time.Time
	if deadline, ok := ctx.Deadline(); ok {
		// D3 allows up to failureLogBudget after the work deadline, and no more.
		logDeadline = deadline.Add(failureLogBudget)
		rem := logDeadline.Sub(r.now())
		if rem <= 0 {
			return
		}
		budget = min(budget, rem)
	}
	// Logging is best effort. A slow disk, permissions failure or competing writer
	// must not delay the allow response beyond this small, fixed budget.
	started := time.Now()
	done := make(chan struct{})
	go func() {
		if r.logged != nil {
			defer r.logged()
		}
		defer close(done)
		defer func() { _ = recover() }()
		if deadlineExpired(r.now, logDeadline) {
			return
		}
		token, errPath := r.logTokenPath()
		if errPath != nil {
			return
		}
		client := string(Canonical(r.ClientName))
		if client == "" {
			client = "unknown"
		}
		now, event := time.Now().UTC(), boundedLabel(r.EventName)
		open := r.openLog
		if open == nil {
			open = openFailureLog
		}
		var startupMS *int64
		if !r.MainAt.IsZero() && slices.ContainsFunc(entries, func(entry Failure) bool { return entry.Timings != nil }) {
			remaining := budget - time.Since(started)
			if !logDeadline.IsZero() {
				remaining = min(remaining, logDeadline.Sub(r.now()))
			}
			// Leave at least half the remaining budget for the log itself.
			if lookupBudget := min(failureStartupBudget, remaining/2); lookupBudget > 0 {
				startupMS = r.readStartupMS(lookupBudget)
			}
		}
		for _, entry := range entries {
			entry.Time, entry.Client, entry.Event = now, client, event
			if entry.Timings != nil && startupMS != nil {
				timings := *entry.Timings
				timings.StartupMS = startupMS
				entry.Timings = &timings
			}
			if err := appendFailureOpen(open, token, entry, r.now, logDeadline); err == os.ErrDeadlineExceeded {
				return
			}
		}
	}()
	after := r.logAfter
	if after == nil {
		after = time.After
	}
	select {
	case <-done:
	case <-after(budget):
	}
}

// Observer is how iris mcp records what a tool call's ids showed (ADR 017). Each text goes to the
// observation log doctor reads, as client's event "mcp", within the same small budget as a hook
// run's entry. Recording is best effort and reports no failure to its caller, and a slow or
// blocked write never holds the caller longer.
func Observer(getenv func(string) string, client string) func(string) {
	return (Runner{ClientName: client, Getenv: getenv}).observe
}

func (r Runner) observe(text string) {
	r.EventName = "mcp"
	r.record(stageObserved, text, nil)
}

// boundedLabel redacts URL credentials before truncating to 128 bytes so a long credential
// cannot lose its terminating "@".
func boundedLabel(label string) string {
	label = hubclient.Sanitize(label)
	if len(label) > 128 {
		return label[:128]
	}
	return label
}

// logFile is what the failure log needs from a file. Once a file is open its calls
// cannot be made to fail from outside, and the log must still fail safely when they do.
type logFile interface {
	io.Reader
	io.Writer
	io.Seeker
	io.ReaderAt
	io.WriterAt
	io.Closer
	Stat() (os.FileInfo, error)
	Truncate(int64) error
	Fd() uintptr
}

var openFailureLog = func(path string, flag int, perm os.FileMode) (logFile, error) {
	return os.OpenFile(path, flag, perm)
}

var lstatFailureLog = os.Lstat

func failurePath(tokenFile string) string {
	return filepath.Join(filepath.Dir(tokenFile), "hook-failures.log")
}

// observedPath is a log of its own, so that frequent observations, such as a tool the client
// calls all the time, cannot push real failures out of the bounded failure log.
func observedPath(tokenFile string) string {
	return filepath.Join(filepath.Dir(tokenFile), "hook-observed.log")
}

func appendFailure(tokenFile string, entry Failure) error {
	return appendFailureOpen(openFailureLog, tokenFile, entry, nil, time.Time{})
}

func appendFailureOpen(open func(string, int, os.FileMode) (logFile, error), tokenFile string, entry Failure, now func() time.Time, deadline time.Time) error {
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	path := failurePath(tokenFile)
	if entry.Observed() {
		path = observedPath(tokenFile)
	}
	// Log only beside an existing configuration directory. Creating missing directories here
	// would let an abandoned recorder goroutine recreate a directory after a test or user
	// removed it; foreground `iris integrate`, `iris setup`, `iris serve` or token placement
	// creates that directory.
	// Only a special file is refused here. Anything Lstat cannot inspect, opening reports.
	if info, err := lstatFailureLog(path); err == nil && !info.Mode().IsRegular() {
		return errors.New("failure log is not a regular file")
	}
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	f, err := open(path, os.O_CREATE|os.O_RDWR, 0600)
	if err != nil {
		return err
	}
	defer func() { _ = f.Close() }()
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	if err = tryLockFile(f); err != nil {
		return err
	}
	defer unlockFile(f)
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	info, err := f.Stat()
	if err != nil {
		return err
	}
	if !info.Mode().IsRegular() {
		return errors.New("failure log is not regular")
	}
	if entry.Key != "" {
		if deadlineExpired(now, deadline) {
			return os.ErrDeadlineExceeded
		}
		if repeated, err := loggedRecently(f, info.Size(), entry); err != nil || repeated {
			return err
		}
	}
	line, err := json.Marshal(entry)
	if err != nil {
		return err
	}
	line = append(line, '\n')
	if len(line) > failureLogLimit/2 {
		return errors.New("failure entry is too large")
	}
	if info.Size()+int64(len(line)) > failureLogLimit {
		size := min(info.Size(), int64(failureLogLimit/2))
		tail := make([]byte, size)
		if deadlineExpired(now, deadline) {
			return os.ErrDeadlineExceeded
		}
		if _, err = f.ReadAt(tail, info.Size()-size); err != nil {
			return err
		}
		// Keep complete JSON lines from the newest half, then append the new entry.
		if start := bytes.IndexByte(tail, '\n'); start >= 0 {
			tail = tail[start+1:]
		} else {
			tail = nil
		}
		if deadlineExpired(now, deadline) {
			return os.ErrDeadlineExceeded
		}
		if err = f.Truncate(0); err != nil {
			return err
		}
		// Once truncation succeeds, restore the retained tail even if the deadline expired.
		if _, err = f.WriteAt(tail, 0); err != nil {
			return err
		}
	}
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	if _, err = f.Seek(0, io.SeekEnd); err != nil {
		return err
	}
	if deadlineExpired(now, deadline) {
		return os.ErrDeadlineExceeded
	}
	_, err = f.Write(line)
	return err
}

// loggedRecently is whether the log of the given size already says what entry says, for the same
// cause and within repeatWindow. An entry from the future, left by a clock since set back, does not
// count: it would silence the cause until the clock passed it. The caller holds the log's lock.
func loggedRecently(f io.ReaderAt, size int64, entry Failure) (bool, error) {
	raw := make([]byte, min(size, failureLogLimit))
	if _, err := f.ReadAt(raw, size-int64(len(raw))); err != nil {
		return false, err
	}
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		var old Failure
		if !bytes.Contains(line, []byte(entry.Key)) || json.Unmarshal(line, &old) != nil {
			continue
		}
		age := entry.Time.Sub(old.Time)
		if old.Client == entry.Client && old.Error == entry.Error && old.Key == entry.Key && age >= 0 && age < repeatWindow {
			return true, nil
		}
	}
	return false, nil
}

// ReadRecentFailures reads up to limit newest entries beside tokenFile, oldest
// first. Missing logs are normal; at most 64 KiB is read even from oversized files.
func ReadRecentFailures(tokenFile string, limit int) ([]Failure, error) {
	return readLog(failurePath(tokenFile), limit)
}

// ReadRecentObservations reads the observation log beside tokenFile as ReadRecentFailures
// reads the failure log.
func ReadRecentObservations(tokenFile string, limit int) ([]Failure, error) {
	return readLog(observedPath(tokenFile), limit)
}

func readLog(path string, limit int) ([]Failure, error) {
	out := []Failure{}
	if limit <= 0 {
		return out, nil
	}
	if info, err := os.Lstat(path); err == nil && !info.Mode().IsRegular() {
		return nil, errors.New("failure log is not regular")
	}
	f, err := openFailureLog(path, os.O_RDONLY, 0)
	if errors.Is(err, os.ErrNotExist) {
		return out, nil
	}
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	if err = lockFileShared(f); err != nil {
		return nil, err
	}
	defer unlockFile(f)
	// Size again under the lock: a writer may have grown or cut the file meanwhile.
	info, err := f.Stat()
	if err != nil {
		return nil, err
	}
	offset := max(int64(0), info.Size()-failureLogLimit)
	if _, err = f.Seek(offset, io.SeekStart); err != nil {
		return nil, err
	}
	raw, err := io.ReadAll(io.LimitReader(f, failureLogLimit))
	if err != nil {
		return nil, err
	}
	if offset > 0 {
		if i := bytes.IndexByte(raw, '\n'); i >= 0 {
			raw = raw[i+1:]
		} else {
			return out, nil
		}
	}
	for _, line := range bytes.Split(raw, []byte{'\n'}) {
		var entry Failure
		if json.Unmarshal(line, &entry) == nil {
			out = append(out, entry)
		}
	}
	if len(out) > limit {
		out = out[len(out)-limit:]
	}
	return out, nil
}

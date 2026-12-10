package service

import (
	"bytes"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strconv"
	"strings"
)

// logLimit is the size at which Install and Start set the hub log aside. launchd keeps the file
// open and has no rotation of its own, so nothing limits the log between those two commands.
const logLimit = 10 << 20

type launchdManager struct {
	plist string
	log   string
	argv  []string
	uid   int
	run   Runner
}

func newManager(home, _ string, argv []string, run Runner) Manager {
	return launchdManager{
		plist: filepath.Join(home, "Library", "LaunchAgents", "iris.plist"),
		log:   filepath.Join(home, "Library", "Logs", "iris", "hub.log"),
		argv:  argv,
		uid:   os.Getuid(),
		run:   run,
	}
}

// Host returns the launchd manager for this machine.
func Host(home, configHome string, argv []string) Manager {
	return newManager(home, configHome, argv, ExecRunner{})
}

func (m launchdManager) domain() string { return fmt.Sprintf("gui/%d", m.uid) }
func (m launchdManager) target() string { return m.domain() + "/iris" }

// loaded reports whether launchd holds the job, which is not the same as the hub running.
func (m launchdManager) loaded(ctx context.Context) bool {
	_, err := m.run.Run(ctx, "launchctl", "print", m.target())
	return err == nil
}

// jobFields returns the job's top-level "key = value" fields that Status can trust.
//
// launchctl prints each argument of the job inside a nested arguments block, two tabs deep,
// but a legacy multiline argument's later lines are printed raw. Such a line can imitate a
// job field, or close the block early with "\t}" and make the lines after it look like job
// fields. So depth changes only on a line that is exactly an opener ("key = {") or a closer
// ("}") at the indentation the current depth expects. Any other line that does not fit the
// structure (one inside a nested block that is not indented deeper than it, one at the top
// level that is not a field, a stray closer, text after the job's block or a block that never
// closes) makes the output ambiguous. Then only the fields before the first nested block are
// kept: launchctl prints them before any argument. The state is always taken from there.
// A key that appears more than once is omitted, whatever its values.
//
// This cannot detect a raw argument that closes the arguments block with "\t}", adds fields
// and then opens a balanced block of its own that the real closer ends. Its fields are kept
// unless they repeat a field launchctl printed too. Apple does not document this output as
// an interface, so these rules lean towards showing less.
func jobFields(out string) map[string]string {
	type field struct {
		key, value string
		head       bool
	}
	var fields []field
	lines := strings.Split(out, "\n")
	depth, head, ambiguous := 1, true, !isBlockOpener(lines[0], 0)
	for _, line := range lines[1:] {
		if ambiguous {
			break
		}
		switch {
		case line == "":
		case depth == 0:
			ambiguous = true
		case line == strings.Repeat("\t", depth-1)+"}":
			depth--
		case isBlockOpener(line, depth):
			depth, head = depth+1, false
		case depth > 1:
			ambiguous = !strings.HasPrefix(line, strings.Repeat("\t", depth))
		default:
			key, value, ok := strings.Cut(line, " = ")
			key, tabbed := strings.CutPrefix(key, "\t")
			if ambiguous = !ok || !tabbed || !plainKey(key); !ambiguous {
				fields = append(fields, field{key, value, head})
			}
		}
	}
	ambiguous = ambiguous || depth != 0
	count := map[string]int{}
	kept := map[string]string{}
	for _, f := range fields {
		if (ambiguous || f.key == "state") && !f.head {
			continue
		}
		count[f.key]++
		kept[f.key] = f.value
	}
	for key, n := range count {
		if n > 1 {
			delete(kept, key)
		}
	}
	return kept
}

// isBlockOpener reports whether line opens a block at depth: exactly depth tabs, a key and
// " = {".
func isBlockOpener(line string, depth int) bool {
	rest, ok := strings.CutPrefix(line, strings.Repeat("\t", depth))
	key, open := strings.CutSuffix(rest, " = {")
	return ok && open && plainKey(key)
}

// plainKey is a launchctl field name: not empty, with no tab, brace or "=".
func plainKey(key string) bool {
	return key != "" && !strings.ContainsAny(key, "\t{}=")
}

// prepareLog runs before launchd opens the file. launchd does not create a missing directory,
// and would create the file with the default mode. An older log survives as hub.log.1.
func (m launchdManager) prepareLog() error {
	if err := os.MkdirAll(filepath.Dir(m.log), 0o700); err != nil {
		return err
	}
	if info, err := os.Stat(m.log); err == nil && info.Size() >= logLimit {
		if err := os.Rename(m.log, m.log+".1"); err != nil {
			return err
		}
	}
	f, err := os.OpenFile(m.log, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	return f.Close()
}

func (m launchdManager) Install(ctx context.Context) error {
	if data, err := os.ReadFile(m.plist); err == nil && !bytes.Contains(data, []byte(Marker)) {
		return errors.New("iris.plist exists and is not managed by Iris")
	} else if err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(m.plist), 0o700); err != nil {
		return err
	}
	if err := m.prepareLog(); err != nil {
		return err
	}
	if err := os.WriteFile(m.plist, LaunchdPlist(m.argv, m.log), 0o644); err != nil {
		return err
	}
	// launchd refuses to bootstrap a label it already holds, and would keep the old arguments.
	// When nothing is loaded this bootout fails, which is the normal first install.
	_, _ = m.run.Run(ctx, "launchctl", "bootout", m.target())
	_, err := m.run.Run(ctx, "launchctl", "bootstrap", m.domain(), m.plist)
	return err
}

func (m launchdManager) Uninstall(ctx context.Context) error {
	data, err := os.ReadFile(m.plist)
	if errors.Is(err, os.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}
	if !bytes.Contains(data, []byte(Marker)) {
		return errors.New("iris.plist exists and is not managed by Iris")
	}
	_, _ = m.run.Run(ctx, "launchctl", "bootout", m.target())
	return os.Remove(m.plist)
}

func (m launchdManager) Status(ctx context.Context) (Status, error) {
	_, err := os.Stat(m.plist)
	installed := err == nil
	out, runErr := m.run.Run(ctx, "launchctl", "print", m.target())
	fields := jobFields(out)
	// The job's own state, not the load: a loaded job can be "spawn scheduled" while KeepAlive
	// restarts a hub that keeps exiting. A format change reports an inactive hub, never a live one.
	active := installed && runErr == nil && fields["state"] == "running"
	return Status{Installed: installed, Active: active, Detail: jobSummary(fields)}, nil
}

// jobSummary renders the job's state and numbers from its trusted fields. It never copies
// text: a state it does not recognize becomes the fixed "state = other", and a number is
// printed only after it parses.
func jobSummary(fields map[string]string) string {
	var kept []string
	if state, ok := fields["state"]; ok {
		switch state {
		case "running", "not running", "spawn scheduled":
		default:
			state = "other"
		}
		kept = append(kept, "state = "+state)
	}
	for _, key := range []string{"pid", "runs", "last exit code"} {
		if n, err := strconv.ParseInt(fields[key], 10, 64); err == nil {
			kept = append(kept, key+" = "+strconv.FormatInt(n, 10))
		}
	}
	return strings.Join(kept, "\n")
}

func (m launchdManager) Start(ctx context.Context) error {
	if _, err := os.Stat(m.plist); err != nil {
		return fmt.Errorf("the Iris service is not installed: %w", err)
	}
	if m.loaded(ctx) {
		return nil
	}
	if err := m.prepareLog(); err != nil {
		return err
	}
	_, err := m.run.Run(ctx, "launchctl", "bootstrap", m.domain(), m.plist)
	return err
}

func (m launchdManager) Stop(ctx context.Context) error {
	if !m.loaded(ctx) {
		return nil
	}
	_, err := m.run.Run(ctx, "launchctl", "bootout", m.target())
	return err
}

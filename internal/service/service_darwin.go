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

// running reads the job's own state from launchctl print. Apple documents that output as
// not being API, so a format change reports an inactive hub rather than a live one. A loaded
// job can be "spawn scheduled" while KeepAlive restarts a hub that keeps exiting.
func running(out string) bool {
	state, _ := jobState(out)
	return state == "running"
}

// jobFields returns the lines one level inside the job's outer block. Lines in nested blocks,
// such as arguments, endpoints and event sources, are skipped: a legacy multiline argument is
// printed inside the arguments block and can imitate the indentation of a job field. An
// argument line that is only "}" still ends the block early, so later job fields are not
// trusted for the state: jobState takes the first one, which launchctl prints before arguments.
func jobFields(out string) []string {
	var fields []string
	depth := 0
	for line := range strings.SplitSeq(out, "\n") {
		if depth == 1 {
			fields = append(fields, line)
		}
		if strings.HasSuffix(line, "{") {
			depth++
		} else if strings.TrimSpace(line) == "}" {
			depth--
		}
	}
	return fields
}

// jobState returns the value of the first top-level state line, which launchctl prints before
// the arguments block.
func jobState(out string) (string, bool) {
	for _, line := range jobFields(out) {
		if value, ok := strings.CutPrefix(line, "\tstate = "); ok {
			return value, true
		}
	}
	return "", false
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
	return Status{Installed: installed, Active: installed && runErr == nil && running(out), Detail: jobSummary(out)}, nil
}

// jobSummary renders the job's state and numbers from launchctl print. It never copies text:
// a state it does not recognize becomes the fixed "state = other", and a number is printed only
// after it parses.
func jobSummary(out string) string {
	var kept []string
	if state, ok := jobState(out); ok {
		switch state {
		case "running", "not running", "spawn scheduled":
		default:
			state = "other"
		}
		kept = append(kept, "state = "+state)
	}
	for _, line := range jobFields(out) {
		key, value, _ := strings.Cut(line, " = ")
		switch key {
		case "\tpid", "\truns", "\tlast exit code":
			if n, err := strconv.ParseInt(value, 10, 64); err == nil {
				kept = append(kept, key[1:]+" = "+strconv.FormatInt(n, 10))
			}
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

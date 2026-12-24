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
	"time"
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

// jobFields returns the "key = value" lines at the top of the job's block, up to the first
// line that is not one, such as the first nested block. Only those lines are certain to come
// from launchd: launchctl prints each argument inside a nested arguments block, but a legacy
// multiline argument's later lines are printed raw, and they can close that block, imitate
// job fields and open a balanced block of their own. No rule over the text after the first
// nested block can tell those lines from launchd's, so none of it is used, even where launchd
// prints pid, runs or the last exit code there. A key that appears twice is omitted. Apple
// does not document this output as an interface, so these rules lean towards showing less.
func jobFields(out string) map[string]string {
	lines := strings.Split(out, "\n")
	key, open := strings.CutSuffix(lines[0], " = {")
	if !open || !plainKey(key) {
		return nil
	}
	count := map[string]int{}
	kept := map[string]string{}
	for _, line := range lines[1:] {
		if line == "" {
			continue
		}
		key, value, ok := strings.Cut(line, " = ")
		key, tabbed := strings.CutPrefix(key, "\t")
		if !ok || !tabbed || !plainKey(key) || value == "{" {
			break
		}
		count[key]++
		kept[key] = value
	}
	for key, n := range count {
		if n > 1 {
			delete(kept, key)
		}
	}
	return kept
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
	return m.bootstrap(ctx)
}

const (
	bootstrapPatience = 5 * time.Second
	bootstrapPause    = 100 * time.Millisecond
)

// bootstrap loads the job. bootout returns before launchd has finished with the old one, longer when
// clients are connected to the hub, and bootstrap can then fail with "5: Input/output error" although
// print no longer finds the job. launchd doesn't tell that from other failures, so each is tried
// again for a short time.
func (m launchdManager) bootstrap(ctx context.Context) error {
	for end := time.Now().Add(bootstrapPatience); ; {
		_, err := m.run.Run(ctx, "launchctl", "bootstrap", m.domain(), m.plist)
		if err == nil || !time.Now().Before(end) {
			return err
		}
		select {
		case <-ctx.Done():
			return err
		case <-time.After(bootstrapPause):
		}
	}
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
	return m.bootstrap(ctx)
}

func (m launchdManager) Stop(ctx context.Context) error {
	if !m.loaded(ctx) {
		return nil
	}
	_, err := m.run.Run(ctx, "launchctl", "bootout", m.target())
	return err
}

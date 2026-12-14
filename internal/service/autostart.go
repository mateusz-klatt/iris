package service

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"
)

// runValue isolates the per-user registry value from lifecycle decisions.
// Missing values are reported as an empty string.
type runValue interface {
	Read() (string, error)
	Write(string) error
	Remove() error
}
type background interface {
	Start(context.Context) error
	Stop(context.Context) error
	Responds(context.Context) bool
	// ReadinessNote is empty when a probe may run. Otherwise it is fixed text,
	// with no address in it, and status adds it after the registration summary.
	ReadinessNote() string
}

// retired is autostart registered by an earlier release.
type retired interface {
	Remove(context.Context) error
}
type autostartManager struct {
	value   runValue
	command string
	process background
	legacy  retired
}

var (
	errForeignHub = errors.New("another hub is already answering on this address and is not managed by this service; stop that hub and run iris service install again")
	errNoHub      = errors.New("the new hub did not start, so no hub is running for this service now; iris service start starts it with the previously installed settings")
)

func (m autostartManager) Start(ctx context.Context) error {
	if m.process.Responds(ctx) {
		return nil
	}
	return m.process.Start(ctx)
}
func (m autostartManager) Stop(ctx context.Context) error { return m.process.Stop(ctx) }
func (m autostartManager) restore(prev string) error {
	if prev == "" {
		return m.value.Remove()
	}
	return m.value.Write(prev)
}
func (m autostartManager) Install(ctx context.Context) error {
	prev, err := m.value.Read()
	if err != nil {
		return err
	}
	// Write Run before stopping so a registry failure never leaves the running hub stopped.
	if err := m.value.Write(m.command); err != nil {
		return err
	}
	if err := m.Stop(ctx); err != nil {
		return errors.Join(err, m.restore(prev))
	}
	// Anything still answering after Stop is not the hub recorded beside this database.
	if m.process.Responds(ctx) {
		return errors.Join(errForeignHub, m.restore(prev))
	}
	if err := m.process.Start(ctx); err != nil {
		return errors.Join(errNoHub, err, m.restore(prev))
	}
	// Installation verifies readiness; service start itself returns after spawning.
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	for !m.process.Responds(ctx) {
		select {
		case <-ctx.Done():
			return errors.New("hub did not respond after starting; inspect the hub log beside the database")
		case <-time.After(100 * time.Millisecond):
		}
	}
	// A task an administrator registered can refuse removal. The hub still runs, so say so.
	if err := m.legacy.Remove(ctx); err != nil {
		return fmt.Errorf("hub is running, but the old Iris scheduled task remains: %w", err)
	}
	return nil
}
func (m autostartManager) Uninstall(ctx context.Context) error {
	return errors.Join(m.Stop(ctx), m.value.Remove(), m.legacy.Remove(ctx))
}
func (m autostartManager) Status(ctx context.Context) (Status, error) {
	value, err := m.value.Read()
	if err != nil {
		return Status{}, err
	}
	// The saved command can carry an --listen value with credentials, written by a
	// release that did not check it. Status prints fixed text, never that command.
	var lines []string
	if value != "" {
		lines = append(lines, registeredDetail)
	}
	if note := m.process.ReadinessNote(); note != "" {
		lines = append(lines, note)
	}
	return Status{Installed: value != "", Active: m.process.Responds(ctx), Detail: strings.Join(lines, "\n")}, nil
}

// registeredDetail is all status says about the registration. The command itself
// is not shown; regedit shows it to a user who needs it.
const registeredDetail = `registered: HKCU\Software\Microsoft\Windows\CurrentVersion\Run, value Iris (command not shown)`

// scheduledTask is the logon task from before ADR 001. Upgrading leaves it behind, and
// it would keep starting a hub after uninstall. schtasks prints localized text, so only
// the exit code and the XML are read. A failed query cannot tell a missing task from one
// this user may not read, and both are left alone.
type scheduledTask struct{ run Runner }

func (t scheduledTask) Remove(ctx context.Context) error {
	definition, err := t.run.Run(ctx, "schtasks", "/Query", "/TN", "Iris", "/XML")
	if err != nil || !strings.Contains(definition, "<Arguments>serve --listen") {
		return nil
	}
	_, err = t.run.Run(ctx, "schtasks", "/Delete", "/F", "/TN", "Iris")
	return err
}

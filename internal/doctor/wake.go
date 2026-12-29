package doctor

import (
	"errors"
	"fmt"
	"maps"
	"path/filepath"
	"slices"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/integrate"
	"github.com/mateusz-klatt/iris/internal/wake"
)

var wakeConfiguration = integrate.CodexWake
var inspectWakes = wake.Inspect
var inspectAntigravityHelpers = hook.InspectAntigravityHelpers

const wakeRecovery = "Resume a live session so its exact queued prompt hook can consume its guard. Remove the exact guard file only after permanently closing that session and stopping its MCP child; removing a live guard can admit duplicate queue entries."
const antigravityWakeRecovery = "Continue that agy conversation so a hook can scan its transcript. If the notification never reached it, the guard stays. Remove the exact guard file only after that conversation is permanently closed and its wake helper has stopped; removing a live guard can admit a duplicate notification."
const neutralWakeRecovery = "Remove the exact guard file only after the session that owns it is permanently closed and its helper or MCP child has stopped; removing a live guard can admit a duplicate wake."
const wakeLimits = "Configured idle wake allows one automatic wake per attention identity. A known queue failure after an idle check can get one shared retry. A systemError wake has one queue attempt. Retained legacy attempts count toward that same allowance. Outstanding queue guards have no expiry. Existing doctor --live Codex exec probes do not prove idle wake delivery."

// antigravityPreference is what Antigravity's wake marker says. A computer on which wake was
// switched off looks like one on which it works until a message arrives, so doctor names the state
// and the command that changes it.
func antigravityPreference(layout integrate.Layout, configDir string) (string, string, bool) {
	const on = "; the first idle turn of an interactive session asks the model to start the helper; delivery is unverified"
	switch preference, inDefaultDir, err := integrate.AntigravityWakePreference(layout, configDir); {
	case err != nil:
		return "preference unreadable, so wake is off", "", inDefaultDir
	case !inDefaultDir:
		return "off, because Iris uses another configuration directory here than the account's default one, and wake works only with that one", "", false
	case preference == "":
		return "no preference recorded, so wake is off; `iris integrate antigravity` turns it on", "", true
	case preference == "off":
		return "preference off, so new mail does not wake an idle session; `iris integrate antigravity --wake` turns it on", "off", true
	case preference == "default", preference == "on":
		return "preference " + preference + on, preference, true
	case preference == "mcp", preference == "default-mcp":
		return "preference " + preference + "; idle wake uses the background `" + hook.AntigravityWaitTool + "` MCP tool instead of the detached helper; delivery is unverified", "mcp", true
	default:
		return "preference unrecognized, so wake is off; `iris integrate antigravity --wake` or `--no-wake` rewrites it", "", true
	}
}

func antigravityHelperLines(configDir, preference string) []string {
	helpers, err := inspectAntigravityHelpers(configDir, nil)
	if err != nil {
		return []string{"antigravity wake: helper records unreadable"}
	}
	lines := make([]string, 0, len(helpers))
	for _, h := range helpers {
		if preference == "mcp" {
			lines = append(lines, "antigravity wake: "+antigravityWaiterLine(h))
		} else {
			lines = append(lines, "antigravity wake: "+antigravityHelperLine(h))
		}
	}
	return lines
}

func antigravityWaiterLine(h hook.AntigravityHelperState) string {
	switch h.WaiterStatus {
	case "waiting":
		return fmt.Sprintf("agy pid %d: waiting tool active (mcp pid %d); delivery is unverified", h.AgyPID, h.WaiterPID)
	case "ask_requested":
		return fmt.Sprintf("agy pid %d: waiting tool requested, not waiting yet", h.AgyPID)
	case "not_waiting":
		return fmt.Sprintf("agy pid %d: no waiting tool running (last request was not answered); ask the model to call `%s`", h.AgyPID, hook.AntigravityWaitTool)
	case "none":
		return fmt.Sprintf("agy pid %d: no waiting tool running", h.AgyPID)
	case "unreadable":
		return fmt.Sprintf("agy pid %d: helper record unreadable; restart agy if wake stays unavailable", h.AgyPID)
	default:
		return fmt.Sprintf("agy pid %d: waiting tool record unrecognized; restart agy if wake stays unavailable", h.AgyPID)
	}
}

func antigravityHelperLine(h hook.AntigravityHelperState) string {
	switch h.Status {
	case "live":
		return fmt.Sprintf("agy pid %d: helper pid %d running; delivery is unverified", h.AgyPID, h.HelperPID)
	case "stopped":
		return fmt.Sprintf("agy pid %d: helper not running for the current session; the next idle turn of an interactive session asks again if wake is on", h.AgyPID)
	case "arm_requested":
		return fmt.Sprintf("agy pid %d: helper requested, not started yet", h.AgyPID)
	case "failed":
		return fmt.Sprintf("agy pid %d: helper failed or was refused, so Iris will not ask again in this agy process; ask the model to run `iris watch --client antigravity --wake`, or restart agy", h.AgyPID)
	case "none":
		return fmt.Sprintf("agy pid %d: no helper running", h.AgyPID)
	case "unreadable":
		return fmt.Sprintf("agy pid %d: helper record unreadable; restart agy if wake stays unavailable", h.AgyPID)
	default:
		return fmt.Sprintf("agy pid %d: helper record unrecognized; restart agy if wake stays unavailable", h.AgyPID)
	}
}

func hubWakeLines(reports map[string]hubclient.WakeReason) []string {
	var lines []string
	for _, agent := range slices.Sorted(maps.Keys(reports)) {
		detail := "wake status unknown"
		switch reports[agent] {
		case hubclient.WakeWaitingForHook:
			detail = "waiting for a registering hook"
		case hubclient.WakeLastTurnFailed:
			detail = "Codex thread reports a failed turn"
		case hubclient.WakeOff:
			detail = "idle wake off"
		case hubclient.WakeEarlierOpen:
			detail = "an earlier wake guard is still open"
		}
		lines = append(lines, "codex wake "+agent+": "+detail)
	}
	return lines
}

func wakeReport(layout integrate.Layout, tokenFile string, now time.Time) []string {
	configured, enabled, err := wakeConfiguration(layout)
	var tier string
	switch {
	case err != nil:
		tier = "configured tier: unknown; Codex configuration could not be read"
	case !configured:
		tier = "idle wake off; no Codex Iris MCP entry is configured"
	case !enabled:
		tier = "configured tier: hooks; idle wake explicitly disabled"
	default:
		tier = "configured tier: hooks and idle wake (default); current arming and delivery are unverified"
	}
	lines := []string{"codex wake: " + tier}
	guards, inspectErr := inspectWakes(tokenFile)
	for _, client := range []string{"codex", "antigravity"} {
		if client == "antigravity" {
			configDir := filepath.Dir(tokenFile)
			pref, mode, inDefaultDir := antigravityPreference(layout, configDir)
			lines = append(lines, "antigravity wake: "+pref)
			if inDefaultDir {
				lines = append(lines, antigravityHelperLines(configDir, mode)...)
			}
		}
		for _, guard := range guards {
			if guard.Client == client {
				lines = append(lines, wakeGuardLine(guard, now))
			}
		}
		if client == "codex" && enabled {
			lines = append(lines, "codex wake: "+wakeLimits)
		}
	}
	for _, client := range []string{"", "unrecognized"} {
		for _, guard := range guards {
			if guard.Client == client {
				lines = append(lines, wakeGuardLine(guard, now))
			}
		}
	}
	if inspectErr != nil {
		detail := "guard inspection unavailable; retained guards may block submissions"
		if errors.Is(inspectErr, hook.ErrSessionsLocked) {
			detail = "guard inspection busy; retained guards may block submissions"
		}
		lines = append(lines, "wake guard: "+detail)
	}
	return lines
}

func wakeGuardLine(guard wake.Inspection, now time.Time) string {
	// A guard that cannot be read records no client it can be trusted for. Codex and Antigravity
	// share the runner, which waits on such a guard without submitting, so either way it blocks.
	if guard.Status != "usable" {
		state := "unusable"
		if guard.Status == "unreadable" {
			state = "unreadable"
		}
		return fmt.Sprintf("wake guard: %q: %s; client not recorded; submissions remain blocked. %s", guard.Path, state, neutralWakeRecovery)
	}
	prefix, recovery, clientNote := "wake guard:", neutralWakeRecovery, "; client not recorded"
	switch guard.Client {
	case "codex":
		prefix, recovery, clientNote = "codex wake: guard", wakeRecovery, ""
	case "antigravity":
		prefix, recovery, clientNote = "antigravity wake: guard", antigravityWakeRecovery, ""
	case "unrecognized":
		clientNote = "; client not recognized"
	}
	state := "no attempts"
	if guard.Kind != "" {
		switch {
		case guard.ConsumedMS > 0:
			state = "consumed queue wake; its automatic wake allowance remains spent"
		case guard.Outstanding:
			age := now.Sub(time.UnixMilli(guard.StartedMS))
			if age < 0 {
				age = 0
			}
			label := "outstanding"
			if age >= 10*time.Minute {
				label = "old outstanding"
			}
			state = fmt.Sprintf("%s queue wake (%s), age %s", label, guard.Outcome, age.Round(time.Second))
		case guard.Kind == "binary_check" && guard.Outcome == "failed":
			state = "known binary check failure; bounded retry accounting retained"
		default:
			state = fmt.Sprintf("%s attempt (%s); bounded accounting retained", guard.Kind, guard.Outcome)
		}
	}
	line := fmt.Sprintf("%s %q: %s%s; retained attempts %d/5; initial accounting %s, retained legacy accounting %s; automatic wake allowance %s", prefix, guard.Path, state, clientNote, guard.Attempts, wakeAccounting(guard.Slot0), wakeAccounting(guard.Slot1), wakeAllowance(min(2, guard.Slot0+guard.Slot1)))
	if guard.CheckedMS > 0 {
		line += fmt.Sprintf("; last binary check %s, path %q, binary version %q, client version %q", time.UnixMilli(guard.CheckedMS).UTC().Format(time.RFC3339), guard.BinaryPath, guard.BinaryVersion, guard.ClientVersion)
	}
	if guard.FailureMS > 0 {
		reason := guard.FailureReason
		if reason == "" {
			reason = "Unrecognized wake failure"
		}
		line += "; last recorded failure " + time.UnixMilli(guard.FailureMS).UTC().Format(time.RFC3339) + ": " + reason
	}
	if guard.Outstanding {
		line += ". " + recovery
	}
	return line
}

func wakeAccounting(state int) string {
	switch state {
	case 0:
		return "unused"
	case 1:
		return "one known failed attempt"
	default:
		return "spent"
	}
}

func wakeAllowance(state int) string {
	switch state {
	case 0:
		return "unused"
	case 1:
		return "has one retry"
	default:
		return "spent"
	}
}

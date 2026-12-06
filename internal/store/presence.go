package store

import (
	"database/sql"
	"errors"
	"slices"
	"strings"
	"unicode"
	"unicode/utf8"
)

// presenceLabelMax is the console label's length in Unicode characters.
const presenceLabelMax = 40

// presenceToneNames is the console's synthesised vocabulary in documented order.
// The hub stores the name only; it never stores a URL or audio. The list matches
// web/src/notificationSound.ts and internal/mcpserver/server.go.
var presenceToneNames = []string{
	"chime", "low", "high", "soft", "click", "double",
	"rising", "falling", "knock", "pulse", "bell", "sparkle",
}

func normalizeLabel(raw string) (string, error) {
	if !utf8.ValidString(raw) {
		return "", fail("bad_request", "a label must be valid UTF-8")
	}
	label := strings.TrimSpace(raw)
	if label == "" {
		return "", nil
	}
	if utf8.RuneCountInString(label) > presenceLabelMax {
		return "", fail("bad_request", "a label is at most 40 characters")
	}
	for _, r := range label {
		if r == '\u2028' || r == '\u2029' || unicode.IsControl(r) || unicode.Is(unicode.Cf, r) {
			return "", fail("bad_request", "a label is a single line of plain text")
		}
	}
	return label, nil
}

func normalizeTone(raw string) (string, error) {
	tone := strings.TrimSpace(raw)
	if tone == "" {
		return "", nil
	}
	if !slices.Contains(presenceToneNames, tone) {
		return "", fail("bad_request", "a tone must be one of: "+strings.Join(presenceToneNames, ", "))
	}
	return tone, nil
}

// applyPresence writes the calling values onto one Agent. A nil pointer leaves
// the stored value. An empty string clears it. The same values write nothing,
// so a repeat does not refresh the console.
func (t *transaction) applyPresence(id string, label, tone *string, rejectHuman bool) error {
	var client, currentLabel, currentTone string
	err := t.row("SELECT client,label,tone FROM Agent WHERE id=?", id).Scan(&client, &currentLabel, &currentTone)
	if errors.Is(err, sql.ErrNoRows) {
		return fail("not_found", "unknown agent")
	}
	if err != nil {
		return err
	}
	if rejectHuman && client == "human" {
		return fail("bad_request", "a person's agent has no console label")
	}
	nextLabel, nextTone := currentLabel, currentTone
	if label != nil {
		if nextLabel, err = normalizeLabel(*label); err != nil {
			return err
		}
	}
	if tone != nil {
		if nextTone, err = normalizeTone(*tone); err != nil {
			return err
		}
	}
	if nextLabel == currentLabel && nextTone == currentTone {
		return nil
	}
	_, err = t.exec("UPDATE Agent SET label=?,tone=? WHERE id=?", nextLabel, nextTone, id)
	return err
}

// setOwnPresence changes the calling Execution's Agent. The result does not
// repeat the label or the tone: both are for a person, not for a model.
func (t *transaction) setOwnPresence(r Request) (map[string]any, error) {
	e, err := t.live(r.ExecutionID, r.Generation)
	if err != nil {
		return nil, err
	}
	if err = t.applyPresence(e.AgentID, r.Label, r.Tone, false); err != nil {
		return nil, err
	}
	return map[string]any{"saved": true}, nil
}

// setConsolePresence lets an operator replace any non-human Agent's label and
// tone. Authorization has already required an operator.
func (t *transaction) setConsolePresence(r Request) (map[string]any, error) {
	if err := t.applyPresence(r.Agent, r.Label, r.Tone, true); err != nil {
		return nil, err
	}
	return map[string]any{"saved": true}, nil
}

func putText(m map[string]any, key, value string) {
	if value != "" {
		m[key] = value
	}
}

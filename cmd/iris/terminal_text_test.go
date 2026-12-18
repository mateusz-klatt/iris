package main

import (
	"context"
	"errors"
	"io"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/doctor"
	"github.com/mateusz-klatt/iris/internal/integrate"
)

const (
	foreignText = "https://" + "u:s3\x07cret@host/\nhub: ok"
	shownText   = `https://host/\u000ahub: ok`
)

func oneSafeLine(t *testing.T, text string) {
	t.Helper()
	if strings.Contains(text, "cret") || strings.Contains(text, "\nhub: ok") || !strings.Contains(text, shownText) {
		t.Fatalf("foreign text on stderr: %q", text)
	}
}

func TestLiveStageRedactsAndEscapesEveryValue(t *testing.T) {
	var errOut strings.Builder
	plans := []doctor.LivePlan{{Client: "codex", Binary: foreignText, Model: foreignText, Requires: foreignText}}
	if code := liveStage(t.Context(), plans, []string{foreignText}, false, time.Second, strings.NewReader("n\n"), io.Discard, &errOut, nil); code != 1 {
		t.Fatalf("code %d", code)
	}
	oneSafeLine(t, errOut.String())
	if n := strings.Count(errOut.String(), shownText); n != 4 {
		t.Fatalf("%d of 4 values shown: %q", n, errOut.String())
	}
}

func TestSetupRedactsAndEscapesADoctorError(t *testing.T) {
	home := t.TempDir()
	var errOut strings.Builder
	code := setup([]string{"--yes", "--hub-url", "https://hub.example"}, setupEnv{
		out:    io.Discard,
		errw:   &errOut,
		layout: integrate.Layout{Home: home, StateDir: home, Getenv: func(string) string { return "" }},
		detect: func(func(string) (string, error)) []string { return nil },
		runDoctor: func(context.Context, doctor.Options) (doctor.Result, error) {
			return doctor.Result{}, errors.New(foreignText)
		},
		tokenFile: home + "/hub.token",
	})
	if code != 1 {
		t.Fatalf("code %d", code)
	}
	oneSafeLine(t, errOut.String())
}

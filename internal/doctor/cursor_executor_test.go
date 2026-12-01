package doctor

import (
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

func TestCursorExecutorObservation(t *testing.T) {
	for _, tc := range []struct {
		name   string
		client string
		goos   string
		status string
		vars   map[string]string
		want   string
		note   string
	}{
		{"Windows Git Bash path", integrate.Cursor, "windows", StatusOK,
			map[string]string{"SHELL": `C:\Program Files\Git\bin\BASH.EXE`}, StatusSilent, "SHELL points at Bash"},
		{"POSIX-style Bash path", integrate.Cursor, "windows", StatusOK,
			map[string]string{"SHELL": "/usr/bin/bash"}, StatusSilent, "SHELL points at Bash"},
		{"MSYS session", integrate.Cursor, "windows", StatusOK,
			map[string]string{"SHELL": "/usr/bin/bash", "MSYSTEM": "MINGW64", "EXEPATH": `C:\Program Files\Git`}, StatusSilent, "MSYSTEM is set"},
		{"MSYSTEM takes precedence", integrate.Cursor, "windows", StatusNeedsHuman,
			map[string]string{"SHELL": "powershell.exe", "MSYSTEM": "MINGW64"}, StatusNeedsHuman, "MSYSTEM is set"},
		{"PATH and EXEPATH alone", integrate.Cursor, "windows", StatusOK,
			map[string]string{"PATH": `C:\Program Files\Git\bin`, "EXEPATH": `C:\Program Files\Git`}, StatusOK, "not observed"},
		{"PowerShell", integrate.Cursor, "windows", StatusOK,
			map[string]string{"SHELL": `C:\Windows\System32\WindowsPowerShell\v1.0\powershell.exe`}, StatusOK, "not observed"},
		{"unrelated executable", integrate.Cursor, "windows", StatusOK,
			map[string]string{"SHELL": `C:\tools\bash-scripts\helper.exe`}, StatusOK, "not observed"},
		{"Linux", integrate.Cursor, "linux", StatusOK,
			map[string]string{"SHELL": "/bin/bash"}, StatusOK, ""},
		{"other client", integrate.Codex, "windows", StatusOK,
			map[string]string{"MSYSTEM": "MINGW64"}, StatusOK, ""},
	} {
		t.Run(tc.name, func(t *testing.T) {
			const prior = "2026-11-26T10:00:00Z"
			row := ClientReport{Client: tc.client, Status: tc.status, readinessStatus: tc.status, LastHookAt: prior}
			layout := integrate.Layout{GOOS: tc.goos, Getenv: func(key string) string { return tc.vars[key] }}
			applyCursorExecutorObservation(&row, layout)
			if row.Status != tc.want || row.readinessStatus != tc.status || row.LastHookAt != prior {
				t.Fatalf("unexpected grade, readiness or history: %+v", row)
			}
			switch tc.note {
			case "":
				if row.Detail != "" {
					t.Fatalf("unexpected diagnosis: %s", row.Detail)
				}
			case "not observed":
				if row.Detail != cursorBashNotObserved {
					t.Fatalf("missing offline limit: %s", row.Detail)
				}
			default:
				for _, want := range []string{tc.note, "before any Iris hook runs", "Iris cannot repair this", "with MSYSTEM unset", "SHELL either unset or pointing at PowerShell"} {
					if !strings.Contains(row.Detail, want) {
						t.Fatalf("missing %q in %s", want, row.Detail)
					}
				}
				if strings.Contains(row.Detail, "integrate") {
					t.Fatalf("misleading repair advice: %s", row.Detail)
				}
			}
		})
	}
}

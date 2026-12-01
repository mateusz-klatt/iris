package doctor

import (
	"path"
	"strings"

	"github.com/mateusz-klatt/iris/internal/integrate"
)

const cursorBashNotObserved = "Cursor Agent Git Bash hint not observed in doctor's environment. Offline doctor cannot tell which executor another process will use."

const cursorBashBootstrap = "When Cursor Agent on Windows selects Git Bash, its own PowerShell hook bootstrap fails before any Iris hook runs. Iris cannot repair this. Start Cursor Agent in native PowerShell with MSYSTEM unset and SHELL either unset or pointing at PowerShell."

func applyCursorExecutorObservation(row *ClientReport, layout integrate.Layout) {
	if row.Client != integrate.Cursor || row.cursorReplacement != "" || layout.OS() != "windows" {
		return
	}
	hint := cursorBashHint(layout)
	if hint == "" {
		row.Detail = joinDetail(row.Detail, cursorBashNotObserved)
		return
	}
	if row.Status == StatusOK {
		row.Status = StatusSilent
	}
	row.Detail = joinDetail(row.Detail, "Git Bash hint observed in doctor's environment ("+hint+"). "+cursorBashBootstrap)
}

func cursorBashHint(layout integrate.Layout) string {
	// MSYSTEM independently selects Cursor Agent's Git Bash path. EXEPATH can
	// supply its location when MSYSTEM is present. PATH alone does not select it.
	if layout.GetenvOr("MSYSTEM") != "" {
		return "MSYSTEM is set"
	}
	// A Bash-looking SHELL is a hint rather than proof of what the client
	// will spawn. In particular a POSIX path need not resolve to Git Bash.
	shell := strings.ReplaceAll(strings.ToLower(layout.GetenvOr("SHELL")), `\`, "/")
	switch path.Base(shell) {
	case "bash", "bash.exe", "git-bash.exe":
		return "SHELL points at Bash"
	}
	return ""
}

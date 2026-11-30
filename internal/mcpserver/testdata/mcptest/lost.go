// Package mcptest shares fixtures between the MCP server and command tests.
package mcptest

import (
	"encoding/json"
	"os"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hook"
	"github.com/mateusz-klatt/iris/internal/hubclient"
	"github.com/mateusz-klatt/iris/internal/sessionproof"
)

// Keep the expected prose independent of the production constant so both result forms
// assert the exact public wording.
const LostMessageV0115 = "This call's Execution or cached claim is not usable. " +
	"After a hub restart, a recovering session reattaches only when the hub accepts its " +
	"remembered generation within the 120 s recovery window. " +
	"Resume the session that owns the Execution in its Git worktree to run an enabled Iris " +
	"SessionStart hook, then retry. " +
	"A prompt also registers through working Iris hooks on Claude Code, Codex, Copilot and Kimi, " +
	"or through Antigravity's PreInvocation. Cursor and Grok prompts do not register. " +
	"A recognized pre-edit hook with paths inside the worktree also registers. " +
	"Hooks need hub access and the remembered generation. " +
	"A shell command is not a reliable remedy: a reconcile that times out before registration " +
	"reaches the hub does not reattach. " +
	"An MCP tool retry with a retained binding heartbeats immediately to reattach inside the 120 s window. " +
	"An unbound shim can reattach a positively identified, hook-registered session inside that window using the hook's remembered generation, never with generation 0. " +
	"Without matching proof, or after the window or SessionEnd, the shim cannot reattach. " +
	"Codex id-mode sub-agents never renew or reattach the Execution. " +
	"Waiting past the recovery deadline cannot revive the old Execution; " +
	"a registering hook must obtain a new generation. " +
	"For IRIS_EXECUTION, hooks must belong to the session whose Execution the override names. " +
	"Another session's hooks do not reattach that Execution. " +
	"Legacy binding may need the current SessionStart execution handle, or a shim restart with " +
	"an updated IRIS_EXECUTION; Codex id mode binds by session id, never a handle. " +
	"For a replayed claim that is no longer live, check claims and request a new claim with a fresh key. " +
	"Run `iris doctor` if hooks or binding still fail."

// LostJSONV0115 returns the expected bytes of either lost result form.
func LostJSONV0115(t *testing.T, details any) string {
	t.Helper()
	raw, err := json.Marshal(map[string]any{"error": &hubclient.Error{Code: "lost", Message: LostMessageV0115, Details: details}})
	if err != nil {
		t.Fatal(err)
	}
	return string(raw)
}

// InstallHookRecord seeds the remembered generation and exact predecessor in test sessions.
func InstallHookRecord(t *testing.T, sessions *hook.Sessions, client, sessionID, prior string) {
	t.Helper()
	if err := sessions.Protect(); err != nil {
		t.Fatal(err)
	}
	snap, err := sessions.InspectEvidence(client, sessionID, time.Time{}, true, false)
	if err != nil {
		t.Fatal(err)
	}
	record, err := sessionproof.EncodeRecord(sessionproof.Record{
		Version: sessionproof.FormatVersion, Origin: sessionproof.OriginHook, Generation: 1, ExecutionID: prior,
	})
	if err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath, []byte("1\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(snap.BasePath+".execution", record, 0o600); err != nil {
		t.Fatal(err)
	}
}

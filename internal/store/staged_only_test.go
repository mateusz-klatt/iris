package store

import (
	"testing"
)

func TestIsStagedOnlyCode(t *testing.T) {
	for _, code := range []string{"M ", "A ", "D ", "R ", "C "} {
		if !isStagedOnlyCode(code) {
			t.Errorf("isStagedOnlyCode(%q) = false, want true", code)
		}
	}
	for _, code := range []string{"", "M", " M", "MM", "AM", "??", "UU", "X ", "  "} {
		if isStagedOnlyCode(code) {
			t.Errorf("isStagedOnlyCode(%q) = true, want false", code)
		}
	}
}

func TestReconcileStagedOnlyVerification(t *testing.T) {
	t.Run("pure reset --soft ignores unchanged staged-only paths and preserves truthful baseline", func(t *testing.T) {
		s, _, _ := testStore(t)
		holder, _ := session(t, s, 1)
		shell, _ := session(t, s, 2)
		call(t, s, "claim", claimRequest(holder, "held", "a.txt", "exact"))

		shell.Kind, shell.Status = "before", map[string]string{}
		call(t, s, "reconcile", shell)

		after := shell
		after.Kind = "after"
		after.Status = map[string]string{
			"a.txt": "M ", "added.txt": "A ", "del.txt": "D ",
			"ren_new.txt": "R ", "ren_old.txt": "R ", "copy.txt": "C ",
		}
		after.StagedVerified = true
		out := call(t, s, "reconcile", after)
		if msg, _ := out["message"].(string); msg != "" {
			t.Fatalf("staged-only reset warned: %q", msg)
		}
		if claimed, _ := out["claimed"].([]string); len(claimed) != 0 {
			t.Fatalf("staged-only reset claimed: %v", claimed)
		}

		// Baseline keeps truthful status: next after (without before or StagedVerified) sees no diff.
		next := shell
		next.Kind = "after"
		next.Status = after.Status
		out2 := call(t, s, "reconcile", next)
		if msg, _ := out2["message"].(string); msg != "" || len(out2["claimed"].([]string)) != 0 {
			t.Fatalf("truthful baseline did not prevent later noise: %v", out2)
		}

		// Subsequent working-tree edit ("M " -> "MM") detects conflict on a.txt and claims added.txt.
		edit := shell
		edit.Kind = "after"
		edit.Status = map[string]string{
			"a.txt": "MM", "added.txt": "AM", "del.txt": "D ",
			"ren_new.txt": "R ", "ren_old.txt": "R ", "copy.txt": "C ",
		}
		out3 := call(t, s, "reconcile", edit)
		if out3["message"] == "" {
			t.Fatalf("later working-tree edit did not warn on holder's a.txt: %v", out3)
		}
		if claimed, _ := out3["claimed"].([]string); len(claimed) != 1 || claimed[0] != "added.txt" {
			t.Fatalf("later edit claimed = %v, want [added.txt]", claimed)
		}
	})

	t.Run("compound reset + edit claims edited staged path, unstaged edit, and already-dirty cleaned spelling", func(t *testing.T) {
		s, _, _ := testStore(t)
		shell, _ := session(t, s, 1)

		// dir/ in previous must prevent dir from being filtered as newly appearing.
		shell.Kind = "before"
		shell.Status = map[string]string{"dir/": " M", "already.txt": " M"}
		call(t, s, "reconcile", shell)

		after := shell
		after.Kind = "after"
		after.Status = map[string]string{
			"dir":         "M ",
			"already.txt": "M ",
			"edited.txt":  "M ",
			"unstaged.go": "MM",
			"untouched.c": "A ",
		}
		after.StagedVerified = true
		after.StagedChanged = []string{"edited.txt"}
		out := call(t, s, "reconcile", after)
		claimed, _ := out["claimed"].([]string)
		want := []string{"already.txt", "dir", "edited.txt", "unstaged.go"}
		if len(claimed) != len(want) {
			t.Fatalf("claimed = %v, want %v", claimed, want)
		}
		for i := range want {
			if claimed[i] != want[i] {
				t.Fatalf("claimed = %v, want %v", claimed, want)
			}
		}
	})

	t.Run("revokeLeft releases leaving auto claims while keeping staged-only path unclaimed", func(t *testing.T) {
		s, _, _ := testStore(t)
		shell, _ := session(t, s, 1)
		other, _ := session(t, s, 2)

		call(t, s, "touch", touchRequest(shell, "seed", "leaving.txt", "kept.txt"))
		shell.Kind, shell.Status = "before", map[string]string{"leaving.txt": " M", "kept.txt": " M"}
		call(t, s, "reconcile", shell)

		// other waits on leaving.txt.
		if got := call(t, s, "touch", touchRequest(other, "wait", "leaving.txt")); got["action"] != "deny" {
			t.Fatalf("leaving.txt not held: %v", got)
		}

		after := shell
		after.Kind = "after"
		after.Status = map[string]string{"kept.txt": " M", "reset_only.txt": "A "}
		after.StagedVerified = true
		out := call(t, s, "reconcile", after)
		if claimed, _ := out["claimed"].([]string); len(claimed) != 0 {
			t.Fatalf("claimed = %v, want empty", claimed)
		}
		if _, held := liveAuto(t, s, shell.ExecutionID, "leaving.txt"); held {
			t.Fatal("leaving.txt auto claim was not released")
		}
		if _, held := liveAuto(t, s, shell.ExecutionID, "kept.txt"); !held {
			t.Fatal("kept.txt auto claim was released unexpectedly")
		}
		if _, held := liveAuto(t, s, shell.ExecutionID, "reset_only.txt"); held {
			t.Fatal("reset_only.txt should not have been claimed")
		}
		if got := call(t, s, "touch", touchRequest(other, "acquire", "leaving.txt")); got["action"] != "allow" {
			t.Fatalf("other could not acquire released leaving.txt: %v", got)
		}
	})

	t.Run("reduced scope submodule gitlink honors StagedVerified and StagedChanged", func(t *testing.T) {
		s, _, _ := testStore(t)
		shell, _ := session(t, s, 1)
		scope := &ShellScope{Mode: "dirty", Submodules: []string{"lib"}}

		call(t, s, "reconcile_scoped", Request{
			ExecutionID: shell.ExecutionID, Generation: shell.Generation,
			Kind: "before", Status: map[string]string{}, Scope: scope,
		})
		out := call(t, s, "reconcile_scoped", Request{
			ExecutionID: shell.ExecutionID, Generation: shell.Generation,
			Kind: "after", Status: map[string]string{"lib": "M "}, Scope: scope,
			StagedVerified: true,
		})
		if claimed, _ := out["claimed"].([]string); len(claimed) != 0 {
			t.Fatalf("unchanged gitlink claimed: %v", claimed)
		}

		// Reset baseline and now mark lib as actually changed in StagedChanged.
		call(t, s, "reconcile_scoped", Request{
			ExecutionID: shell.ExecutionID, Generation: shell.Generation,
			Kind: "before", Status: map[string]string{}, Scope: scope,
		})
		out2 := call(t, s, "reconcile_scoped", Request{
			ExecutionID: shell.ExecutionID, Generation: shell.Generation,
			Kind: "after", Status: map[string]string{"lib": "M "}, Scope: scope,
			StagedVerified: true, StagedChanged: []string{"lib"},
		})
		if claimed, _ := out2["claimed"].([]string); len(claimed) != 1 || claimed[0] != "lib" {
			t.Fatalf("edited gitlink claimed = %v, want [lib]", claimed)
		}
	})

	t.Run("validation rejects staged verification on before and invalid staged_changed paths", func(t *testing.T) {
		s, _, _ := testStore(t)
		shell, _ := session(t, s, 1)

		badBefore1 := shell
		badBefore1.Kind, badBefore1.Status, badBefore1.StagedVerified = "before", map[string]string{}, true
		expectError(t, s, "reconcile", badBefore1, "bad_request")

		badBefore2 := shell
		badBefore2.Kind, badBefore2.Status, badBefore2.StagedChanged = "before", map[string]string{}, []string{"a.txt"}
		expectError(t, s, "reconcile", badBefore2, "bad_request")

		badPath := shell
		badPath.Kind, badPath.Status, badPath.StagedVerified, badPath.StagedChanged = "after", map[string]string{}, true, []string{"../escape"}
		expectError(t, s, "reconcile", badPath, "bad_request")
	})
}

package store

import "testing"

// The tables of schema 55 outlive a user_version that went back to 54, and the next start runs the
// migration again. It must not take over a binding that no longer fits the hub's stream or boot. A
// binding that still fits keeps the scopes as they are.
func TestNoteBindingSurvivesAVersionRewind(t *testing.T) {
	for _, tc := range []struct {
		name, change    string
		review, isolate bool
	}{
		{"nothing else changed", "", false, false},
		{"an older hub in between", "UPDATE Meta SET boot_epoch=boot_epoch+1", true, false},
		{"no boot recorded", "DELETE FROM FeatureEpoch WHERE feature='notes'", true, true},
		{"another stream", "UPDATE NoteStream SET stream_id='previous'", true, true},
		{"no binding", "DELETE FROM NoteStream", true, true},
	} {
		t.Run(tc.name, func(t *testing.T) {
			s, c, file := testStore(t)
			execAll(t, s, `INSERT INTO Repository(id,root_commit) VALUES('r','root')`,
				`INSERT INTO ConsoleAccount(id,username,login_key,password_hash,created_ms) VALUES('a','ann','ann','unused',1)`)
			before := noteScopeState(t, s.db)
			if tc.change != "" {
				execAll(t, s, tc.change)
			}
			execAll(t, s, "PRAGMA user_version=54")
			s = restart(t, s, file, c)
			after := noteScopeState(t, s.db)
			if count(t, s, "SELECT user_version FROM pragma_user_version") != latestVersion {
				t.Fatal("the next start left the old version")
			}
			want := before
			if tc.review {
				if after.repoGen == before.repoGen || after.accountGen == before.accountGen {
					t.Fatalf("a creation generation outlived a stale binding: %+v", after)
				}
				want.repoGen, want.accountGen = after.repoGen, after.accountGen
				want.read, want.update, want.review = false, false, true
				want.isolated, want.private, want.paused = tc.isolate, tc.isolate, tc.isolate
			}
			if after != want {
				t.Fatalf("scopes after the second migration: %+v, want %+v", after, want)
			}
		})
	}
}

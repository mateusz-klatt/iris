package main

import (
	"bytes"
	"context"
	"errors"
	"net/http"
	"slices"
	"strings"
	"testing"

	"github.com/mateusz-klatt/iris/internal/store"
)

const testStoppedNotesDigest = "0123456789abcdef0123456789abcdef0123456789abcdef0123456789abcdef"

func TestAdminNotesReconcilePreviewsAndAppliesReviewedLimits(t *testing.T) {
	original := reconcileStoppedNotes
	t.Cleanup(func() { reconcileStoppedNotes = original })
	var digests []string
	reconcileStoppedNotes = func(_ context.Context, filename string, limits store.NoteLimits, reviewed string) (store.StoppedNoteReview, error) {
		if filename != "stopped hub.db" || limits != (store.NoteLimits{Days: 30, Versions: 100}) {
			t.Fatalf("filename = %q, limits = %+v", filename, limits)
		}
		digests = append(digests, reviewed)
		return store.StoppedNoteReview{
			Stream: "example", Days: limits.Days, Versions: limits.Versions,
			PriorLimits: &store.NoteLimits{Days: 7, Versions: 2}, RecoveryPending: reviewed == "",
			Reviewed: testStoppedNotesDigest, Applied: reviewed != "",
		}, nil
	}
	preview := []string{"notes", "reconcile", "stopped hub.db", "--no-final", "--days", "30", "--versions", "100"}
	var out bytes.Buffer
	if err := adminCommand(t.Context(), nil, preview, &out); err != nil {
		t.Fatal(err)
	}
	if want := "stream: example\ndays before: 7\nversions before: 2\ndays after: 30\nversions after: 100\nrecovery pending: 1\napplied: 0\nreviewed: " + testStoppedNotesDigest + "\n"; out.String() != want {
		t.Fatalf("preview = %q, want %q", out.String(), want)
	}
	out.Reset()
	confirm := slices.Concat(preview, []string{"--apply", "--reviewed", testStoppedNotesDigest})
	if err := adminCommand(t.Context(), nil, confirm, &out); err != nil {
		t.Fatal(err)
	}
	if want := "stream: example\ndays before: 7\nversions before: 2\ndays after: 30\nversions after: 100\nrecovery pending: 0\napplied: 1\n"; out.String() != want {
		t.Fatalf("confirmation = %q, want %q", out.String(), want)
	}
	if want := []string{"", testStoppedNotesDigest}; !slices.Equal(digests, want) {
		t.Fatalf("review digests = %v, want %v", digests, want)
	}
}

func TestAdminNotesReopenSelectsScopeAndPrintsCurrentRights(t *testing.T) {
	original := reopenStoppedNotes
	t.Cleanup(func() { reopenStoppedNotes = original })
	for _, test := range []struct {
		name     string
		flags    []string
		scope    store.StoppedNoteScope
		reviewed string
	}{
		{"all", []string{"--all"}, store.StoppedNoteScope{All: true}, ""},
		{"repository", []string{"--repository", "rp_selected"}, store.StoppedNoteScope{RepositoryID: "rp_selected"}, ""},
		{"discard account", []string{"--account", "ca_selected", "--discard", "--access-reviewed", "--reviewed", testStoppedNotesDigest}, store.StoppedNoteScope{AccountID: "ca_selected", Discard: true}, testStoppedNotesDigest},
	} {
		t.Run(test.name, func(t *testing.T) {
			reopenStoppedNotes = func(_ context.Context, filename string, scope store.StoppedNoteScope, reviewed string) (store.StoppedNoteReview, error) {
				if filename != "stopped.db" || scope != test.scope || reviewed != test.reviewed {
					t.Fatalf("filename = %q, scope = %+v, reviewed = %q", filename, scope, reviewed)
				}
				return store.StoppedNoteReview{
					Stream: "example", Days: 7, Versions: 5, Applied: reviewed != "", Reviewed: testStoppedNotesDigest,
					Scopes: []store.StoppedNoteScopeReview{{Kind: "repository", ID: "rp_selected", Decision: "reopen\nnow", Notes: 0}},
					Rights: []store.StoppedNoteRight{{Kind: "account", ID: "ca_selected", Access: "rw\tverified", Name: "reviewer\nops\""}},
				}, nil
			}
			var out bytes.Buffer
			args := slices.Concat([]string{"notes", "reopen", "stopped.db"}, test.flags)
			if err := adminCommand(t.Context(), nil, args, &out); err != nil {
				t.Fatal(err)
			}
			want := "stream: example\ndays: 7\nversions: 5\nrecovery pending: 0\napplied: "
			if test.reviewed == "" {
				want += "0\n"
			} else {
				want += "1\n"
			}
			want += "scope: repository rp_selected reopen\\u000anow (0 notes)\nright: account ca_selected rw\\u0009verified " + `name="reviewer\nops\""` + "\n"
			if test.reviewed == "" {
				want += "reviewed: " + testStoppedNotesDigest + "\n"
			}
			if out.String() != want {
				t.Fatalf("reopen report = %q, want %q", out.String(), want)
			}
		})
	}
}

func TestAdminNotesOfflineRejectsInvalidSyntaxAndOwnerCredential(t *testing.T) {
	oldReconcile, oldReopen := reconcileStoppedNotes, reopenStoppedNotes
	t.Cleanup(func() { reconcileStoppedNotes, reopenStoppedNotes = oldReconcile, oldReopen })
	reconcileStoppedNotes = func(context.Context, string, store.NoteLimits, string) (store.StoppedNoteReview, error) {
		t.Fatal("invalid command reached stopped reconciliation")
		return store.StoppedNoteReview{}, nil
	}
	reopenStoppedNotes = func(context.Context, string, store.StoppedNoteScope, string) (store.StoppedNoteReview, error) {
		t.Fatal("invalid command reached stopped reopen")
		return store.StoppedNoteReview{}, nil
	}
	reconcile := []string{"notes", "reconcile", "stopped.db", "--no-final", "--days", "7", "--versions", "5"}
	reopen := []string{"notes", "reopen", "stopped.db"}
	client := tokenClient(t, func(_ http.ResponseWriter, _ *http.Request) { t.Error("offline command reached the hub") })
	for _, args := range [][]string{
		{"notes", "reconcile"},
		{"notes", "reconcile", "stopped.db", "--days", "7", "--versions", "5"},
		{"notes", "reconcile", "stopped.db", "--no-final", "--days", "0", "--versions", "5"},
		{"notes", "reconcile", "stopped.db", "--no-final", "--days", "31", "--versions", "5"},
		{"notes", "reconcile", "stopped.db", "--no-final", "--days", "7", "--versions", "-1"},
		{"notes", "reconcile", "stopped.db", "--no-final", "--days", "7", "--versions", "101"},
		{"notes", "reconcile", "--path", "--no-final", "--days", "7", "--versions", "5"},
		slices.Concat(reconcile, []string{"--apply"}),
		slices.Concat(reconcile, []string{"--reviewed", testStoppedNotesDigest}),
		slices.Concat(reconcile, []string{"--apply", "--reviewed", strings.ToUpper(testStoppedNotesDigest)}),
		slices.Concat(reconcile, []string{"--apply", "--reviewed", testStoppedNotesDigest, "--reviewed", testStoppedNotesDigest}),
		slices.Concat(reconcile, []string{"--final", "ignored.db"}),
		reopen,
		slices.Concat(reopen, []string{"--all", "--discard"}),
		slices.Concat(reopen, []string{"--all", "--repository", ""}),
		slices.Concat(reopen, []string{"--repository", "rp_a", "--repository", "rp_b"}),
		slices.Concat(reopen, []string{"--account", "ca_a", "--access-reviewed"}),
		slices.Concat(reopen, []string{"--account", "ca_a", "--reviewed", testStoppedNotesDigest}),
		slices.Concat(reopen, []string{"--account", "ca_a", "--access-reviewed", "--reviewed="}),
		slices.Concat(reopen, []string{"--all", "unexpected"}),
		slices.Concat([]string{"--owner-token-file", "owner.token"}, reconcile),
		slices.Concat([]string{"--owner-token-file", "owner.token"}, reopen, []string{"--all"}),
	} {
		var out bytes.Buffer
		if err := adminCommand(t.Context(), client, args, &out); err == nil || err.Error() != adminUsage || out.Len() != 0 {
			t.Errorf("%v: error = %v, output = %q", args, err, out.String())
		}
	}
}

func TestAdminNotesOfflineReturnsStoreRefusals(t *testing.T) {
	oldReconcile, oldReopen := reconcileStoppedNotes, reopenStoppedNotes
	t.Cleanup(func() { reconcileStoppedNotes, reopenStoppedNotes = oldReconcile, oldReopen })
	refused := errors.New("stopped database review no longer matches")
	reconcileStoppedNotes = func(context.Context, string, store.NoteLimits, string) (store.StoppedNoteReview, error) {
		return store.StoppedNoteReview{}, refused
	}
	reopenStoppedNotes = func(context.Context, string, store.StoppedNoteScope, string) (store.StoppedNoteReview, error) {
		return store.StoppedNoteReview{}, refused
	}
	for _, args := range [][]string{
		{"notes", "reconcile", "stopped.db", "--no-final", "--days", "7", "--versions", "5"},
		{"notes", "reopen", "stopped.db", "--all"},
	} {
		var out bytes.Buffer
		err := adminCommand(t.Context(), nil, args, &out)
		if !errors.Is(err, refused) || out.Len() != 0 {
			t.Fatalf("%v: error = %v, output = %q", args, err, out.String())
		}
	}
}

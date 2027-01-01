package main

import (
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"net/http"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestAdminNotesStatusPrintsTheOwnerReport(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "GET" || r.URL.Path != "/v1/admin/notes/status" || r.Header.Get("Authorization") != "Bearer owner-demo" {
			t.Errorf("unexpected status request %s %s or credential", r.Method, r.URL.Path)
		}
		_, _ = io.WriteString(w, `{
			"stream":"stream-example","recorded_day":"2026-12-01","clock_day":"2027-01-02","observed_day":"2027-01-03",
			"days":30,"versions":100,"notes_enabled":true,"recovery_pending":false,"count_pending":true,
			"isolated_empty_repositories":1,"isolated_repositories_with_notes":2,
			"isolated_empty_accounts":3,"isolated_accounts_with_notes":4,"pending_purges":5,"pending_retirements":6,
			"body":"unexpected note data"
		}`)
	})
	ownerPath := filepath.Join(t.TempDir(), "owner.token")
	if err := os.WriteFile(ownerPath, []byte("owner-demo\n"), 0o600); err != nil {
		t.Fatal(err)
	}
	var out bytes.Buffer
	if err := adminCommand(t.Context(), client, []string{"--owner-token-file", ownerPath, "notes", "status"}, &out); err != nil {
		t.Fatal(err)
	}
	want := `stream: stream-example
recorded day: 2026-12-01
clock day: 2027-01-02
observed day: 2027-01-03
days: 30
versions: 100
notes enabled: 1
recovery pending: 0
count pending: 1
isolated empty repositories: 1
isolated repositories with notes: 2
isolated empty accounts: 3
isolated accounts with notes: 4
pending purges: 5
pending retirements: 6
`
	if got := out.String(); got != want {
		t.Fatalf("status = %q, want %q", got, want)
	}
}

func TestAdminNotesConfirmDaySendsTheExactProof(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, r *http.Request) {
		if r.Method != "POST" || r.URL.Path != "/v1/admin/notes/confirm-day" {
			t.Errorf("%s %s", r.Method, r.URL.Path)
		}
		var body map[string]string
		if err := json.NewDecoder(r.Body).Decode(&body); err != nil {
			t.Error(err)
		}
		if len(body) != 3 || body["stream"] != "stream-example" || body["previous_day"] != "2026-12-01" || body["day"] != "2027-01-03" {
			t.Errorf("unexpected confirmation request: %v", body)
		}
		_, _ = io.WriteString(w, `{"stream":"stream-example","recorded_day":"2027-01-03"}`)
	})
	var out bytes.Buffer
	args := []string{"notes", "confirm-day", "--stream", "stream-example", "--previous-day", "2026-12-01", "--day", "2027-01-03"}
	if err := adminCommand(t.Context(), client, args, &out); err != nil {
		t.Fatal(err)
	}
	if got, want := out.String(), "stream: stream-example\nrecorded day: 2027-01-03\n"; got != want {
		t.Fatalf("confirmation = %q, want %q", got, want)
	}
}

func TestAdminNotesRefusalsPrintNoReport(t *testing.T) {
	for _, test := range []struct {
		name   string
		args   []string
		status int
		body   string
		code   string
	}{
		{"status forbidden", []string{"notes", "status"}, http.StatusForbidden, `{"error":{"code":"forbidden","message":"owner required"}}`, "forbidden"},
		{"confirmation stale", []string{"notes", "confirm-day", "--stream", "stale", "--previous-day", "2026-12-01", "--day", "2027-01-03"}, http.StatusConflict, `{"error":{"code":"stale_stream","message":"hub stream changed"}}`, "stale_stream"},
	} {
		t.Run(test.name, func(t *testing.T) {
			client := tokenClient(t, func(w http.ResponseWriter, _ *http.Request) {
				w.WriteHeader(test.status)
				_, _ = io.WriteString(w, test.body)
			})
			var out bytes.Buffer
			err := adminCommand(t.Context(), client, test.args, &out)
			var hubErr *hubclient.Error
			if !errors.As(err, &hubErr) || hubErr.Code != test.code || out.Len() != 0 {
				t.Fatalf("error = %v, output = %q", err, out.String())
			}
		})
	}
}

func TestAdminNotesConfirmDayRequiresTheExpectedAcknowledgement(t *testing.T) {
	client := tokenClient(t, func(w http.ResponseWriter, _ *http.Request) {
		_, _ = io.WriteString(w, `{"stream":"stream-example","recorded_day":"2026-12-01"}`)
	})
	var out bytes.Buffer
	args := []string{"notes", "confirm-day", "--stream", "stream-example", "--previous-day", "2026-12-01", "--day", "2027-01-03"}
	err := adminCommand(t.Context(), client, args, &out)
	if err == nil || err.Error() != "hub did not confirm the requested note day" || out.Len() != 0 {
		t.Fatalf("error = %v, output = %q", err, out.String())
	}
}

func TestAdminNotesUsageRejectsInvalidSyntaxBeforeSending(t *testing.T) {
	client := tokenClient(t, func(_ http.ResponseWriter, r *http.Request) {
		t.Errorf("invalid notes command reached %s", r.URL.Path)
	})
	prefix := []string{"notes", "confirm-day", "--stream", "stream-example"}
	for _, args := range [][]string{
		{"notes"},
		{"notes", "bogus"},
		{"notes", "status", "extra"},
		{"notes", "confirm-day", "--bogus"},
		{"notes", "confirm-day", "--previous-day", "2026-12-01", "--day", "2027-01-03"},
		slices.Concat(prefix, []string{"--day", "2027-01-03"}),
		slices.Concat(prefix, []string{"--previous-day", "2026-12-01"}),
		slices.Concat(prefix, []string{"--previous-day", "2026-12-01", "--day", "2027-02-29"}),
		slices.Concat(prefix, []string{"--previous-day", "2026-12-01", "--day", "2027-01-03", "extra"}),
	} {
		if err := adminCommand(t.Context(), client, args, io.Discard); err == nil || err.Error() != adminUsage {
			t.Errorf("%v: %v", args, err)
		}
	}
}

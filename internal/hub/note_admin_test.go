package hub

import (
	"bytes"
	"context"
	"database/sql"
	"encoding/json"
	"log"
	"net/http"
	"net/http/httptest"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func TestNoteAdminRequiresOwnerBeforeReadingBody(t *testing.T) {
	h, _ := machineHTTPTestHub(t)
	token, err := h.store.AddHostToken(t.Context(), "workstation", "workstation")
	if err != nil {
		t.Fatal(err)
	}
	h.MaxRequestBytes = 1

	for _, route := range []struct{ method, path string }{
		{http.MethodGet, noteAdminStatusPath},
		{http.MethodHead, noteAdminStatusPath},
		{http.MethodPost, noteAdminConfirmDayPath},
	} {
		for _, caller := range []struct {
			bearer string
			status int
		}{
			{"", http.StatusUnauthorized},
			{"Bearer unknown", http.StatusUnauthorized},
			{"Bearer " + token, http.StatusForbidden},
		} {
			r := httptest.NewRequestWithContext(t.Context(), route.method, "http://iris.test"+route.path, strings.NewReader("oversized"))
			r.Header.Set("Authorization", caller.bearer)
			w := httptest.NewRecorder()
			h.ServeHTTP(w, r)
			if w.Code != caller.status {
				t.Fatalf("%s %s got status %d, want %d: %s", route.method, route.path, w.Code, caller.status, w.Body)
			}
		}
	}
}

func TestNoteAdminStatusDoesNotUseWriterOrExposeNames(t *testing.T) {
	h, file := machineHTTPTestHub(t)
	const activeName, revokedName = "status-client", "private-revoked-workstation"
	active, err := h.store.AddHostToken(t.Context(), activeName, "workstation")
	if err != nil {
		t.Fatal(err)
	}
	revoked, err := h.store.AddHostToken(t.Context(), revokedName, "another-workstation")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := h.store.RevokeToken(t.Context(), revokedName); err != nil {
		t.Fatal(err)
	}

	consoleDB(t, file, "INSERT INTO Repository(id,root_commit) VALUES('private-project','root')")
	consoleDB(t, file, "UPDATE RepositoryNoteScope SET isolated=1,mcp_read=0,mcp_update=0,sharing_review=1 WHERE repository_id='private-project'")
	consoleDB(t, file, `INSERT INTO ScopedNote(id,repository_id,kind,name,head_sequence,last_recorded_ms,floor_ms)
 VALUES('nt_private','private-project','handoff','private-task',1,1,0)`)
	consoleDB(t, file, `INSERT INTO NoteRevision(note_id,sequence,recorded_ms,valid_from_ms,body,author_kind,author_id)
 VALUES('nt_private',1,1,1,'private body','person','private author')`)

	var logs bytes.Buffer
	h.Log = log.New(&logs, "", 0)
	db, err := sql.Open("sqlite", file)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = db.Close() }()
	db.SetMaxOpenConns(1)
	if _, err := db.Exec("BEGIN IMMEDIATE"); err != nil {
		t.Fatal(err)
	}

	statusRequest := func(ctx context.Context, method, token string) *httptest.ResponseRecorder {
		r := httptest.NewRequestWithContext(ctx, method, "http://iris.test"+noteAdminStatusPath, nil)
		r.Header.Set("Authorization", "Bearer "+token)
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		return w
	}
	ctx, cancel := context.WithTimeout(t.Context(), 2*time.Second)
	defer cancel()
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		for _, caller := range []struct {
			token string
			want  int
		}{
			{"local-owner", http.StatusOK},
			{active, http.StatusForbidden},
			{revoked, http.StatusUnauthorized},
		} {
			w := statusRequest(ctx, method, caller.token)
			if w.Code != caller.want || ctx.Err() != nil {
				t.Fatalf("%s status %d, want %d (context %v): %s", method, w.Code, caller.want, ctx.Err(), w.Body)
			}
			if method == http.MethodGet && caller.want == http.StatusOK && !strings.Contains(w.Body.String(), `"isolated_repositories_with_notes":1`) {
				t.Fatalf("status omitted the aggregate: %s", w.Body)
			}
			if method == http.MethodGet && caller.token == revoked && !strings.Contains(w.Body.String(), "invalid or revoked bearer token") {
				t.Fatalf("revoked token did not receive the generic refusal: %s", w.Body)
			}
			for _, secret := range []string{"private-project", "private-task", "private body", "private author", revokedName} {
				if strings.Contains(w.Body.String(), secret) {
					t.Fatalf("status leaked %q: %s", secret, w.Body)
				}
			}
		}
	}
	if strings.Contains(logs.String(), revokedName) {
		t.Fatalf("status refusal identified the revoked token: %s", &logs)
	}
	if _, err := db.Exec("ROLLBACK"); err != nil {
		t.Fatal(err)
	}

	// Repeat with an available writer so accidental token accounting would
	// succeed and show up in the inventory.
	for _, method := range []string{http.MethodGet, http.MethodHead} {
		if w := statusRequest(t.Context(), method, active); w.Code != http.StatusForbidden {
			t.Fatalf("%s without the writer lock: status %d, want 403", method, w.Code)
		}
	}
	inventory := machineHTTPTestRequest(t, h, "local-owner", http.MethodGet, "/v1/tokens", nil, http.StatusOK)
	var activeEntry map[string]any
	for _, entry := range inventory["tokens"].([]any) {
		if token := entry.(map[string]any); token["name"] == activeName {
			activeEntry = token
		}
	}
	if activeEntry["requests"] != float64(0) || activeEntry["last_used_ms"] != nil {
		t.Fatalf("status refusal recorded token use or lost the token: %v", activeEntry)
	}

	canceled, stop := context.WithCancel(t.Context())
	stop()
	if w := statusRequest(canceled, http.MethodGet, "local-owner"); w.Code != http.StatusBadRequest {
		t.Fatalf("failed status snapshot got %d: %s", w.Code, w.Body)
	}
}

func TestNoteAdminConfirmDay(t *testing.T) {
	clock := newLockedClock(time.Date(2027, time.January, 1, 12, 0, 0, 0, time.UTC))
	s, err := store.Open(filepath.Join(t.TempDir(), "hub.db"), clock)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = s.Close() })
	h := New(s, "local-owner", []string{"iris.test"})
	if _, err := s.EnableNotes(t.Context(), store.NoteLimits{Days: 1}); err != nil {
		t.Fatal(err)
	}
	clock.Advance(48 * time.Hour)

	status := machineHTTPTestRequest(t, h, "local-owner", http.MethodGet, noteAdminStatusPath, nil, http.StatusOK)
	if status["recorded_day"] != "2027-01-01" || status["clock_day"] != "2027-01-03" ||
		status["observed_day"] != "2027-01-03" || status["days"] != float64(1) || status["notes_enabled"] != true {
		t.Fatalf("incorrect proposed day: %v", status)
	}

	for _, bad := range []struct {
		body string
		want int
	}{
		{`null`, http.StatusBadRequest},
		{`{"stream":"x","previous_day":"2027-01-01","day":"2027-01-03","extra":"untrusted marker"}`, http.StatusBadRequest},
		{`{"stream":"x","stream":"untrusted marker","previous_day":"2027-01-01","day":"2027-01-03"}`, http.StatusBadRequest},
		{`{"stream":"x","previous_day":"2027-01-01","day":"2027-01-03"} {}`, http.StatusBadRequest},
		{strings.Repeat("x", noteAdminConfirmDayBodyLimit+1), http.StatusRequestEntityTooLarge},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://iris.test"+noteAdminConfirmDayPath, strings.NewReader(bad.body))
		r.Header.Set("Authorization", "Bearer local-owner")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != bad.want || strings.Contains(w.Body.String(), "untrusted marker") {
			t.Fatalf("invalid confirmation got status %d, want %d: %s", w.Code, bad.want, w.Body)
		}
	}

	input := store.NoteDayInput{
		Stream:      status["stream"].(string),
		PreviousDay: status["recorded_day"].(string),
		Day:         status["observed_day"].(string),
	}
	payload, err := json.Marshal(input)
	if err != nil {
		t.Fatal(err)
	}
	t.Run("respects the smaller hub body limit", func(t *testing.T) {
		if len(payload) < 2 || len(payload) >= noteAdminConfirmDayBodyLimit {
			t.Fatalf("confirmation payload must fit within the route limit: %d bytes", len(payload))
		}
		oldLimit := h.MaxRequestBytes
		h.MaxRequestBytes = int64(len(payload) - 1)
		defer func() { h.MaxRequestBytes = oldLimit }()

		refusal := machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, noteAdminConfirmDayPath, input, http.StatusRequestEntityTooLarge)
		failure := refusal["error"].(map[string]any)
		if failure["code"] != "too_large" || failure["details"].(map[string]any)["limit"] != "request_body_limit" {
			t.Fatalf("wrong body limit refusal: %v", refusal)
		}
		after := machineHTTPTestRequest(t, h, "local-owner", http.MethodGet, noteAdminStatusPath, nil, http.StatusOK)
		if after["recorded_day"] != input.PreviousDay {
			t.Fatalf("oversized confirmation changed the recorded day: %v", after)
		}
	})
	for _, site := range []struct{ host, origin string }{
		{"untrusted.test", ""},
		{"iris.test", "https://untrusted.test"},
	} {
		r := httptest.NewRequestWithContext(t.Context(), http.MethodPost, "http://iris.test"+noteAdminConfirmDayPath, bytes.NewReader(payload))
		r.Host = site.host
		r.Header.Set("Origin", site.origin)
		r.Header.Set("Authorization", "Bearer local-owner")
		w := httptest.NewRecorder()
		h.ServeHTTP(w, r)
		if w.Code != http.StatusUnauthorized {
			t.Fatalf("untrusted Host/Origin accepted: %d %s", w.Code, w.Body)
		}
	}
	stale := input
	stale.Stream = "previous-stream"
	refusal := machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, noteAdminConfirmDayPath, stale, http.StatusConflict)
	if refusal["error"].(map[string]any)["code"] != "stale_stream" {
		t.Fatalf("wrong stream refusal: %v", refusal)
	}
	result := machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, noteAdminConfirmDayPath, input, http.StatusOK)
	if result["stream"] != input.Stream || result["recorded_day"] != input.Day || len(result) != 2 {
		t.Fatalf("confirmed day = %v", result)
	}
	refusal = machineHTTPTestRequest(t, h, "local-owner", http.MethodPost, noteAdminConfirmDayPath, input, http.StatusConflict)
	details := refusal["error"].(map[string]any)["details"].(map[string]any)
	if details["reason"] != "day_changed" {
		t.Fatalf("confirmation replay refusal: %v", refusal)
	}
}

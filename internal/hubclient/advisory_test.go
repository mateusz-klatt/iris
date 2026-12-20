package hubclient

import (
	"encoding/json"
	"testing"
)

// An older guard decodes only message. An advisory-only body leaves that empty,
// so the old guard allows the commit. A refusal stays in message either way.
func TestAnOlderGuardIgnoresAdvisories(t *testing.T) {
	body := []byte(`{"message":"","advisories":[{"path":"a.go","holder":"codex","worktree":"/wt","branch":"main","repository_id":"rp","fence":7}]}`)
	var old struct {
		Message string `json:"message"`
	}
	if err := json.Unmarshal(body, &old); err != nil || old.Message != "" {
		t.Fatal(old, err)
	}
	var now CheckResponse
	if err := json.Unmarshal(body, &now); err != nil || now.Message != "" || len(now.Advisories) != 1 || now.Advisories[0].Fence != 7 || now.Advisories[0].Path != "a.go" {
		t.Fatal(now, err)
	}
	refused := []byte(`{"message":"held","advisories":[{"path":"b.go","holder":"codex"}]}`)
	if err := json.Unmarshal(refused, &old); err != nil || old.Message != "held" {
		t.Fatal(old, err)
	}
	if err := json.Unmarshal(refused, &now); err != nil || now.Message != "held" || len(now.Advisories) != 1 {
		t.Fatal(now, err)
	}
}

// A hub that caps the conflict list adds conflict_count. A guard from before
// that field still reads message and the conflicts it was given.
func TestAnOlderGuardIgnoresABoundedConflictList(t *testing.T) {
	body := []byte(`{"message":"held","conflicts":[{"path":"a.go"}],"conflict_count":140,"conflicts_truncated":true,"advisory_count":130,"advisories_truncated":true}`)
	var old struct {
		Message   string  `json:"message"`
		Conflicts []Claim `json:"conflicts"`
	}
	if err := json.Unmarshal(body, &old); err != nil || old.Message != "held" || len(old.Conflicts) != 1 || old.Conflicts[0].Path != "a.go" {
		t.Fatal(old, err)
	}
	var now CheckResponse
	if err := json.Unmarshal(body, &now); err != nil || now.Message != "held" || now.ConflictCount == nil || *now.ConflictCount != 140 || !now.ConflictsTruncated ||
		now.AdvisoryCount == nil || *now.AdvisoryCount != 130 || !now.AdvisoriesTruncated || len(now.Conflicts) != 1 {
		t.Fatal(now, err)
	}
}

func TestTouchReportsAnAdvisoryAsAnAllow(t *testing.T) {
	var out TouchResponse
	body := []byte(`{"action":"allow","message":"overlap","advisories":[{"path":"a.go","holder":"codex","worktree":"/wt","branch":"main","repository_id":"rp","fence":7}]}`)
	if err := json.Unmarshal(body, &out); err != nil || out.Action != "allow" || out.Message != "overlap" ||
		len(out.Advisories) != 1 || out.Advisories[0] != (Advisory{Path: "a.go", Holder: "codex", Worktree: "/wt", Branch: "main", RepositoryID: "rp", Fence: 7}) {
		t.Fatal(out, err)
	}
}

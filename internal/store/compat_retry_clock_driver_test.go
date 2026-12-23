//go:build compat

package store

import (
	"encoding/json"
	"os"
	"testing"
	"time"
)

// retryClockHandover is what this hub and an older one tell each other about the database that they
// use in turn.
type retryClockHandover struct {
	Database     string `json:"database"`
	WallMS       int64  `json:"wall_ms"`
	AccessToken  string `json:"access_token"`
	RepositoryID string `json:"repository_id"`
	Agent        string `json:"agent"`
	Subject      string `json:"subject"`
	Body         string `json:"body"`

	// What the older hub did: how many records its sweep removed, and what it answered to the same
	// words at once and ten minutes later.
	Swept  int64  `json:"swept"`
	AtOnce string `json:"at_once"`
	Later  string `json:"later"`
}

// TestCompatRetryClockDriver is the older hub. It is built into the tests of v1.0.0, so it may use
// only what that version has.
func TestCompatRetryClockDriver(t *testing.T) {
	file := os.Getenv("IRIS_COMPAT_RETRY_HANDOVER")
	if file == "" {
		t.Skip("invoked by TestCompatAnOlderHubSendsAndSweepsOnTheRetryClockSchema")
	}
	raw, err := os.ReadFile(file)
	if err != nil {
		t.Fatal(err)
	}
	var h retryClockHandover
	if err = json.Unmarshal(raw, &h); err != nil {
		t.Fatal(err)
	}
	clock := &fakeClock{wall: time.UnixMilli(h.WallMS)}
	s, err := Open(h.Database, clock)
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = s.Close() }()
	s.EnableConnectorSend()
	send := func() string {
		t.Helper()
		out, err := s.CallAuthorized(t.Context(), ConnectorPrincipalFor(h.AccessToken, connectorTestResource), "ui_messages",
			Request{RepositoryID: h.RepositoryID, To: []string{h.Agent}, Subject: h.Subject, Body: h.Body})
		if err != nil {
			t.Fatal(err)
		}
		return out["message_id"].(string)
	}
	removed, err := s.Sweep(t.Context())
	if err != nil {
		t.Fatal(err)
	}
	h.Swept = removed["operations"]
	h.AtOnce = send()
	clock.advance(connectorSendWindow)
	h.Later = send()
	h.WallMS = clock.wall.UnixMilli()
	if raw, err = json.Marshal(h); err != nil {
		t.Fatal(err)
	}
	if err = os.WriteFile(file, raw, 0o600); err != nil {
		t.Fatal(err)
	}
}

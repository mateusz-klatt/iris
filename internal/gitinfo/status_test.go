package gitinfo

import (
	"context"
	"testing"
	"time"
)

func TestStatusAttemptReportsStartAndWaitSeparatelyFromDeadlineEvidence(t *testing.T) {
	startedAt := time.Unix(1, 0)
	ctx, cancel := context.WithDeadline(t.Context(), startedAt.Add(time.Minute))
	defer cancel()

	var attempt Attempt
	events := ""
	attempt.ObserveProcess(func() {
		events += "start "
		if !attempt.Started() || attempt.Allowance() != time.Minute {
			t.Fatalf("callback before start evidence was published")
		}
	}, func() {
		events += "wait"
	})
	attempt.Begin(ctx, startedAt)
	attempt.finish(false)
	if events != "start wait" || attempt.Ended() {
		t.Fatalf("deadline stop: events = %q, ended = %v", events, attempt.Ended())
	}
	events = ""
	attempt.End()
	if events != "wait" || !attempt.Ended() {
		t.Fatalf("completed wait: events = %q, ended = %v", events, attempt.Ended())
	}
}

func TestPorcelainPaths(t *testing.T) {
	out, err := ParseStatus([]byte("R  new name\x00old\nname\x00?? untracked\x00 D gone\x00"))
	if err != nil {
		t.Fatal(err)
	}
	for _, p := range []string{"new name", "old\nname", "untracked", "gone"} {
		if out[p] == "" {
			t.Fatalf("missing %q: %v", p, out)
		}
	}
	if _, err = ParseStatus([]byte("R  missing\x00")); err == nil {
		t.Fatal("truncated rename accepted")
	}
}

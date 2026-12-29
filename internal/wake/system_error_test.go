package wake

import (
	"context"
	"encoding/json"
	"errors"
	"io"
	"os"
	"slices"
	"testing"
	"time"

	"github.com/mateusz-klatt/iris/internal/hubclient"
)

func TestSystemErrorWakesOncePerMailAcrossRestart(t *testing.T) {
	binary := commandBinary(t)
	for _, caseName := range []string{"queued turn fails again", "queue refused"} {
		t.Run(caseName, func(t *testing.T) {
			e, resolver, source, now := newEngineTest(t)
			scenario := commandScenario{VersionOut: "codex-cli 0.180.0\n", Out: commandAccept + "\n"}
			if caseName == "queue refused" {
				scenario.Out, scenario.Err, scenario.Exit = "", commandReject+"\n", 1
			}
			cmds, argv, _ := commandSetup(t, binary, scenario)
			cmds.idleRead = func(context.Context, string) (bool, string) { return true, "systemError" }
			e.commands, e.clientVersion = cmds, func() string { return "0.180.0" }

			for _, mail := range []int64{7, 8} {
				source.read.Attention.Identity.Cursor = mail
				res := e.step(t.Context())
				doc := mustSnapshot(t, e.store).Document
				if doc.mark().Cursor != mail || len(doc.Attempts) != 1 {
					t.Fatalf("mail %d got %d reservations at cursor %d", mail, len(doc.Attempts), doc.mark().Cursor)
				}
				if caseName == "queued turn fails again" {
					if !res.FileWait || doc.Attempts[0].Answer != "submitted" {
						t.Fatalf("mail %d was not submitted: %s", mail, doc.Attempts[0].Answer)
					}
					// Codex started this turn and its prompt hook consumed the guard.
					// The turn then fails and the next status read still says systemError.
					doc.Attempts[0].ConsumedMS = now.UnixMilli()
					writeState(t, e.store, doc)
				} else if res != (stepResult{}) || doc.Attempts[0].Answer != "failed" || doc.outstanding() != nil {
					t.Errorf("known queue refusal should spend this mail's single attempt: %+v", res)
				}
				*now = now.Add(time.Hour)
				restarted := *e
				restarted.hookSeen = false
				restarted.cursor, restarted.stream = 0, ""
				restarted.store = newStateStore(e.store.sessions, e.target.SessionID)
				e = &restarted
				e.step(t.Context())
				if got := mustSnapshot(t, e.store).Document; len(got.Attempts) != 1 || got.Attempts[0].ID != doc.Attempts[0].ID {
					t.Errorf("restart granted another attempt for mail %d", mail)
				}
			}
			if resolver.starts != 2 {
				t.Errorf("want one attempt for each of two mails, got %d", resolver.starts)
			}
			trace, err := os.Open(argv)
			if err != nil {
				t.Fatal(err)
			}
			defer func() { _ = trace.Close() }()
			decode := json.NewDecoder(trace)
			queued := 0
			for {
				var cmd commandRecord
				err := decode.Decode(&cmd)
				if errors.Is(err, io.EOF) {
					break
				}
				if err != nil {
					t.Fatal(err)
				}
				if cmd.Args[0] == "queue" {
					queued++
					if len(cmd.Args) != 5 || !slices.Equal(cmd.Args[:4], []string{"queue", "--thread", commandSession, "--message"}) {
						t.Error("systemError did not queue to the exact thread without resume")
					}
				}
			}
			if queued != 2 {
				t.Errorf("native queue ran %d times, want two", queued)
			}
		})
	}
}

func TestSystemErrorRechecksPendingMailBeforeQueue(t *testing.T) {
	e, resolver, source, _ := newEngineTest(t)
	cmds, _, _ := commandSetup(t, commandBinary(t), commandScenario{VersionOut: "codex-cli " + commandVersion + "\n", Out: commandAccept + "\n"})
	e.commands = cmds
	cmds.idleRead = func(context.Context, string) (bool, string) {
		source.read.Attention.Identity = hubclient.Identity{Known: true}
		return true, "systemError"
	}
	if got := e.step(t.Context()); got != (stepResult{}) || resolver.starts != 0 || mustSnapshot(t, e.store).Present || e.reason != hubclient.WakeReady {
		t.Fatalf("mail fetched during status check should clear the wake: %+v, reason %q", got, e.reason)
	}
}

func TestSystemErrorNoLongerShowsAnOldPreflightFailure(t *testing.T) {
	body := []byte(`{"version":1,"rev":1,"client":"codex","attempts":[],"last_failure":{"at_ms":10,"detail":"Codex thread reports a failed turn"}}`)
	got := inspectDocument("wake", body)
	if got.Status != "usable" || got.FailureMS != 0 || got.FailureReason != "" {
		t.Fatalf("obsolete failed-turn blocker: %+v", got)
	}
}

func TestSystemErrorDoesNotRetryAnEarlierIdleQueueRefusal(t *testing.T) {
	e, resolver, _, now := newEngineTest(t)
	cmds, _, _ := commandSetup(t, commandBinary(t), commandScenario{
		VersionOut: "codex-cli " + commandVersion + "\n", Err: commandReject + "\n", Exit: 1,
	})
	e.commands = engineIdle(cmds)
	if got := e.step(t.Context()); got != engineDue(*now, time.Minute) || resolver.starts != 1 {
		t.Fatalf("idle queue did not return its normal retry slot: %+v", got)
	}
	*now = now.Add(time.Hour)
	cmds.idleRead = func(context.Context, string) (bool, string) { return true, "systemError" }
	if got := e.step(t.Context()); got != (stepResult{}) || resolver.starts != 1 {
		t.Fatalf("systemError retried the prior attempt for unchanged mail: %+v", got)
	}
}

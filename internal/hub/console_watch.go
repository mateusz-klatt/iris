package hub

import (
	"context"
	"encoding/json"
	"net/http"
	"time"

	"github.com/mateusz-klatt/iris/internal/store"
)

func (h *Hub) consoleWatch(w http.ResponseWriter, r *http.Request, p store.Principal, accountID string) {
	quota := principal{digest: "console:" + accountID}
	if !h.reserveSocket(w, quota) {
		return
	}
	defer h.releaseSocket(quota)
	conn, err := h.acceptSocket(w, r, nil)
	if err != nil {
		return
	}
	defer func() { _ = conn.CloseNow() }()
	ctx, cancel := context.WithCancel(conn.CloseRead(r.Context()))
	defer cancel()
	wakes, release := h.subscribeStreams()
	defer release()
	// One observer owns admission and revocation, including while the network
	// writer is stalled. The latest scoped revision is enough for a UI refresh;
	// it is enqueued only after its admission transaction has committed.
	frames := make(chan map[string]any, 1)
	done := make(chan struct{})
	go func() {
		defer close(done)
		previous := int64(-1)
		for {
			changes := wakes.consoles.Changes()
			var admitted map[string]any
			// The callback copies data only. A failed COMMIT must not queue it.
			err := h.admitConsoleFrame(ctx, p, func(frame map[string]any) error { admitted = frame; return nil })
			if err != nil {
				_ = conn.CloseNow()
				cancel()
				return
			}
			cursor := admitted["cursor"].(int64)
			if cursor != previous {
				select {
				case frames <- admitted:
				default:
					// Coalesce queued UI revisions, never Execution event pages.
					select {
					case <-frames:
					default:
					}
					// This observer is the only producer. Either it removed the
					// old frame or the writer already did, so this cannot block.
					frames <- admitted
				}
				previous = cursor
			}
			select {
			case <-ctx.Done():
				return
			case <-changes:
			}
		}
	}()
	defer func() { cancel(); <-done }()
	pings := time.NewTicker(h.pingInterval())
	defer pings.Stop()
	announced := false
	var lastMail, lastVisible, lastToYou int64
	for {
		select {
		case <-ctx.Done():
			return
		case admitted := <-frames:
			// The first snapshot is only "changed". A later change in the mail
			// that names this person, in the person's mail counter, or in mail
			// the account can see, is its own frame, then the revision frame.
			// Mail that names the person comes first, so a console that also
			// alerts for the other two knows to alert once. None of the frames carries
			// another counter or any message.
			mail := admitted["person_mail"].(int64)
			visible := admitted["visible_mail"].(int64)
			toYou := admitted["mail_to_you"].(int64)
			cursor := admitted["cursor"].(int64)
			payloads := []map[string]any{}
			if announced && toYou != lastToYou {
				payloads = append(payloads, map[string]any{"cursor": toYou, "kind": "mail_to_you"})
			}
			if announced && mail != lastMail {
				payloads = append(payloads, map[string]any{"cursor": mail, "kind": "person_mail"})
			}
			if announced && visible != lastVisible {
				payloads = append(payloads, map[string]any{"cursor": visible, "kind": "visible_mail"})
			}
			announced = true
			lastMail = mail
			lastVisible = visible
			lastToYou = toYou
			payloads = append(payloads, map[string]any{"cursor": cursor, "kind": "changed"})
			for _, payload := range payloads {
				raw, _ := json.Marshal(payload)
				if h.writeSocket(ctx, conn, raw) != nil {
					return
				}
			}
		case <-pings.C:
			if !h.ping(ctx, conn) {
				return
			}
		}
	}
}

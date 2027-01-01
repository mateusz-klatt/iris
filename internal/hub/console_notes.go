package hub

import (
	"net/http"
	"strings"

	"github.com/mateusz-klatt/iris/internal/store"
)

// noteOperations are the console's note routes (ADR 057), named as their path below /v1/ui/ and
// as the operation of Store.Notes. Preferences belong to one account, so they have no sharing.
var noteOperations = map[string]bool{
	"handoffs/list": true, "handoffs/read": true, "handoffs/history": true,
	"handoffs/record": true, "handoffs/correct": true, "handoffs/withdraw": true,
	"handoffs/delete/preview": true, "handoffs/delete": true, "handoffs/sharing": true,
	"handoffs/purge/preview": true, "handoffs/purge": true,
	"preferences/list": true, "preferences/read": true, "preferences/history": true,
	"preferences/record": true, "preferences/correct": true, "preferences/withdraw": true,
	"preferences/delete/preview": true, "preferences/delete": true,
	"preferences/purge/preview": true, "preferences/purge": true,
}

// noteOperation names the note operation of a request. Reads are POSTs too: a proxy logs the
// address of a request, and a task name must not get there.
func noteOperation(r *http.Request) (string, bool) {
	operation := strings.TrimPrefix(r.URL.Path, "/v1/ui/")
	return operation, r.Method == http.MethodPost && noteOperations[operation]
}

// consoleNotes passes one note operation to the store, which decides every right. It logs nothing:
// the request and the answer hold text that people and sessions wrote.
func (h *Hub) consoleNotes(w http.ResponseWriter, r *http.Request, p store.Principal, operation string) {
	// The CSRF token of an ended session still matches its cookie. Check the session itself before
	// the form of the request, so that only a signed-in caller learns anything about the form.
	if _, err := h.store.ConsoleSessionAccount(r.Context(), p.SessionDigest); err != nil {
		writeError(w, err)
		return
	}
	var input store.NoteRequest
	if !consoleDecode(w, r, &input) {
		return
	}
	out, err := h.console.notes(h.store, store.WithAuthorization(r.Context(), p), operation, input)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, out)
}

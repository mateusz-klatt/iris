package hub

import (
	"net/http"
	"time"

	"github.com/coder/websocket"
	"github.com/mateusz-klatt/iris/internal/store"
)

// A person adds a computer of their own (ADR 051). The console makes a code that works once and for
// a few minutes. iris setup --enroll sends it to enrollPath and gets the computer's host ID and its
// token. So the console never shows the token, which lasts.
const enrollPath = "/v1/enroll"

// EnableHostSelfRegister lets a signed-in person add a computer of their own (iris serve
// --host-self-register, ADR 051). Configure it before serving.
func (h *Hub) EnableHostSelfRegister() { h.hostSelfRegister = true }

// enrollRequest is whether r is a computer that sends its code. It has no token yet, so this route
// takes none. Without the switch it is an ordinary unknown path, as on a hub of an earlier release.
func (h *Hub) enrollRequest(r *http.Request) bool {
	return h.hostSelfRegister && r.Method == http.MethodPost && r.URL.Path == enrollPath
}

// hubURL is the address that --public-url names for this hub. Without one it is empty, and the
// console shows its own origin.
func (h *Hub) hubURL() string {
	if h.publicURL == nil {
		return ""
	}
	return "https://" + h.publicURL.Host
}

// hostAdd makes a code for one computer of the signed-in person. It asks for their current password,
// because the computer's token outlives a session at an unlocked browser. The label is checked first,
// so a mistake in the form does not use up a password attempt.
func (h *Hub) hostAdd(w http.ResponseWriter, r *http.Request, p store.Principal) {
	if !h.hostSelfRegister {
		writeError(w, &store.Error{Code: "not_found", Message: "unknown console route"})
		return
	}
	account, err := h.store.ConsoleSessionAccount(r.Context(), p.SessionDigest)
	if err != nil {
		writeError(w, err)
		return
	}
	var input struct {
		Label   string `json:"label"`
		Current string `json:"current_password"`
	}
	if !consoleDecode(w, r, &input) {
		return
	}
	if err = store.ValidateHostLabel(input.Label); err != nil {
		writeError(w, err)
		return
	}
	if !h.consoleCurrentPassword(w, account, input.Current) {
		return
	}
	enrollment, code, err := h.store.CreateHostEnrollment(r.Context(), p, account, input.Label)
	if err != nil {
		writeError(w, err)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, struct {
		store.HostEnrollment
		Code   string `json:"code"`
		HubURL string `json:"hub_url,omitempty"`
	}{enrollment, code, h.hubURL()})
}

// logEnrollRefusal logs at most one refused computer-enrollment line per minute, carrying how
// many refusals were suppressed since the previous line so an unauthenticated flood stays visible
// to the operator without filling the log (#864, point 19). It logs fixed reason tokens only,
// never the submitted code or body.
func (h *Hub) logEnrollRefusal(r *http.Request, reason string) {
	h.enrollLogMu.Lock()
	now := h.now()
	if now.Before(h.enrollRefusalLogUntil) {
		h.enrollRefusalsDropped++
		h.enrollLogMu.Unlock()
		return
	}
	h.enrollRefusalLogUntil = now.Add(time.Minute)
	suppressed := h.enrollRefusalsDropped
	h.enrollRefusalsDropped = 0
	h.enrollLogMu.Unlock()
	if suppressed == 0 {
		h.logger().Printf("host enrollment refused: peer=%q reason=%q", r.RemoteAddr, reason)
		return
	}
	h.logger().Printf("host enrollment refused: peer=%q reason=%q suppressed=%d", r.RemoteAddr, reason, suppressed)
}

// hostEnroll gives a computer its host ID and its token for a code. A browser has no part in it, so
// a console session is refused.
func (h *Hub) hostEnroll(w http.ResponseWriter, r *http.Request) {
	if len(r.CookiesNamed(consoleCookieName)) != 0 {
		h.logEnrollRefusal(r, "console_cookie")
		writeError(w, &store.Error{Code: "forbidden", Message: "a console session cannot use an enrollment code"})
		return
	}
	var input struct {
		Code string `json:"code"`
	}
	if !decodeTokenInput(r, &input) {
		h.logEnrollRefusal(r, "bad_request")
		writeError(w, &store.Error{Code: "bad_request", Message: "invalid JSON request"})
		return
	}
	hostID, token, err := h.store.RedeemHostEnrollment(r.Context(), input.Code)
	if err != nil {
		h.logEnrollRefusal(r, "enrollment_code")
		writeError(w, err)
		return
	}
	w.Header().Set("Referrer-Policy", "no-referrer")
	writeJSON(w, map[string]any{"host_id": hostID, "token": token})
}

// hostList shows the signed-in person's computers and the codes that still work. Without the switch
// too, because what a person has added they can always see and remove.
func (h *Hub) hostList(w http.ResponseWriter, r *http.Request, p store.Principal) {
	hosts, pending, err := h.store.OwnHosts(r.Context(), p)
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, map[string]any{"hosts": hosts, "enrollments": pending})
}

// hostRemove removes one of the person's computers, or a code that no computer has used.
func (h *Hub) hostRemove(w http.ResponseWriter, r *http.Request, p store.Principal) {
	var input struct {
		Name         string `json:"name"`
		EnrollmentID string `json:"enrollment_id"`
	}
	if !consoleDecode(w, r, &input) {
		return
	}
	if (input.Name == "") == (input.EnrollmentID == "") {
		writeError(w, &store.Error{Code: "bad_request", Message: "name either a computer or an enrollment"})
		return
	}
	var err error
	if input.Name != "" {
		err = h.endToken(func() (string, error) { return h.store.RevokeOwnHost(r.Context(), p, input.Name) })
	} else {
		err = h.store.CancelHostEnrollment(r.Context(), p, input.EnrollmentID)
	}
	if err != nil {
		writeError(w, err)
		return
	}
	writeJSON(w, map[string]any{})
}

// endToken revokes a token, closes the streams that it opened and forgets its wake tickets.
func (h *Hub) endToken(revoke func() (digest string, err error)) error {
	h.mu.Lock()
	defer h.mu.Unlock()
	digest, err := revoke()
	if err != nil {
		return err
	}
	for conn := range h.sockets[digest] {
		go func() { _ = conn.Close(websocket.StatusPolicyViolation, "bearer token revoked") }()
	}
	for key, t := range h.tickets {
		if t.principal.digest == digest {
			delete(h.tickets, key)
		}
	}
	return nil
}

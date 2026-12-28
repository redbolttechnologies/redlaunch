package handler

import "net/http"

const (
	csrfCookieName          = "redlaunch_csrf"
	oauthStateCookieName    = "redlaunch_oauth_state"
	oauthRedirectCookieName = "redlaunch_oauth_redirect"
	sessionCookieName       = "redlaunch_session"
)

// pageToken returns the form token issued to browsers without a CSRF cookie.
func pageToken(h *Handler) string {
	return h.sessions.CurrentCSRFToken(&http.Request{})
}

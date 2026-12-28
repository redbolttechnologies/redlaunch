package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"strings"

	"redlaunch/internal/application"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/store"
	"redlaunch/internal/oauth"
)

// isAPIRequest reports requests that authenticate with an API token or belong to
// the sign-in of an MCP client. Browsers
// never add the Authorization header by themselves, so the session, form token,
// and origin checks do not apply to them.
func isAPIRequest(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/") || oauth.IsMachinePath(parseMCPResource, r.URL.Path)
}

// checksOwnOrigin reports the requests that must not pass the general origin
// check, because an SSH tunnel changes the address of an MCP endpoint.
func checksOwnOrigin(r *http.Request) bool {
	return strings.HasPrefix(r.URL.Path, "/api/") || oauth.IsMCPPath(parseMCPResource, r.URL.Path)
}

// tokenApplication returns the requested application if the token of the
// request has access to it. Otherwise it has already answered.
func (h *Handler) tokenApplication(w http.ResponseWriter, r *http.Request) (application.APIToken, apps.Overview, bool) {
	token, ok := h.authenticateToken(w, r)
	if !ok {
		return token, apps.Overview{}, false
	}
	a, err := h.applications.Get(r.Context(), r.PathValue("name"))
	if err != nil && !errors.Is(err, store.ErrApplicationNotFound) {
		h.logger.Error("read application", "error", err)
		writeAPI(w, http.StatusInternalServerError, "error", "The application could not be read.")
		return token, a, false
	}
	// A limited token does not reveal which other applications exist.
	if token.Scope != application.APITokenScopeManage && (err != nil || token.ApplicationID != a.ID) {
		writeAPI(w, http.StatusForbidden, "error", "This API token has no access to this application.")
		return token, a, false
	}
	if err != nil {
		writeAPI(w, http.StatusNotFound, "error", "The application does not exist.")
		return token, a, false
	}
	return token, a, true
}

// restartThroughAPI starts or restarts the application a token has access to.
func (h *Handler) restartThroughAPI(w http.ResponseWriter, r *http.Request) {
	token, a, ok := h.tokenApplication(w, r)
	if !ok {
		return
	}
	if err := h.applications.Restart(r.Context(), a.Name); err != nil {
		status, message := h.applicationError(err)
		writeAPI(w, status, "error", message)
		return
	}
	h.logger.Info("application restarted through the API", "application", a.Name, "token_id", token.ID)
	status := "running"
	if a.Type == apps.TypeStatic {
		status = "static"
	}
	writeAPI(w, http.StatusOK, "status", status)
}

func (h *Handler) authenticateToken(w http.ResponseWriter, r *http.Request) (application.APIToken, bool) {
	scheme, value, _ := strings.Cut(r.Header.Get("Authorization"), " ")
	if !strings.EqualFold(scheme, "bearer") {
		value = ""
	}
	token, err := h.tokens.Authenticate(r.Context(), value)
	switch {
	case err == nil:
		return token, true
	case errors.Is(err, application.ErrAPITokenExpired):
		writeAPI(w, http.StatusUnauthorized, "error", "This API token has expired.")
	case errors.Is(err, application.ErrAPITokenInvalid):
		w.Header().Set("WWW-Authenticate", "Bearer")
		writeAPI(w, http.StatusUnauthorized, "error", "A valid API token is required.")
	default:
		h.logger.Error("check API token", "error", err)
		writeAPI(w, http.StatusInternalServerError, "error", "The API token could not be checked.")
	}
	return application.APIToken{}, false
}

func writeAPI(w http.ResponseWriter, status int, key, value string) {
	writeAPIValues(w, status, map[string]string{key: value})
}

func writeAPIValues(w http.ResponseWriter, status int, values map[string]string) {
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "application/json")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(values)
}

package oauth

import (
	"encoding/json"
	"errors"
	"net/http"
	"strconv"
	"strings"

	"redlaunch/internal/application"
)

func (e Endpoints) resource(r *http.Request, path string) (application.OAuthResource, string, error) {
	origin, err := e.origin(r)
	if err != nil {
		return application.OAuthResource{}, "", err
	}
	resource, err := e.Parse(origin, origin+path)
	return resource, origin, err
}

func (e Endpoints) protectedResource(w http.ResponseWriter, r *http.Request) {
	path := strings.TrimPrefix(r.URL.Path, ProtectedResourcePrefix)
	resource, origin, err := e.resource(r, path)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"resource":                 resource.URI,
		"authorization_servers":    []string{origin},
		"scopes_supported":         []string{resource.Scope},
		"bearer_methods_supported": []string{"header"},
		"resource_name":            e.Product + " MCP",
	})
}

func challenge(w http.ResponseWriter, resource application.OAuthResource, origin, code string) {
	path := strings.TrimPrefix(resource.URI, origin)
	value := "Bearer resource_metadata=" + strconv.Quote(origin+ProtectedResourcePrefix+path) +
		", scope=" + strconv.Quote(resource.Scope)
	if code != "" {
		value += ", error=" + strconv.Quote(code)
	}
	w.Header().Set("WWW-Authenticate", value)
}

// Authenticate checks a request to an MCP endpoint and returns its access token
// as sent and as stored. The token's scope is that of the endpoint. It answers the request itself when it returns false. Cookies do
// not authenticate these endpoints.
func (e Endpoints) Authenticate(w http.ResponseWriter, r *http.Request) (string, application.APIToken, bool) {
	var none application.APIToken
	resource, origin, err := e.resource(r, r.URL.Path)
	if err != nil {
		http.NotFound(w, r)
		return "", none, false
	}
	w.Header().Set("Cache-Control", "no-store")
	// Validate Origin on every method, including GET/DELETE (the general
	// browser middleware only checks unsafe methods).
	if candidate := r.Header.Get("Origin"); candidate != "" && candidate != origin {
		http.Error(w, "The request origin is not allowed.", http.StatusForbidden)
		return "", none, false
	}
	if r.Method != http.MethodPost {
		w.Header().Set("Allow", "POST")
		http.Error(w, "Only POST is supported.", http.StatusMethodNotAllowed)
		return "", none, false
	}
	plaintext, ok := bearerToken(r)
	if !ok {
		challenge(w, resource, origin, "")
		writeMessage(w, http.StatusUnauthorized, "OAuth Bearer authentication is required.")
		return "", none, false
	}
	token, err := e.Tokens.Authenticate(r.Context(), plaintext)
	if err != nil {
		if errors.Is(err, application.ErrAPITokenInvalid) || errors.Is(err, application.ErrAPITokenExpired) {
			challenge(w, resource, origin, "invalid_token")
			writeMessage(w, http.StatusUnauthorized, "The OAuth access token is invalid or expired. Refresh it or sign in again.")
		} else {
			e.Logger.Error("authenticate MCP token", "error", err)
			writeMessage(w, http.StatusInternalServerError, "The MCP credential could not be checked.")
		}
		return "", none, false
	}
	if err := e.Server.ValidateAccessTokenResource(r.Context(), plaintext, resource.URI); err != nil {
		var protocolError *application.OAuthError
		if !errors.As(err, &protocolError) {
			e.Logger.Error("authorize MCP resource", "error", err)
			writeMessage(w, http.StatusInternalServerError, "The MCP credential could not be checked.")
			return "", none, false
		}
		status, code := http.StatusForbidden, "insufficient_scope"
		if protocolError.Code == application.OAuthErrorInvalidGrant {
			status, code = http.StatusUnauthorized, "invalid_token"
		}
		challenge(w, resource, origin, code)
		writeMessage(w, status, "This credential is not authorized for this MCP resource.")
		return "", none, false
	}
	if token.Scope != resource.Scope || token.ApplicationID != resource.ApplicationID {
		challenge(w, resource, origin, "insufficient_scope")
		writeMessage(w, http.StatusForbidden, "This credential does not have the required scope.")
		return "", none, false
	}
	return plaintext, token, true
}

// bearerToken extracts a Bearer credential. Anything else (missing header,
// wrong scheme, extra material) is rejected without distinguishing cases.
func bearerToken(r *http.Request) (string, bool) {
	fields := strings.Fields(strings.TrimSpace(r.Header.Get("Authorization")))
	if len(fields) != 2 || !strings.EqualFold(fields[0], "bearer") || fields[1] == "" {
		return "", false
	}
	return fields[1], true
}

func writeJSON(w http.ResponseWriter, status int, value any) {
	w.Header().Set("Content-Type", "application/json")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(status)
	_ = json.NewEncoder(w).Encode(value)
}

func writeMessage(w http.ResponseWriter, status int, message string) {
	writeJSON(w, status, map[string]string{"error": message})
}

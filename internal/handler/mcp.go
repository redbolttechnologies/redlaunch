package handler

import (
	"bytes"
	"context"
	"net/http"
	"net/http/httptest"

	"redlaunch/internal/application"
	"redlaunch/internal/mcp"
	"redlaunch/internal/oauth"
)

// oauthService is the authorization server and the list of its connections.
type oauthService interface {
	oauth.Server
	ListConnections(context.Context) ([]application.OAuthConnection, error)
	RevokeConnection(context.Context, int64) error
}

// oauthAuthorizationEnabled gates the browser authorization pages. They must
// never run without a signed-in owner, so they require authentication.
func (h *Handler) oauthAuthorizationEnabled() bool {
	return h.oauth != nil && h.sessions.Enabled()
}

func (h *Handler) registerMachineAPIRoutes(mux *http.ServeMux) {
	mux.HandleFunc("POST /api/v1/management/{operation}", h.managementAPI)
	mux.HandleFunc("GET /api/v1/management/jobs/{job}", h.managementJobStatus)
	mux.HandleFunc("POST /api/v1/applications/{id}/services/{service}/run", h.runServiceViaAPI)
	mux.HandleFunc("GET /api/v1/applications/{id}/services/{service}/run/status", h.apiRunJobStatus)
}

// registerMCPRoutes mounts the authorization server and the MCP endpoints.
func (h *Handler) registerMCPRoutes(mux *http.ServeMux) {
	if h.oauth == nil || h.apiTokens == nil {
		return
	}
	endpoints := oauth.Endpoints{
		Product:  "Redlaunch",
		Server:   h.oauth,
		Tokens:   h.apiTokens,
		Sessions: h.sessions,
		Parse:    application.ParseOAuthResource,
		Scopes:   []string{application.APITokenScopeManage, application.APITokenScopeRun},
		Access:   oauthResourceLabel,
		Render:   h.renderOAuthPage,
		Logger:   h.logger,
	}
	if h.redlaunchDomains != nil {
		endpoints.Domains = h.redlaunchDomains.ListRedlaunchDomains
	}
	endpoints.Register(mux)
	serve := func(w http.ResponseWriter, r *http.Request) { h.mcpHTTP(endpoints, w, r) }
	mux.HandleFunc("/mcp/manage", serve)
	mux.HandleFunc("/mcp/apps/{id}", serve)
}

func (h *Handler) mcpHTTP(endpoints oauth.Endpoints, w http.ResponseWriter, r *http.Request) {
	plaintext, resource, ok := endpoints.Authenticate(w, r)
	if !ok {
		return
	}
	mux := http.NewServeMux()
	h.registerMachineAPIRoutes(mux)
	server, err := mcp.NewRemote(plaintext, resource.Scope == application.APITokenScopeManage, machineAPITransport{mux})
	if err != nil {
		writeAPIError(w, http.StatusInternalServerError, "MCP could not be configured.")
		return
	}
	server.ServeHTTP(w, r)
}

func oauthResourceLabel(authorization application.OAuthAuthorization) string {
	if authorization.Resource.Scope == application.APITokenScopeManage {
		return "Manage this server: applications, services, environment variables, domains, and databases."
	}
	return "Run services in " + authorization.ApplicationName + " and check their progress."
}

func (h *Handler) renderOAuthPage(w http.ResponseWriter, status int, name string, data any) {
	var body bytes.Buffer
	if err := h.templates.ExecuteTemplate(&body, name, data); err != nil {
		h.logger.Error("render OAuth template", "template", name, "error", err)
		http.Error(w, "The page could not be rendered.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

// machineAPITransport dispatches only to the fixed machine-API mux. It does
// not recurse through the outer middleware or expose a network destination.
type machineAPITransport struct{ handler http.Handler }

func (t machineAPITransport) RoundTrip(r *http.Request) (*http.Response, error) {
	recorder := httptest.NewRecorder()
	t.handler.ServeHTTP(recorder, r)
	return recorder.Result(), nil
}

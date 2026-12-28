// Package handler contains the server-rendered HTTP interface.
package handler

import (
	"bytes"
	"net/http"

	"redlaunch/internal/application"
	"redlaunch/internal/oauth"
	"redlaunch/internal/websession"
)

const cookiePrefix = "redlaunch"

func (h *Handler) newSessionManager() (*websession.Manager, error) {
	return websession.New(websession.Config{
		Authentication: h.authentication,
		Logger:         h.logger,
		CookiePrefix:   cookiePrefix,
		Secure:         h.cookieSecure || h.accessMode == accessModeManagedHTTPS,
		Domains:        h.redlaunchDomains.ListRedlaunchDomains,
		RenderLogin:    h.renderLoginPage,
		// Machine endpoints authenticate with a Bearer token instead of ambient
		// cookies. Redirecting them to the browser login would break machine
		// callers, and browsers cannot set the Authorization header from
		// cross-site contexts, so neither exemption weakens session routes.
		ExemptAuthentication: func(r *http.Request) bool {
			return isAPITokenPath(r) || oauth.IsMachinePath(application.ParseOAuthResource, r.URL.Path)
		},
		ExemptCSRF: func(r *http.Request) bool {
			return isAPITokenPath(r) || oauth.IsMachinePath(application.ParseOAuthResource, r.URL.Path)
		},
		// MCP validates Origin against its advertised OAuth resource origin on
		// every method, including loopback tunnels with secure browser cookies.
		ExemptOrigin: func(r *http.Request) bool {
			return oauth.IsMCPPath(application.ParseOAuthResource, r.URL.Path)
		},
	})
}

func (h *Handler) renderLoginPage(w http.ResponseWriter, status int, page websession.LoginPage) {
	var body bytes.Buffer
	if err := h.templates.ExecuteTemplate(&body, "login.html", page); err != nil {
		h.logger.Error("render login template", "error", err)
		http.Error(w, "The page could not be rendered.", http.StatusInternalServerError)
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.WriteHeader(status)
	_, _ = w.Write(body.Bytes())
}

func (h *Handler) validRequestCSRF(r *http.Request) bool {
	return h.sessions.ValidCSRF(r)
}

func (h *Handler) setCSRFCookie(w http.ResponseWriter, r *http.Request) string {
	return h.sessions.CSRFToken(w, r)
}

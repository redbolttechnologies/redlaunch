// Package handler contains the server-rendered HTTP interface.
package handler

import (
	"net/http"
	"strings"
	"time"

	"redlaunch/internal/httpsecurity"
)

const csrfCookieName = "redlaunch_csrf"

const (
	oauthStateCookieName    = "redlaunch_oauth_state"
	oauthRedirectCookieName = "redlaunch_oauth_redirect"
	sessionCookieName       = "redlaunch_session"
	oauthCallbackPath       = "/auth/google/callback"
)

func (h *Handler) withCSRFProtection(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		// Machine API endpoints authenticate with a Bearer token instead of
		// ambient cookies, so the cookie-presence check does not apply below
		// the API prefix. Browsers cannot set the Authorization header from
		// cross-site contexts, so exempting the prefix does not weaken CSRF
		// protection for session-authenticated routes.
		if isAPITokenPath(r) || isOAuthMachinePath(r.URL.Path) {
			next.ServeHTTP(w, r)
			return
		}
		cookie, err := r.Cookie(csrfCookieName)
		if err != nil || !httpsecurity.ValidCSRFTokenFormat(cookie.Value) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "This request requires a fresh page token.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) withOriginCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		// MCP validates Origin against its advertised OAuth resource origin on
		// every method, including loopback tunnels with secure browser cookies.
		if isMCPMachinePath(r.URL.Path) && !strings.HasPrefix(r.URL.Path, protectedResourcePrefix) {
			next.ServeHTTP(w, r)
			return
		}
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		origin := strings.TrimSpace(r.Header.Get("Origin"))
		if origin == "" {
			referer := strings.TrimSpace(r.Header.Get("Referer"))
			if referer != "" {
				origin = httpsecurity.RefererOrigin(referer)
				if origin == "" {
					w.Header().Set("Cache-Control", "no-store")
					http.Error(w, "The request origin is not allowed.", http.StatusForbidden)
					return
				}
			}
		}
		if origin != "" && !httpsecurity.SameOrigin(r, origin, h.requestScheme(r)) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "The request origin is not allowed.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (h *Handler) requestScheme(r *http.Request) string {
	if r.TLS != nil || h.cookieSecure || h.accessMode == accessModeManagedHTTPS {
		return "https"
	}
	return "http"
}

func (h *Handler) secureCookie(r *http.Request) bool {
	return r.TLS != nil || h.cookieSecure || h.accessMode == accessModeManagedHTTPS || h.authentication != nil && h.authentication.CookieSecure()
}

func (h *Handler) csrfTokenForRequest(r *http.Request) string {
	if cookie, err := r.Cookie(csrfCookieName); err == nil && httpsecurity.ValidCSRFTokenFormat(cookie.Value) {
		return cookie.Value
	}
	return h.csrfToken
}

func (h *Handler) validRequestCSRF(r *http.Request) bool {
	cookie, err := r.Cookie(csrfCookieName)
	return err == nil && httpsecurity.ValidCSRFTokenFormat(cookie.Value) && httpsecurity.ValidCSRFToken(r.Form.Get("csrf_token"), cookie.Value)
}

func (h *Handler) setCSRFCookie(w http.ResponseWriter, r *http.Request) string {
	token := h.csrfTokenForRequest(r)
	http.SetCookie(w, &http.Cookie{
		Name:     csrfCookieName,
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   h.secureCookie(r),
	})
	return token
}

func (h *Handler) expireOAuthCookies(w http.ResponseWriter, r *http.Request) {
	secure := h.secureCookie(r)
	for _, name := range []string{oauthStateCookieName, oauthRedirectCookieName} {
		http.SetCookie(w, &http.Cookie{
			Name:     name,
			Value:    "",
			Path:     "/",
			MaxAge:   -1,
			Expires:  time.Unix(1, 0),
			HttpOnly: true,
			SameSite: http.SameSiteLaxMode,
			Secure:   secure,
		})
	}
}

func (h *Handler) expireSessionCookie(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     sessionCookieName,
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(1, 0),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   h.secureCookie(r),
	})
}

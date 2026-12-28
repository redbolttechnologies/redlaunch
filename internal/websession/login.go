package websession

import (
	"context"
	"encoding/base64"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/url"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/auth"
	"redlaunch/internal/httpsecurity"
)

// Login shows the sign-in page.
func (m *Manager) Login(w http.ResponseWriter, r *http.Request) {
	if !m.Enabled() {
		http.NotFound(w, r)
		return
	}
	if _, valid, err := m.CurrentUser(r); err != nil {
		m.logger.Error("check existing authentication session", "error", err)
		http.Error(w, "The authentication state could not be checked.", http.StatusInternalServerError)
		return
	} else if valid {
		http.Redirect(w, r, safeRedirectTarget(r.URL.Query().Get("next")), http.StatusSeeOther)
		return
	}

	errorMessage := loginErrorMessage(r.URL.Query().Get("error"))
	target := safeRedirectTarget(r.URL.Query().Get("next"))
	m.writeLoginPage(w, http.StatusOK, LoginPage{
		Error:          errorMessage,
		CSRFToken:      m.CSRFToken(w, r),
		Next:           target,
		GoogleLoginURL: "/auth/google?next=" + url.QueryEscape(target),
	})
}

// PasswordLogin signs a user in with an email address and password.
func (m *Manager) PasswordLogin(w http.ResponseWriter, r *http.Request) {
	service, ok := m.auth.(passwordAuthentication)
	if !ok || !service.LocalEnabled() {
		http.NotFound(w, r)
		return
	}
	if err := ParseForm(w, r); err != nil {
		http.Error(w, "Invalid login request.", http.StatusBadRequest)
		return
	}
	if !m.ValidCSRF(r) {
		http.Error(w, "This sign-in request expired. Refresh the page and try again.", http.StatusForbidden)
		return
	}
	target := safeRedirectTarget(r.Form.Get("next"))
	address, _, err := net.SplitHostPort(r.RemoteAddr)
	if err != nil {
		address = r.RemoteAddr
	}
	user, err := service.AuthenticatePassword(r.Context(), loginName(r.Form), r.Form.Get("password"), address)
	if err != nil {
		status, message := http.StatusUnauthorized, "Invalid email or password."
		if errors.Is(err, auth.ErrLoginThrottled) {
			status, message = http.StatusTooManyRequests, "Too many sign-in attempts. Try again in a minute."
			w.Header().Set("Retry-After", "60")
		} else if !errors.Is(err, auth.ErrInvalidCredentials) {
			status, message = http.StatusInternalServerError, "Sign-in could not be completed. Try again."
		}
		m.writeLoginPage(w, status, LoginPage{CSRFToken: m.CSRFToken(w, r), Next: target, Error: message, Username: loginName(r.Form), GoogleLoginURL: "/auth/google?next=" + url.QueryEscape(target)})
		return
	}
	session, err := m.auth.NewSession(user)
	if err != nil {
		http.Error(w, "Sign-in could not be saved.", http.StatusInternalServerError)
		return
	}
	m.setSessionCookie(w, r, session)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// GoogleLogin starts the Google authorization flow.
func (m *Manager) GoogleLogin(w http.ResponseWriter, r *http.Request) {
	if !m.googleEnabled() {
		http.NotFound(w, r)
		return
	}
	redirectURL, err := m.oauthRedirectURL(r)
	if err != nil {
		m.logger.Error("resolve Google OAuth redirect URL", "error", err)
		http.Error(w, "Google sign-in could not be started.", http.StatusInternalServerError)
		return
	}
	state, err := httpsecurity.NewCSRFToken()
	if err != nil {
		m.logger.Error("create Google OAuth state", "error", err)
		http.Error(w, "Google sign-in could not be started.", http.StatusInternalServerError)
		return
	}
	target := safeRedirectTarget(r.URL.Query().Get("next"))
	secure := m.secureCookie(r)
	http.SetCookie(w, &http.Cookie{
		Name:     m.cookie("oauth_state"),
		Value:    state,
		Path:     "/",
		MaxAge:   10 * 60,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
	http.SetCookie(w, &http.Cookie{
		Name:     m.cookie("oauth_redirect"),
		Value:    base64.RawURLEncoding.EncodeToString([]byte(target)),
		Path:     "/",
		MaxAge:   10 * 60,
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   secure,
	})
	http.Redirect(w, r, m.authorizationURL(state, redirectURL), http.StatusFound)
}

// GoogleCallback completes the Google authorization flow.
func (m *Manager) GoogleCallback(w http.ResponseWriter, r *http.Request) {
	if !m.googleEnabled() {
		http.NotFound(w, r)
		return
	}
	target := "/"
	if cookie, err := r.Cookie(m.cookie("oauth_redirect")); err == nil {
		if decoded, decodeErr := base64.RawURLEncoding.DecodeString(cookie.Value); decodeErr == nil {
			target = safeRedirectTarget(string(decoded))
		}
	}
	m.expireOAuthCookies(w, r)

	stateCookie, err := r.Cookie(m.cookie("oauth_state"))
	if err != nil || !httpsecurity.ValidCSRFToken(r.URL.Query().Get("state"), stateCookie.Value) {
		m.writeLoginPage(w, http.StatusBadRequest, LoginPage{
			CSRFToken:      m.CSRFToken(w, r),
			Next:           target,
			Error:          "The Google sign-in session expired. Start again.",
			GoogleLoginURL: "/auth/google?next=" + url.QueryEscape(target),
		})
		return
	}
	if r.URL.Query().Get("error") != "" {
		m.redirectToLoginWithError(w, r, target, "cancelled")
		return
	}
	code := r.URL.Query().Get("code")
	if code == "" {
		m.writeLoginPage(w, http.StatusBadRequest, LoginPage{
			CSRFToken:      m.CSRFToken(w, r),
			Next:           target,
			Error:          "Google did not return an authorization code. Start again.",
			GoogleLoginURL: "/auth/google?next=" + url.QueryEscape(target),
		})
		return
	}

	redirectURL, err := m.oauthRedirectURL(r)
	if err != nil {
		m.logger.Error("resolve Google OAuth redirect URL", "error", err)
		http.Error(w, "Google sign-in could not be completed.", http.StatusInternalServerError)
		return
	}
	user, err := m.completeLogin(r.Context(), code, redirectURL)
	if errors.Is(err, auth.ErrNotAuthorized) || errors.Is(err, auth.ErrEmailNotVerified) || errors.Is(err, application.ErrEmailInvalid) {
		m.redirectToLoginWithError(w, r, target, "unauthorized")
		return
	}
	if err != nil {
		m.logger.Error("complete Google login", "error", err)
		m.writeLoginPage(w, http.StatusBadGateway, LoginPage{
			CSRFToken:      m.CSRFToken(w, r),
			Next:           target,
			Error:          "Google sign-in could not be completed. Try again.",
			GoogleLoginURL: "/auth/google?next=" + url.QueryEscape(target),
		})
		return
	}
	session, err := m.auth.NewSession(user)
	if err != nil {
		m.logger.Error("create authentication session", "error", err)
		m.writeLoginPage(w, http.StatusInternalServerError, LoginPage{
			CSRFToken:      m.CSRFToken(w, r),
			Next:           target,
			Error:          "Your sign-in could not be saved. Try again.",
			GoogleLoginURL: "/auth/google?next=" + url.QueryEscape(target),
		})
		return
	}
	m.setSessionCookie(w, r, session)
	http.Redirect(w, r, target, http.StatusSeeOther)
}

// Logout ends the browser session.
func (m *Manager) Logout(w http.ResponseWriter, r *http.Request) {
	if !m.Enabled() {
		http.NotFound(w, r)
		return
	}

	if err := ParseForm(w, r); err != nil {
		http.Error(w, "The logout request was invalid.", http.StatusBadRequest)
		return
	}
	if !m.ValidCSRF(r) {
		http.Error(w, "This logout request expired. Refresh the page and try again.", http.StatusForbidden)
		return
	}

	m.ExpireSession(w, r)
	http.Redirect(w, r, "/login", http.StatusSeeOther)
}

// CurrentUser validates the request's session cookie.
func (m *Manager) CurrentUser(r *http.Request) (auth.User, bool, error) {
	cookie, err := r.Cookie(m.cookie("session"))
	if err != nil {
		return auth.User{}, false, nil
	}
	return m.auth.ValidateSession(r.Context(), cookie.Value)
}

func (m *Manager) authorizationURL(state, redirectURL string) string {
	if authentication, ok := m.auth.(redirectAuthentication); ok {
		return authentication.AuthorizationURLForRedirect(state, redirectURL)
	}
	return m.auth.AuthorizationURL(state)
}

func (m *Manager) completeLogin(ctx context.Context, code, redirectURL string) (auth.User, error) {
	if authentication, ok := m.auth.(redirectAuthentication); ok {
		return authentication.CompleteLoginForRedirect(ctx, code, redirectURL)
	}
	return m.auth.CompleteLogin(ctx, code)
}

func (m *Manager) oauthRedirectURL(r *http.Request) (string, error) {
	if _, ok := m.auth.(redirectAuthentication); !ok {
		return "", nil
	}
	if m.config.Domains == nil {
		return "", nil
	}
	domains, err := m.config.Domains(r.Context())
	if err != nil {
		return "", fmt.Errorf("list Redlaunch domains: %w", err)
	}
	for _, domain := range domains {
		name, err := application.ValidateDomainName(domain.Name)
		if err != nil {
			continue
		}
		if RequestUsesPublicHost(r, name) {
			return (&url.URL{Scheme: "https", Host: name, Path: callbackPath}).String(), nil
		}
	}
	return "", nil
}

func (m *Manager) redirectToLogin(w http.ResponseWriter, r *http.Request, target string) {
	m.redirectToLoginWithError(w, r, target, "")
}

func (m *Manager) redirectToLoginWithError(w http.ResponseWriter, r *http.Request, target, errorCode string) {
	// An HTMX request would follow a 303 transparently and swap the whole
	// login page into a fragment target. Ask htmx for a full navigation
	// instead, returning to the page the user was on rather than the fragment.
	htmxRequest := r.Header.Get("HX-Request") == "true"
	if htmxRequest {
		target = htmxCurrentTarget(r, target)
	}
	values := url.Values{"next": {safeRedirectTarget(target)}}
	if errorCode != "" {
		values.Set("error", errorCode)
	}
	if htmxRequest {
		w.Header().Set("HX-Redirect", "/login?"+values.Encode())
		w.WriteHeader(http.StatusUnauthorized)
		return
	}
	http.Redirect(w, r, "/login?"+values.Encode(), http.StatusSeeOther)
}

func (m *Manager) setSessionCookie(w http.ResponseWriter, r *http.Request, session string) {
	http.SetCookie(w, &http.Cookie{Name: m.cookie("session"), Value: session, Path: "/", MaxAge: int(m.auth.SessionDuration().Seconds()), Expires: time.Now().Add(m.auth.SessionDuration()), HttpOnly: true, SameSite: http.SameSiteLaxMode, Secure: m.secureCookie(r)})
}

// RequestUsesPublicHost reports whether the request was sent to expectedDomain
// on the default HTTPS port.
func RequestUsesPublicHost(r *http.Request, expectedDomain string) bool {
	host := strings.TrimSpace(r.Host)
	if host == "" && r.URL != nil {
		host = strings.TrimSpace(r.URL.Host)
	}
	if host == "" {
		return false
	}
	parsed, err := url.Parse("//" + host)
	if err != nil || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	if port := parsed.Port(); port != "" && port != "443" {
		return false
	}
	hostname := strings.TrimSuffix(strings.ToLower(parsed.Hostname()), ".")
	expectedDomain = strings.TrimSuffix(strings.ToLower(expectedDomain), ".")
	return hostname != "" && hostname == expectedDomain
}

// htmxCurrentTarget returns the path of the page that issued an HTMX request,
// falling back to the given target when the header is missing or foreign.
func htmxCurrentTarget(r *http.Request, fallback string) string {
	current, err := url.Parse(r.Header.Get("HX-Current-URL"))
	if err != nil || current.Host != r.Host {
		return fallback
	}
	return current.RequestURI()
}

func loginErrorMessage(code string) string {
	switch code {
	case "cancelled":
		return "Google sign-in was cancelled."
	case "unauthorized":
		return "This Google account is not authorized to use Redlaunch."
	case "oauth":
		return "Google sign-in could not be completed. Try again."
	default:
		return ""
	}
}

func safeRedirectTarget(value string) string {
	if strings.TrimSpace(value) == "" {
		return "/"
	}
	parsed, err := url.Parse(value)
	if err != nil || parsed.Scheme != "" || parsed.Host != "" || parsed.User != nil || parsed.Path == "" || !strings.HasPrefix(parsed.Path, "/") || strings.HasPrefix(parsed.Path, "//") || strings.Contains(parsed.Path, "\\") {
		return "/"
	}
	return parsed.RequestURI()
}

func (m *Manager) writeLoginPage(w http.ResponseWriter, status int, page LoginPage) {
	page.LocalEnabled = m.localEnabled()
	page.GoogleEnabled = m.googleEnabled()
	if page.Next == "" {
		page.Next = "/"
	}
	m.config.RenderLogin(w, status, page)
}

// loginName accepts the field name used by older sign-in pages.
func loginName(form url.Values) string {
	if email := form.Get("email"); email != "" {
		return email
	}
	return form.Get("username")
}

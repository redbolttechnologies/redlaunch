// Package websession implements browser sign-in, sessions, and form protection
// for the HTTP interfaces.
package websession

import (
	"context"
	"errors"
	"log/slog"
	"net/http"
	"strings"
	"time"

	"redlaunch/internal/application"
	"redlaunch/internal/auth"
	"redlaunch/internal/httpsecurity"
)

const callbackPath = "/auth/google/callback"

const maxFormBody = 1 << 20

// Authentication validates credentials and signs sessions.
type Authentication interface {
	Enabled() bool
	AuthorizationURL(string) string
	CompleteLogin(context.Context, string) (auth.User, error)
	NewSession(auth.User) (string, error)
	ValidateSession(context.Context, string) (auth.User, bool, error)
	CookieSecure() bool
	SessionDuration() time.Duration
}

type redirectAuthentication interface {
	AuthorizationURLForRedirect(string, string) string
	CompleteLoginForRedirect(context.Context, string, string) (auth.User, error)
}

// Provider capabilities are independent of shared session authentication.
type passwordAuthentication interface {
	LocalEnabled() bool
	AuthenticatePassword(context.Context, string, string, string) (auth.User, error)
}

// LoginPage contains the values rendered on the sign-in page.
type LoginPage struct {
	CSRFToken      string
	Next           string
	Username       string
	LocalEnabled   bool
	GoogleEnabled  bool
	Error          string
	GoogleLoginURL string
}

// Config describes one application's browser sessions.
type Config struct {
	// Authentication may be nil in tests, which leaves every route public.
	// Production callers must require it.
	Authentication Authentication
	Logger         *slog.Logger
	// CookiePrefix keeps applications on the same hostname apart.
	CookiePrefix string
	// Secure marks every request as HTTPS, for use behind a TLS proxy.
	Secure bool
	// SecureRequest optionally recognizes individual requests that a local TLS
	// proxy forwarded, for applications also served over plain loopback HTTP.
	SecureRequest func(*http.Request) bool
	// Domains lists the hostnames that publish the application.
	Domains func(context.Context) ([]application.RedlaunchDomain, error)
	// RenderLogin writes the sign-in page.
	RenderLogin func(http.ResponseWriter, int, LoginPage)
	// The exemptions select machine endpoints that authenticate themselves
	// without cookies. Browser routes must never match them.
	ExemptAuthentication func(*http.Request) bool
	ExemptCSRF           func(*http.Request) bool
	ExemptOrigin         func(*http.Request) bool
}

// Manager serves the sign-in routes and protects an application's handler.
type Manager struct {
	config    Config
	auth      Authentication
	logger    *slog.Logger
	csrfToken string
}

type userContextKey struct{}

// New validates the configuration and creates a session manager.
func New(config Config) (*Manager, error) {
	if config.CookiePrefix == "" || config.RenderLogin == nil {
		return nil, errors.New("session cookie prefix and login page are required")
	}
	if config.Logger == nil {
		config.Logger = slog.Default()
	}
	token, err := httpsecurity.NewCSRFToken()
	if err != nil {
		return nil, err
	}
	return &Manager{config: config, auth: config.Authentication, logger: config.Logger, csrfToken: token}, nil
}

// Protect applies security headers, origin and CSRF checks, and authentication.
func (m *Manager) Protect(next http.Handler) http.Handler {
	return httpsecurity.Headers(m.withOriginCheck(m.withCSRFProtection(m.withAuthentication(next))))
}

// User returns the signed-in user of a request that passed Protect.
func User(ctx context.Context) (auth.User, bool) {
	user, ok := ctx.Value(userContextKey{}).(auth.User)
	return user, ok
}

// ParseForm parses a form body of bounded size.
func ParseForm(w http.ResponseWriter, r *http.Request) error {
	r.Body = http.MaxBytesReader(w, r.Body, maxFormBody)
	return r.ParseForm()
}

func (m *Manager) cookie(name string) string {
	return m.config.CookiePrefix + "_" + name
}

// Enabled reports whether sign-in is required.
func (m *Manager) Enabled() bool {
	return m.auth != nil && m.auth.Enabled()
}

func (m *Manager) localEnabled() bool {
	service, ok := m.auth.(passwordAuthentication)
	return ok && service.LocalEnabled()
}

func (m *Manager) googleEnabled() bool {
	if service, ok := m.auth.(interface{ GoogleEnabled() bool }); ok {
		return service.GoogleEnabled()
	}
	return m.Enabled()
}

func isPublicPath(path string) bool {
	return path == "/login" ||
		path == "/auth/google" ||
		path == callbackPath ||
		path == "/healthz" ||
		strings.HasPrefix(path, "/static/")
}

func (m *Manager) withAuthentication(next http.Handler) http.Handler {
	if !m.Enabled() {
		return next
	}
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if isPublicPath(r.URL.Path) || m.config.ExemptAuthentication != nil && m.config.ExemptAuthentication(r) {
			next.ServeHTTP(w, r)
			return
		}

		cookie, err := r.Cookie(m.cookie("session"))
		if err != nil {
			m.redirectToLogin(w, r, r.URL.RequestURI())
			return
		}
		user, valid, err := m.auth.ValidateSession(r.Context(), cookie.Value)
		if err != nil {
			m.logger.Error("validate authentication session", "error", err)
			http.Error(w, "The authentication state could not be checked.", http.StatusInternalServerError)
			return
		}
		if !valid {
			m.ExpireSession(w, r)
			m.redirectToLogin(w, r, r.URL.RequestURI())
			return
		}
		requestContext := context.WithValue(r.Context(), userContextKey{}, user)
		next.ServeHTTP(w, r.WithContext(requestContext))
	})
}

func (m *Manager) withCSRFProtection(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.Method == http.MethodGet || r.Method == http.MethodHead || r.Method == http.MethodOptions {
			next.ServeHTTP(w, r)
			return
		}
		if m.config.ExemptCSRF != nil && m.config.ExemptCSRF(r) {
			next.ServeHTTP(w, r)
			return
		}
		cookie, err := r.Cookie(m.cookie("csrf"))
		if err != nil || !httpsecurity.ValidCSRFTokenFormat(cookie.Value) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "This request requires a fresh page token.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

func (m *Manager) withOriginCheck(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if m.config.ExemptOrigin != nil && m.config.ExemptOrigin(r) {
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
		if origin != "" && !httpsecurity.SameOrigin(r, origin, m.RequestScheme(r)) {
			w.Header().Set("Cache-Control", "no-store")
			http.Error(w, "The request origin is not allowed.", http.StatusForbidden)
			return
		}
		next.ServeHTTP(w, r)
	})
}

// RequestScheme returns the scheme the browser is considered to use.
func (m *Manager) RequestScheme(r *http.Request) string {
	if m.secureRequest(r) {
		return "https"
	}
	return "http"
}

func (m *Manager) secureRequest(r *http.Request) bool {
	return r.TLS != nil || m.config.Secure || m.config.SecureRequest != nil && m.config.SecureRequest(r)
}

func (m *Manager) secureCookie(r *http.Request) bool {
	return m.secureRequest(r) || m.auth != nil && m.auth.CookieSecure()
}

// CurrentCSRFToken returns the browser's form token without setting a cookie.
// Use it for fragments of a page that already called CSRFToken.
func (m *Manager) CurrentCSRFToken(r *http.Request) string {
	if cookie, err := r.Cookie(m.cookie("csrf")); err == nil && httpsecurity.ValidCSRFTokenFormat(cookie.Value) {
		return cookie.Value
	}
	return m.csrfToken
}

// CSRFToken returns the browser's form token and refreshes its cookie.
func (m *Manager) CSRFToken(w http.ResponseWriter, r *http.Request) string {
	token := m.CurrentCSRFToken(r)
	http.SetCookie(w, &http.Cookie{
		Name:     m.cookie("csrf"),
		Value:    token,
		Path:     "/",
		HttpOnly: true,
		SameSite: http.SameSiteStrictMode,
		Secure:   m.secureCookie(r),
	})
	return token
}

// ValidCSRF compares the csrf_token value of a parsed form with the cookie.
func (m *Manager) ValidCSRF(r *http.Request) bool {
	cookie, err := r.Cookie(m.cookie("csrf"))
	return err == nil && httpsecurity.ValidCSRFTokenFormat(cookie.Value) && httpsecurity.ValidCSRFToken(r.Form.Get("csrf_token"), cookie.Value)
}

// ExpireSession removes the browser's session cookie.
func (m *Manager) ExpireSession(w http.ResponseWriter, r *http.Request) {
	http.SetCookie(w, &http.Cookie{
		Name:     m.cookie("session"),
		Value:    "",
		Path:     "/",
		MaxAge:   -1,
		Expires:  time.Unix(1, 0),
		HttpOnly: true,
		SameSite: http.SameSiteLaxMode,
		Secure:   m.secureCookie(r),
	})
}

func (m *Manager) expireOAuthCookies(w http.ResponseWriter, r *http.Request) {
	secure := m.secureCookie(r)
	for _, name := range []string{m.cookie("oauth_state"), m.cookie("oauth_redirect")} {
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

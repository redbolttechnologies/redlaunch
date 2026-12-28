// Package httpsecurity contains the browser request checks and response headers
// shared by the HTTP interfaces.
package httpsecurity

import (
	"crypto/rand"
	"crypto/subtle"
	"encoding/hex"
	"net"
	"net/http"
	"net/url"
	"strings"
)

// SameOrigin reports whether candidate is the origin the request was sent to.
// requestScheme is the scheme the application considers the request to use.
func SameOrigin(r *http.Request, candidate, requestScheme string) bool {
	parsed, err := url.Parse(candidate)
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" {
		return false
	}
	if parsed.Scheme != "http" && parsed.Scheme != "https" {
		return false
	}
	if parsed.Scheme != requestScheme {
		// A local Caddy proxy terminates TLS and forwards to the manager
		// over plain HTTP, so a public https origin reaches the app as an http
		// request with the public Host preserved. Allow that scheme upgrade
		// when the hosts match. Reject the downgrade direction (http origin
		// for an https request) to avoid weakening https deployments.
		if !(requestScheme == "http" && parsed.Scheme == "https") {
			return false
		}
	}
	requestHost := strings.TrimSpace(r.Host)
	if requestHost == "" && r.URL != nil {
		requestHost = strings.TrimSpace(r.URL.Host)
	}
	if parsed.Scheme == requestScheme {
		return canonicalRequestHost(requestHost, requestScheme) != "" && canonicalRequestHost(requestHost, requestScheme) == canonicalRequestHost(parsed.Host, parsed.Scheme)
	}
	return originHostsMatchAcrossSchemeUpgrade(requestHost, parsed.Host)
}

func canonicalRequestHost(value, scheme string) string {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return ""
	}
	if host, port, err := net.SplitHostPort(value); err == nil {
		if (scheme == "http" && port == "80" || scheme == "https" && port == "443") && host != "" {
			return strings.TrimSuffix(host, ".")
		}
		return strings.TrimSuffix(host, ".") + ":" + port
	}
	return strings.TrimSuffix(value, ".")
}

// originHostsMatchAcrossSchemeUpgrade reports whether an http request Host and
// an https origin Host identify the same authority behind a TLS-terminating
// proxy. The proxy preserves Host while the external scheme is https and the
// internal scheme is http, so the default ports (80 inside, 443 outside) must
// be treated as equivalent. Explicit non-default ports must still match.
func originHostsMatchAcrossSchemeUpgrade(requestHost, originHost string) bool {
	requestName, requestPort := splitOriginHost(requestHost)
	originName, originPort := splitOriginHost(originHost)
	if requestName == "" || originName == "" || requestName != originName {
		return false
	}
	if requestPort == "" {
		requestPort = "80"
	}
	if originPort == "" {
		originPort = "443"
	}
	if requestPort == originPort {
		return true
	}
	return requestPort == "80" && originPort == "443"
}

func splitOriginHost(value string) (string, string) {
	value = strings.TrimSpace(strings.ToLower(value))
	if value == "" {
		return "", ""
	}
	if host, port, err := net.SplitHostPort(value); err == nil {
		host = strings.TrimSuffix(strings.TrimSpace(host), ".")
		if host == "" || strings.Contains(host, "@") || strings.Contains(host, "/") {
			return "", ""
		}
		return host, strings.TrimSpace(port)
	}
	host := strings.TrimSuffix(value, ".")
	if host == "" || strings.Contains(host, "@") || strings.Contains(host, "/") {
		return "", ""
	}
	return host, ""
}

// RefererOrigin returns the origin part of a Referer header, or an empty
// string when it is not an absolute URL without credentials.
func RefererOrigin(value string) string {
	parsed, err := url.Parse(strings.TrimSpace(value))
	if err != nil || parsed.Scheme == "" || parsed.Host == "" || parsed.User != nil {
		return ""
	}
	return (&url.URL{Scheme: parsed.Scheme, Host: parsed.Host}).String()
}

// DefaultContentSecurityPolicy allows only same-origin resources and Google
// profile images.
const DefaultContentSecurityPolicy = "default-src 'self'; script-src 'self'; style-src 'self'; img-src 'self' data: https://googleusercontent.com https://*.googleusercontent.com; connect-src 'self'; base-uri 'self'; form-action 'self'; frame-ancestors 'none'"

// Headers sets the default browser security headers on every response.
func Headers(next http.Handler) http.Handler {
	return http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("X-Content-Type-Options", "nosniff")
		w.Header().Set("X-Frame-Options", "DENY")
		w.Header().Set("Referrer-Policy", "same-origin")
		w.Header().Set("Content-Security-Policy", DefaultContentSecurityPolicy)
		next.ServeHTTP(w, r)
	})
}

// NewCSRFToken returns a random 256-bit token in hexadecimal form.
func NewCSRFToken() (string, error) {
	token := make([]byte, 32)
	if _, err := rand.Read(token); err != nil {
		return "", err
	}
	return hex.EncodeToString(token), nil
}

// ValidCSRFToken compares two well-formed tokens in constant time.
func ValidCSRFToken(got, want string) bool {
	if !ValidCSRFTokenFormat(got) || !ValidCSRFTokenFormat(want) || len(got) != len(want) {
		return false
	}
	return subtle.ConstantTimeCompare([]byte(got), []byte(want)) == 1
}

// ValidCSRFTokenFormat reports whether token has the form NewCSRFToken returns.
func ValidCSRFTokenFormat(token string) bool {
	if token == "" || len(token) != 64 {
		return false
	}
	_, err := hex.DecodeString(token)
	return err == nil
}

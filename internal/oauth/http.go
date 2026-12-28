package oauth

import (
	"context"
	"embed"
	"encoding/json"
	"errors"
	"fmt"
	"log/slog"
	"net/http"
	"net/url"
	"strings"

	"redlaunch/internal/application"
	"redlaunch/internal/httpsecurity"
	"redlaunch/internal/websession"
)

// Templates contains the consent and error pages. They use a template named
// "brand" of the application.
//
//go:embed templates/*.html
var Templates embed.FS

// Server is the authorization server behind the /oauth endpoints. Service
// implements it.
type Server interface {
	RegisterClient(context.Context, application.OAuthClientRegistration) (application.OAuthClient, error)
	ValidateAuthorization(context.Context, string, application.OAuthAuthorizationRequest) (application.OAuthAuthorization, error)
	CompleteAuthorization(context.Context, string, application.OAuthAuthorizationRequest, bool) (string, error)
	ExchangeToken(context.Context, application.OAuthTokenRequest) (application.OAuthTokenResponse, error)
	RevokeToken(context.Context, string) error
	ValidateAccessTokenResource(context.Context, string, string) error
}

// Tokens authenticates access tokens, which are ordinary API tokens.
type Tokens interface {
	Authenticate(context.Context, string) (application.APIToken, error)
}

// Endpoints serves the authorization server and protects the MCP endpoints.
type Endpoints struct {
	// Product is the name shown to the owner.
	Product  string
	Server   Server
	Tokens   Tokens
	Sessions *websession.Manager
	// Parse accepts the MCP endpoints of an origin.
	Parse ResourceParser
	// Scopes lists the scopes of all endpoints.
	Scopes []string
	// Access describes to the owner what an approval allows.
	Access func(application.OAuthAuthorization) string
	// Domains lists the hostnames that publish the application.
	Domains func(context.Context) ([]application.RedlaunchDomain, error)
	// Render writes a template of Templates with a status.
	Render func(w http.ResponseWriter, status int, name string, data any)
	Logger *slog.Logger
}

const maxRegistrationBody = 16 << 10

// ProtectedResourcePrefix precedes the path of an MCP endpoint in the address of
// its metadata.
const ProtectedResourcePrefix = "/.well-known/oauth-protected-resource"

// IsMCPPath reports whether path is an MCP endpoint that parse accepts.
func IsMCPPath(parse ResourceParser, path string) bool {
	const origin = "https://redlaunch.internal"
	_, err := parse(origin, origin+path)
	return err == nil
}

// IsMachinePath lists the endpoints MCP clients call without a browser session
// or CSRF cookie. Authorization and consent stay browser-protected.
func IsMachinePath(parse ResourceParser, path string) bool {
	switch path {
	case "/.well-known/oauth-authorization-server", "/oauth/register", "/oauth/token", "/oauth/revoke":
		return true
	}
	return IsMCPPath(parse, strings.TrimPrefix(path, ProtectedResourcePrefix))
}

// Register mounts the authorization server. The MCP endpoints themselves are
// mounted by the application.
func (e Endpoints) Register(mux *http.ServeMux) {
	mux.HandleFunc("GET /.well-known/oauth-authorization-server", e.metadata)
	mux.HandleFunc("GET "+ProtectedResourcePrefix+"/", e.protectedResource)
	mux.HandleFunc("POST /oauth/register", e.register)
	mux.HandleFunc("GET /oauth/authorize", e.authorize)
	mux.HandleFunc("POST /oauth/authorize", e.decide)
	mux.HandleFunc("POST /oauth/token", e.token)
	mux.HandleFunc("POST /oauth/revoke", e.revoke)
}

// metadata publishes the authorization server metadata (RFC 8414).
func (e Endpoints) metadata(w http.ResponseWriter, r *http.Request) {
	origin, err := e.origin(r)
	if err != nil {
		http.NotFound(w, r)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"issuer":                                     origin,
		"authorization_endpoint":                     origin + "/oauth/authorize",
		"token_endpoint":                             origin + "/oauth/token",
		"registration_endpoint":                      origin + "/oauth/register",
		"revocation_endpoint":                        origin + "/oauth/revoke",
		"scopes_supported":                           e.Scopes,
		"response_types_supported":                   []string{application.OAuthResponseTypeCode},
		"grant_types_supported":                      []string{application.OAuthGrantTypeAuthorizationCode, application.OAuthGrantTypeRefreshToken},
		"code_challenge_methods_supported":           []string{application.OAuthCodeChallengeMethodS256},
		"token_endpoint_auth_methods_supported":      []string{"none"},
		"revocation_endpoint_auth_methods_supported": []string{"none"},
	})
}

type registrationRequest struct {
	ClientName              string   `json:"client_name"`
	RedirectURIs            []string `json:"redirect_uris"`
	GrantTypes              []string `json:"grant_types"`
	ResponseTypes           []string `json:"response_types"`
	TokenEndpointAuthMethod string   `json:"token_endpoint_auth_method"`
}

// register implements dynamic client registration (RFC 7591).
func (e Endpoints) register(w http.ResponseWriter, r *http.Request) {
	r.Body = http.MaxBytesReader(w, r.Body, maxRegistrationBody)
	var request registrationRequest
	if err := json.NewDecoder(r.Body).Decode(&request); err != nil {
		writeProtocolError(w, http.StatusBadRequest, application.OAuthErrorInvalidClientMetadata, "The registration request must be a JSON object.")
		return
	}
	client, err := e.Server.RegisterClient(r.Context(), application.OAuthClientRegistration{
		ClientName:              request.ClientName,
		RedirectURIs:            request.RedirectURIs,
		GrantTypes:              request.GrantTypes,
		ResponseTypes:           request.ResponseTypes,
		TokenEndpointAuthMethod: request.TokenEndpointAuthMethod,
	})
	if err != nil {
		e.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusCreated, map[string]any{
		"client_id":                  client.ID,
		"client_id_issued_at":        client.CreatedAt.Unix(),
		"client_name":                client.Name,
		"redirect_uris":              client.RedirectURIs,
		"grant_types":                []string{application.OAuthGrantTypeAuthorizationCode, application.OAuthGrantTypeRefreshToken},
		"response_types":             []string{application.OAuthResponseTypeCode},
		"token_endpoint_auth_method": "none",
	})
}

// authorize shows the owner what the client is asking for. The session
// middleware sends anonymous visitors to sign-in first and returns them here.
func (e Endpoints) authorize(w http.ResponseWriter, r *http.Request) {
	if !e.Sessions.Enabled() {
		http.NotFound(w, r)
		return
	}
	origin, err := e.origin(r)
	if err != nil {
		e.writeError(w, http.StatusBadRequest, "This sign-in request was sent to an address this server does not serve.")
		return
	}
	request := authorizationRequest(r.URL.Query())
	authorization, err := e.Server.ValidateAuthorization(r.Context(), origin, request)
	if err != nil {
		e.writeAuthorizationError(w, err)
		return
	}
	e.writeConsent(w, r, authorization, request)
}

// decide records the owner's approval or denial and sends the
// browser back to the client's redirect URI.
func (e Endpoints) decide(w http.ResponseWriter, r *http.Request) {
	if !e.Sessions.Enabled() {
		http.NotFound(w, r)
		return
	}
	if err := websession.ParseForm(w, r); err != nil {
		e.writeError(w, http.StatusBadRequest, "The sign-in request was invalid.")
		return
	}
	if !e.Sessions.ValidCSRF(r) {
		e.writeError(w, http.StatusForbidden, "This approval page expired. Start the connection again from your assistant.")
		return
	}
	origin, err := e.origin(r)
	if err != nil {
		e.writeError(w, http.StatusBadRequest, "This sign-in request was sent to an address this server does not serve.")
		return
	}
	request := authorizationRequest(r.Form)
	location, err := e.Server.CompleteAuthorization(r.Context(), origin, request, r.Form.Get("decision") == "approve")
	if err != nil {
		e.writeAuthorizationError(w, err)
		return
	}
	http.Redirect(w, r, location, http.StatusSeeOther)
}

// token exchanges an authorization code or refresh token (RFC 6749 section 4).
func (e Endpoints) token(w http.ResponseWriter, r *http.Request) {
	if err := websession.ParseForm(w, r); err != nil {
		writeProtocolError(w, http.StatusBadRequest, application.OAuthErrorInvalidRequest, "The token request must be form-encoded.")
		return
	}
	response, err := e.Server.ExchangeToken(r.Context(), application.OAuthTokenRequest{
		GrantType:    r.Form.Get("grant_type"),
		ClientID:     r.Form.Get("client_id"),
		Code:         r.Form.Get("code"),
		RedirectURI:  r.Form.Get("redirect_uri"),
		CodeVerifier: r.Form.Get("code_verifier"),
		RefreshToken: r.Form.Get("refresh_token"),
		Resource:     r.Form.Get("resource"),
	})
	if err != nil {
		e.writeServiceError(w, err)
		return
	}
	writeJSON(w, http.StatusOK, map[string]any{
		"access_token":  response.AccessToken,
		"token_type":    response.TokenType,
		"expires_in":    response.ExpiresIn,
		"refresh_token": response.RefreshToken,
		"scope":         response.Scope,
	})
}

// revoke ends the grant behind a token (RFC 7009).
func (e Endpoints) revoke(w http.ResponseWriter, r *http.Request) {
	if err := websession.ParseForm(w, r); err != nil {
		writeProtocolError(w, http.StatusBadRequest, application.OAuthErrorInvalidRequest, "The revocation request must be form-encoded.")
		return
	}
	token := r.Form.Get("token")
	if token == "" {
		writeProtocolError(w, http.StatusBadRequest, application.OAuthErrorInvalidRequest, "token is required.")
		return
	}
	if err := e.Server.RevokeToken(r.Context(), token); err != nil {
		e.Logger.Error("revoke OAuth grant", "error", err)
		writeProtocolError(w, http.StatusInternalServerError, application.OAuthErrorServerError, "The token could not be revoked.")
		return
	}
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
}

// origin returns the public origin the request arrived on. Loopback
// addresses (local use and SSH tunnels) are accepted as-is. Any other host
// must be a configured domain reached over HTTPS, so tokens are never
// bound to an arbitrary Host header.
func (e Endpoints) origin(r *http.Request) (string, error) {
	host := strings.ToLower(strings.TrimSpace(r.Host))
	parsed, err := url.Parse("//" + host)
	if host == "" || err != nil || parsed.User != nil || parsed.Path != "" || parsed.RawQuery != "" || parsed.Fragment != "" || parsed.Hostname() == "" {
		return "", errors.New("request host is invalid")
	}
	if application.IsLoopbackHost(parsed.Hostname()) {
		scheme := "http"
		if r.TLS != nil {
			scheme = "https"
		}
		return scheme + "://" + host, nil
	}
	if e.Sessions.RequestScheme(r) != "https" || e.Domains == nil {
		return "", errors.New("request host must be HTTPS")
	}
	domains, err := e.Domains(r.Context())
	if err != nil {
		return "", fmt.Errorf("list domains: %w", err)
	}
	for _, domain := range domains {
		name, err := application.ValidateDomainName(domain.Name)
		if err == nil && websession.RequestUsesPublicHost(r, name) {
			return "https://" + name, nil
		}
	}
	return "", errors.New("request host is not a configured domain")
}

func authorizationRequest(values url.Values) application.OAuthAuthorizationRequest {
	return application.OAuthAuthorizationRequest{
		ClientID:            values.Get("client_id"),
		RedirectURI:         values.Get("redirect_uri"),
		ResponseType:        values.Get("response_type"),
		State:               values.Get("state"),
		CodeChallenge:       values.Get("code_challenge"),
		CodeChallengeMethod: values.Get("code_challenge_method"),
		Resource:            values.Get("resource"),
		Scope:               values.Get("scope"),
	}
}

type consentPage struct {
	Product       string
	ReadOnly      bool
	CSRFToken     string
	ClientName    string
	RedirectHost  string
	ResourceLabel string
	Request       application.OAuthAuthorizationRequest
}

type errorPage struct{ Product, Message string }

func (e Endpoints) writeConsent(w http.ResponseWriter, r *http.Request, authorization application.OAuthAuthorization, request application.OAuthAuthorizationRequest) {
	// Browsers can apply form-action to the POST's redirect as well as its
	// same-origin destination. Allow only this already validated callback origin.
	policy, err := consentPolicy(authorization.RedirectURI)
	if err != nil {
		e.writeError(w, http.StatusBadRequest, "The callback address cannot be used for browser approval.")
		return
	}
	w.Header().Set("Content-Security-Policy", policy)
	data := consentPage{
		Product:       e.Product,
		ReadOnly:      authorization.Resource.Scope == application.APITokenScopeRead,
		CSRFToken:     e.Sessions.CSRFToken(w, r),
		ClientName:    authorization.Client.Name,
		RedirectHost:  redirectURIHost(authorization.RedirectURI),
		ResourceLabel: e.Access(authorization),
		Request:       request,
	}
	e.Render(w, http.StatusOK, "oauth-consent.html", data)
}

func consentPolicy(redirectURI string) (string, error) {
	validated, err := application.ValidateOAuthRedirectURI(redirectURI)
	if err != nil {
		return "", err
	}
	callback, err := url.Parse(validated)
	if err != nil {
		return "", errors.New("invalid OAuth callback")
	}
	// URL validation alone is not CSP-source validation. In particular, reject
	// directive separators, wildcards and whitespace rather than putting any
	// client-controlled directive syntax in the header. Paths/query values never
	// enter the policy; the explicit callback port remains part of the source.
	for _, char := range callback.Host {
		if !(char >= 'a' && char <= 'z' || char >= 'A' && char <= 'Z' || char >= '0' && char <= '9' || strings.ContainsRune(".-:[]", char)) {
			return "", errors.New("invalid OAuth callback CSP host")
		}
	}
	source := callback.Scheme + "://" + callback.Host
	return strings.Replace(httpsecurity.DefaultContentSecurityPolicy, "form-action 'self';", "form-action 'self' "+source+";", 1), nil
}

func (e Endpoints) writeError(w http.ResponseWriter, status int, message string) {
	e.Render(w, status, "oauth-error.html", errorPage{e.Product, message})
}

func (e Endpoints) writeAuthorizationError(w http.ResponseWriter, err error) {
	var protocolError *application.OAuthError
	if errors.As(err, &protocolError) {
		e.writeError(w, http.StatusBadRequest, protocolError.Description)
		return
	}
	e.Logger.Error("OAuth authorization failed", "error", err)
	e.writeError(w, http.StatusInternalServerError, "The connection could not be approved. Try again.")
}

func (e Endpoints) writeServiceError(w http.ResponseWriter, err error) {
	var protocolError *application.OAuthError
	if !errors.As(err, &protocolError) {
		e.Logger.Error("OAuth request failed", "error", err)
		writeProtocolError(w, http.StatusInternalServerError, application.OAuthErrorServerError, "The authorization server could not complete the request.")
		return
	}
	status := http.StatusBadRequest
	if protocolError.Code == application.OAuthErrorTemporarilyUnavailable {
		status = http.StatusServiceUnavailable
	}
	writeProtocolError(w, status, protocolError.Code, protocolError.Description)
}

// writeProtocolError renders an RFC 6749 section 5.2 error response.
func writeProtocolError(w http.ResponseWriter, status int, code, description string) {
	w.Header().Set("Pragma", "no-cache")
	writeJSON(w, status, map[string]string{"error": code, "error_description": description})
}

func redirectURIHost(value string) string {
	parsed, err := url.Parse(value)
	if err != nil {
		return ""
	}
	return parsed.Host
}

package web

import (
	"context"
	"errors"
	"io"
	"log/slog"
	"net/http"
	"net/http/httptest"
	"net/url"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"redlaunch/internal/auth"
	"redlaunch/internal/metrics"
	"redlaunch/internal/native/proxy"
	"redlaunch/internal/native/store"
	"redlaunch/internal/users"
)

type fakeProxy struct {
	installed bool
	domain    string
	progress  *proxy.Progress
	err       error
}

func (f *fakeProxy) Installed(context.Context) (bool, error) { return f.installed, nil }
func (f *fakeProxy) Domain(context.Context) (string, error)  { return f.domain, nil }
func (f *fakeProxy) Progress() (proxy.Progress, bool) {
	if f.progress == nil {
		return proxy.Progress{}, false
	}
	return *f.progress, true
}
func (f *fakeProxy) StartInstall(_ context.Context, domain string) error {
	if f.err != nil {
		return f.err
	}
	f.domain = domain
	f.progress = &proxy.Progress{State: "running", Stages: []proxy.Stage{{Label: "Install Caddy", State: "active"}}}
	return nil
}
func (f *fakeProxy) SetDomain(_ context.Context, domain string) error {
	if f.err != nil {
		return f.err
	}
	f.domain = domain
	return nil
}

type fakeMetrics struct{}

func (fakeMetrics) Collect(context.Context) (metrics.Snapshot, error) {
	return metrics.Snapshot{CPUUsagePercent: 12.5, TopCPU: []metrics.Process{{PID: 7, Name: "<script>"}}}, nil
}

type browser struct {
	t       *testing.T
	handler http.Handler
	host    string
	cookies map[string]*http.Cookie
}

func newBrowser(t *testing.T, service *fakeProxy) *browser {
	t.Helper()
	database, err := store.Open(t.Context(), filepath.Join(t.TempDir(), "panel.db"))
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = database.Close() })
	accounts, err := users.New(database)
	if err != nil {
		t.Fatal(err)
	}
	if err := accounts.Create(t.Context(), "admin@example.com", "correct password"); err != nil {
		t.Fatal(err)
	}
	authentication, err := auth.New(auth.Config{SessionSecret: strings.Repeat("s", 32)}, database)
	if err != nil {
		t.Fatal(err)
	}
	handler, err := New(Config{Authentication: authentication, Proxy: service, Metrics: fakeMetrics{}, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	routes, err := handler.Routes()
	if err != nil {
		t.Fatal(err)
	}
	return &browser{t: t, handler: routes, host: "localhost:8080", cookies: map[string]*http.Cookie{}}
}

func (b *browser) do(method, path string, form url.Values) *httptest.ResponseRecorder {
	b.t.Helper()
	request := httptest.NewRequest(method, path, strings.NewReader(form.Encode()))
	request.Host = b.host
	if form != nil {
		request.Header.Set("Content-Type", "application/x-www-form-urlencoded")
	}
	for _, cookie := range b.cookies {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	b.handler.ServeHTTP(response, request)
	for _, cookie := range response.Result().Cookies() {
		b.cookies[cookie.Name] = cookie
	}
	return response
}

var tokenPattern = regexp.MustCompile(`name="csrf_token" value="([0-9a-f]{64})"`)

func (b *browser) token(path string) string {
	b.t.Helper()
	match := tokenPattern.FindStringSubmatch(b.do(http.MethodGet, path, nil).Body.String())
	if match == nil {
		b.t.Fatalf("%s has no form token", path)
	}
	return match[1]
}

func (b *browser) signIn() {
	b.t.Helper()
	response := b.do(http.MethodPost, "/login", url.Values{"csrf_token": {b.token("/login")}, "email": {"admin@example.com"}, "password": {"correct password"}})
	if response.Code != http.StatusSeeOther {
		b.t.Fatalf("sign-in status = %d: %s", response.Code, response.Body)
	}
}

func TestNewRequiresAuthentication(t *testing.T) {
	if _, err := New(Config{Proxy: &fakeProxy{}, Metrics: fakeMetrics{}, Logger: slog.Default()}); err == nil {
		t.Fatal("the panel started without authentication")
	}
}

func TestEveryPageRequiresSignIn(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	for _, path := range []string{"/", "/setup", "/setup/status", "/dashboard", "/dashboard/metrics", "/settings", "/unknown"} {
		response := b.do(http.MethodGet, path, nil)
		if response.Code != http.StatusSeeOther || !strings.HasPrefix(response.Header().Get("Location"), "/login") {
			t.Errorf("%s: status %d, location %q", path, response.Code, response.Header().Get("Location"))
		}
	}
	for _, path := range []string{"/healthz", "/static/app.css", "/static/setup.js", "/static/redlaunch-mark.svg"} {
		if response := b.do(http.MethodGet, path, nil); response.Code != http.StatusOK {
			t.Errorf("%s: status %d", path, response.Code)
		}
	}
}

func TestSignInRejectsWrongPassword(t *testing.T) {
	b := newBrowser(t, &fakeProxy{})
	response := b.do(http.MethodPost, "/login", url.Values{"csrf_token": {b.token("/login")}, "email": {"admin@example.com"}, "password": {"wrong password"}})
	if response.Code != http.StatusUnauthorized || b.cookies["redlaunch_native_session"] != nil {
		t.Fatalf("status = %d", response.Code)
	}
}

func TestFirstRunSetup(t *testing.T) {
	service := &fakeProxy{}
	b := newBrowser(t, service)
	b.signIn()
	if response := b.do(http.MethodGet, "/dashboard", nil); response.Header().Get("Location") != "/setup" {
		t.Fatalf("dashboard before setup: %d %q", response.Code, response.Header().Get("Location"))
	}
	token := b.token("/setup")
	if response := b.do(http.MethodPost, "/setup", url.Values{"csrf_token": {strings.Repeat("0", 64)}}); response.Code != http.StatusForbidden || service.progress != nil {
		t.Fatalf("forged setup status = %d", response.Code)
	}
	response := b.do(http.MethodPost, "/setup", url.Values{"csrf_token": {token}, "domain": {"panel.example.com"}})
	if response.Code != http.StatusOK || !strings.Contains(response.Body.String(), `data-status-url="/setup/status"`) {
		t.Fatalf("setup status = %d: %s", response.Code, response.Body)
	}
	service.progress = &proxy.Progress{State: "failed", Err: errors.New("<b>apt</b>")}
	if body := b.do(http.MethodGet, "/setup/status", nil).Body.String(); !strings.Contains(body, "&lt;b&gt;apt") {
		t.Fatalf("failure is missing or not escaped: %s", body)
	}
	if body := b.do(http.MethodGet, "/setup", nil).Body.String(); strings.Contains(body, "data-setup-progress") {
		t.Fatal("setup cannot be repeated after a failure")
	}
	service.installed = true
	if response := b.do(http.MethodGet, "/setup", nil); response.Header().Get("Location") != "/dashboard" {
		t.Fatalf("setup after installation: %d", response.Code)
	}
}

func TestDashboardEscapesProcessNames(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	body := b.do(http.MethodGet, "/dashboard", nil).Body.String()
	if !strings.Contains(body, "12.5%") || !strings.Contains(body, "&lt;script&gt;") || strings.Contains(body, "<code title=\"<script>") {
		t.Fatalf("dashboard: %s", body)
	}
}

func TestSettingsDomain(t *testing.T) {
	service := &fakeProxy{installed: true}
	b := newBrowser(t, service)
	b.signIn()
	form := url.Values{"csrf_token": {b.token("/settings")}, "domain": {"panel.example.com"}}
	if response := b.do(http.MethodPost, "/settings/domain", form); response.Code != http.StatusSeeOther || service.domain != "panel.example.com" {
		t.Fatalf("status = %d, domain = %q", response.Code, service.domain)
	}
	service.err = proxy.ErrDomainInvalid
	if response := b.do(http.MethodPost, "/settings/domain", form); response.Code != http.StatusBadRequest {
		t.Fatalf("invalid domain status = %d", response.Code)
	}
	service.err = errors.New("internal path /etc/caddy")
	if response := b.do(http.MethodPost, "/settings/domain", form); response.Code != http.StatusBadGateway || strings.Contains(response.Body.String(), "/etc/caddy") {
		t.Fatalf("failed change: %d %s", response.Code, response.Body)
	}
}

func TestCookiesAreSecureOnlyOnThePublicHostname(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true, domain: "panel.example.com"})
	b.signIn()
	if b.cookies["redlaunch_native_session"].Secure {
		t.Fatal("the tunnel cookie would be unusable over HTTP")
	}
	b.host, b.cookies = "panel.example.com", map[string]*http.Cookie{}
	b.signIn()
	if !b.cookies["redlaunch_native_session"].Secure || !b.cookies["redlaunch_native_csrf"].Secure {
		t.Fatal("public cookies are not marked Secure")
	}
}

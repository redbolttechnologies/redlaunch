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
	"redlaunch/internal/native/update"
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

type fakeUpdater struct {
	started  string
	progress *update.Progress
	err      error
}

func (f *fakeUpdater) Check(context.Context) (update.Status, error) {
	return update.Status{Latest: "v2.0.0", URL: "https://github.com/r", Available: true}, f.err
}
func (f *fakeUpdater) Start(version string) error {
	if f.err == nil {
		f.started = version
	}
	return f.err
}
func (f *fakeUpdater) Progress() (update.Progress, bool, error) {
	if f.progress == nil {
		return update.Progress{}, false, nil
	}
	return *f.progress, true, nil
}

type browser struct {
	updater *fakeUpdater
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
	updater := &fakeUpdater{}
	handler, err := New(Config{Authentication: authentication, Proxy: service, Metrics: fakeMetrics{}, Users: accounts, Updater: updater, Logger: slog.New(slog.NewTextHandler(io.Discard, nil))})
	if err != nil {
		t.Fatal(err)
	}
	routes, err := handler.Routes()
	if err != nil {
		t.Fatal(err)
	}
	return &browser{updater: updater, t: t, handler: routes, host: "localhost:8080", cookies: map[string]*http.Cookie{}}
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
	for _, path := range []string{"/", "/setup", "/setup/status", "/dashboard", "/dashboard/metrics", "/settings", "/settings/update", "/settings/update/check", "/settings/update/status", "/unknown"} {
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

func TestUserManagement(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/settings")
	post := func(path string, form url.Values) *httptest.ResponseRecorder {
		form.Set("csrf_token", token)
		return b.do(http.MethodPost, path, form)
	}
	if response := b.do(http.MethodPost, "/settings/users", url.Values{"email": {"x@example.com"}}); response.Code != http.StatusForbidden {
		t.Fatalf("forged request status = %d", response.Code)
	}
	if response := post("/settings/users/delete", url.Values{"id": {"1"}}); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "last user cannot be deleted.") {
		t.Fatalf("last user: %d", response.Code)
	}
	for want, form := range map[string]url.Values{
		"The passwords do not match.":       {"email": {"b@example.com"}, "password": {"long password"}, "password_confirmation": {"different"}},
		"Use a password of 8–128":           {"email": {"b@example.com"}, "password": {"short"}, "password_confirmation": {"short"}},
		"Enter a valid email address.":      {"email": {"nobody"}, "password": {"long password"}, "password_confirmation": {"long password"}},
		"this email address already exists": {"email": {"admin@example.com"}, "password": {"long password"}, "password_confirmation": {"long password"}},
	} {
		response := post("/settings/users", form)
		if body := response.Body.String(); response.Code != http.StatusBadRequest || !strings.Contains(body, want) || strings.Contains(body, "long password") {
			t.Errorf("%s: status %d", want, response.Code)
		}
	}
	if response := post("/settings/users", url.Values{"email": {"b@example.com"}, "password": {"long password"}, "password_confirmation": {"long password"}}); response.Code != http.StatusSeeOther {
		t.Fatalf("create status = %d", response.Code)
	}
	if body := b.do(http.MethodGet, "/settings?user_action=delete&user_id=2", nil).Body.String(); !strings.Contains(body, "Remove <span data-user-display>b@example.com</span>") {
		t.Fatal("the delete dialog does not name the user")
	}
	if response := post("/settings/users/delete", url.Values{"id": {"2"}}); response.Code != http.StatusSeeOther {
		t.Fatalf("delete status = %d", response.Code)
	}
	if response := post("/settings/users/password", url.Values{"id": {"1"}, "password": {"another password"}, "password_confirmation": {"another password"}}); response.Code != http.StatusSeeOther {
		t.Fatalf("password status = %d", response.Code)
	}
	if response := b.do(http.MethodGet, "/settings", nil); !strings.HasPrefix(response.Header().Get("Location"), "/login") {
		t.Fatal("the session survived a password change")
	}
}

func TestUpdate(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/settings/update/check")
	if response := b.do(http.MethodPost, "/settings/update", url.Values{"version": {"v2.0.0"}}); response.Code != http.StatusForbidden || b.updater.started != "" {
		t.Fatalf("forged request status = %d", response.Code)
	}
	if response := b.do(http.MethodPost, "/settings/update", url.Values{"csrf_token": {token}, "version": {"v2.0.0"}}); response.Header().Get("Location") != "/settings/update" || b.updater.started != "v2.0.0" {
		t.Fatalf("update status = %d", response.Code)
	}
	for want, job := range map[string]update.Progress{
		`data-state="running"`:                       {State: "running", To: "v2.0.0"},
		"Updated to v2.0.0":                          {State: "complete", Downloaded: true, To: "v2.0.0"},
		"Nothing was changed":                        {State: "failed", From: "v1.0.0", To: "v2.0.0"},
		"v2.0.0 did not start, so v1.0.0":            {State: "rolled_back", Downloaded: true, From: "v1.0.0", To: "v2.0.0"},
		"restoring v1.0.0 also failed":               {State: "failed", Downloaded: true, From: "v1.0.0", To: "v2.0.0"},
		"The panel is restarting. This page reconne": {State: "running", Downloaded: true, To: "v2.0.0"},
	} {
		b.updater.progress = &job
		for _, path := range []string{"/settings/update", "/settings/update/status"} {
			if body := b.do(http.MethodGet, path, nil).Body.String(); !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
	}
	b.updater.err = errors.New("secret detail")
	if body := b.do(http.MethodGet, "/settings/update/check", nil).Body.String(); !strings.Contains(body, "Release information is unavailable") || strings.Contains(body, "secret detail") {
		t.Fatalf("failed check: %s", body)
	}
}

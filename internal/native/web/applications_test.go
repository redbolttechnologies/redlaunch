package web

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/envfile"
	"redlaunch/internal/native/store"
)

type fakeApplications struct {
	calls []string
	err   error
	// created means that only the deployment of a new application fails.
	created    bool
	deployment apps.Deployment
}

func (f *fakeApplications) call(format string, args ...any) error {
	f.calls = append(f.calls, fmt.Sprintf(format, args...))
	return f.err
}
func (f *fakeApplications) List(context.Context) ([]apps.Overview, error) {
	return []apps.Overview{
		{Application: store.Application{ID: 2, Name: "docs", Type: "static", Port: 20001}},
		{Application: store.Application{ID: 1, Name: "shop", Type: "service", Command: `./shop "<b>"`, Runtime: "go", Line: "1.26", Port: 20000}, State: "running", NeedsRestart: true},
	}, nil
}
func (f *fakeApplications) Get(ctx context.Context, name string) (apps.Overview, error) {
	all, _ := f.List(ctx)
	for _, a := range all {
		if a.Name == name {
			return a, nil
		}
	}
	return apps.Overview{}, store.ErrApplicationNotFound
}
func (f *fakeApplications) Create(_ context.Context, name, kind string, input apps.Input) (store.Application, error) {
	return store.Application{Name: name}, f.call("create %s %s %+v", name, kind, input)
}
func (f *fakeApplications) CreateFrom(_ context.Context, name, kind string, input apps.Input, archive io.Reader) (store.Application, apps.Deployment, error) {
	contents, _ := io.ReadAll(archive)
	err := f.call("create %s %s %+v from %s", name, kind, input, contents)
	if err != nil && !f.created {
		return store.Application{}, apps.Deployment{}, err
	}
	return store.Application{Name: name}, f.deployment, err
}
func (f *fakeApplications) Deploy(_ context.Context, name string, archive io.Reader) (apps.Deployment, error) {
	contents, _ := io.ReadAll(archive)
	return f.deployment, f.call("deploy %s %s", name, contents)
}
func (f *fakeApplications) Update(_ context.Context, name string, input apps.Input) error {
	return f.call("update %s %+v", name, input)
}
func (f *fakeApplications) Delete(_ context.Context, name string, files bool) error {
	return f.call("delete %s %t", name, files)
}
func (f *fakeApplications) Restart(_ context.Context, name string) error {
	return f.call("restart %s", name)
}
func (f *fakeApplications) Stop(_ context.Context, name string) error { return f.call("stop %s", name) }
func (f *fakeApplications) Environment(context.Context, string) (apps.Environment, error) {
	return apps.Environment{Variables: []envfile.Variable{{Name: "MODE", Value: "<i>x</i>"}}, Secrets: []string{"TOKEN"}}, nil
}
func (f *fakeApplications) SetVariable(_ context.Context, name string, secret bool, original, key, value string) error {
	return f.call("set %s %t %s %s %s", name, secret, original, key, value)
}
func (f *fakeApplications) DeleteVariable(_ context.Context, name string, secret bool, key string) error {
	return f.call("unset %s %t %s", name, secret, key)
}
func (f *fakeApplications) Sandbox(context.Context) (apps.Sandbox, error) {
	return apps.Sandbox{Missing: []string{"ProtectProc"}}, nil
}

func (f *fakeApplications) RedactedLogs(context.Context, string) ([]string, error) {
	return []string{"first", "password [secret]"}, f.err
}
func (f *fakeApplications) SSHKeys(context.Context, string) ([]store.SSHKey, error) {
	return []store.SSHKey{{ID: 3, Name: "<b>ci", Fingerprint: "SHA256:abc"}}, nil
}
func (f *fakeApplications) CreateSSHKey(_ context.Context, name, label string) (apps.NewSSHKey, error) {
	return apps.NewSSHKey{PrivateKey: "PRIVATE"}, f.call("key %s %s", name, label)
}
func (f *fakeApplications) RevokeSSHKey(_ context.Context, name string, id int64) error {
	return f.call("revoke %s %d", name, id)
}
func (f *fakeApplications) HostKeys() ([]application.SSHHostKey, error) {
	return []application.SSHHostKey{{PublicKey: "ssh-ed25519 HOSTKEY"}}, nil
}
func (f *fakeApplications) Logs(context.Context, string) ([]string, error) {
	return []string{"started <b>now</b>"}, nil
}
func (f *fakeApplications) WriteLogs(_ context.Context, name string, output io.Writer) error {
	_, err := io.WriteString(output, "log of "+name)
	return err
}

func TestApplicationPages(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	for path, wants := range map[string][]string{
		"/applications":                                                {"127.0.0.1:20000", "Restart needed", "<code>ProtectProc</code>", "Static files"},
		"/applications/new?type=service":                               {`<option value="go/1.26">Go 1.26</option>`, "Start command"},
		"/applications/new?type=static":                                {"Single-page application"},
		"/applications/shop":                                           {"app-shop", "/srv/redlaunch/applications/shop/app", "&lt;i&gt;x&lt;/i&gt;", "TOKEN", `<option value="go/1.26" selected>`, "&lt;b&gt;"},
		"/applications/shop?tab=variables&action=edit&name=MODE":       {"Edit variable</h2>", `spellcheck="false">&lt;i&gt;x&lt;/i&gt;</textarea>`},
		"/applications/shop?tab=secrets&action=edit&name=TOKEN":        {"Replace secret</h2>", `spellcheck="false"></textarea>`},
		"/applications/shop?tab=secrets&action=delete-variable&name=T": {"Delete secret</h2>"},
		"/applications/shop?tab=settings&action=delete":                {"Delete shop</h2>", "Also delete all files"},
		"/applications/shop?tab=logs":                                  {"started &lt;b&gt;now&lt;/b&gt;", `href="/applications/shop/logs" download`},
		"/applications/docs?tab=logs":                                  {`id="overview-panel" role="tabpanel" aria-labelledby="overview-tab" tabindex="0">`},
		"/applications/shop?tab=domains":                               {`href="https://shop.example.com/api"`, `action=route&amp;id=4`},
		"/applications/shop?tab=domains&action=route":                  {"Add domain</h2>"},
		"/applications/shop?tab=domains&action=route&id=4":             {"Edit domain</h2>", `name="route_id" value="4"`, `value="/api"`},
		"/applications/shop?tab=domains&action=delete-route&id=4":      {"Remove domain</h2>"},
		"/applications/shop?tab=deploy":                                {"&lt;b&gt;ci", "SHA256:abc", "YOUR_SERVER ssh-ed25519 HOSTKEY", "app-shop@YOUR_SERVER:app/", "/api/v1/applications/shop/restart", `action="/applications/shop/deploy"`, "Set a domain for the panel"},
		"/applications/shop?tab=deploy&action=key":                     {"Create SSH key</h2>", `action="/applications/shop/ssh-keys"`},
		"/applications/shop?tab=deploy&action=revoke-key&id=3":         {"Revoke SSH key</h2>", `name="id" value="3"`},
		"/applications/shop?tab=deploy&action=token":                   {"Create API token</h2>", `action="/applications/shop/api-tokens"`, `<option value="restart">`, `<option value="deploy">`},
		"/settings?action=token":                                       {"Create API token</h2>", `action="/settings/api-tokens"`},
		"/applications/shop/proxy":                                     {"Override the defaults", `value="&lt;i&gt;&#34;x"`},
		"/settings/proxy":                                              {"Proxy defaults</h1>"},
		"/settings":                                                    {`href="/settings/proxy"`},
		"/runtimes":                                                    {`Used by <a href="/applications/shop">shop</a>`, "Restart applications"},
	} {
		body := b.do(http.MethodGet, path, nil).Body.String()
		for _, want := range wants {
			if !strings.Contains(body, want) {
				t.Errorf("%s lacks %q", path, want)
			}
		}
		if strings.Contains(body, "<i>x") || strings.Contains(body, "<b>") {
			t.Errorf("%s contains unescaped values", path)
		}
	}
	if body := b.do(http.MethodGet, "/applications/docs", nil).Body.String(); strings.Contains(body, "Secrets") || strings.Contains(body, "/docs/restart") {
		t.Error("a static site has service controls")
	} else if strings.Contains(body, "/restart") {
		t.Error("a static site offers restarts")
	} else if !strings.Contains(body, `action="/applications/docs/deploy"`) || !strings.Contains(body, "API tokens") {
		t.Error("a static site cannot be deployed")
	}
	if body := b.do(http.MethodGet, "/applications/shop?tab=deploy&action=revoke-key&id=9", nil).Body.String(); strings.Contains(body, "<dialog") {
		t.Error("an unknown key can be revoked")
	}
	if body := b.do(http.MethodGet, "/applications/shop/proxy", nil).Body.String(); strings.Contains(body, "brotli") {
		t.Error("Brotli is offered, but Caddy's package cannot use it")
	}
	if body := b.do(http.MethodGet, "/applications/shop?tab=domains&action=route&id=99", nil).Body.String(); strings.Contains(body, "<dialog") {
		t.Error("another application's domain can be edited")
	}
	response := b.do(http.MethodGet, "/applications/shop/logs", nil)
	if response.Body.String() != "log of shop" || response.Header().Get("Content-Disposition") != `attachment; filename="shop.log"` || response.Header().Get("Cache-Control") != "no-store" {
		t.Errorf("log download: %v %q", response.Header(), response.Body)
	}
	if response := b.do(http.MethodGet, "/applications/docs/logs", nil); response.Code != http.StatusNotFound {
		t.Errorf("logs of a static site: status %d", response.Code)
	}
	if response := b.do(http.MethodGet, "/applications/missing", nil); response.Code != http.StatusNotFound {
		t.Errorf("missing application: status %d", response.Code)
	}
}

func TestApplicationChanges(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/applications/new")
	for _, test := range []struct {
		path string
		form url.Values
		call string
		next string
	}{
		{"/applications", url.Values{"name": {"shop"}, "type": {"service"}, "command": {"./x"}, "runtime": {"go/1.26"}}, "create shop service {Command:./x Runtime:go Line:1.26 Fallback:false}", "/applications/shop?done=created&tab=overview"},
		{"/applications/shop/settings", url.Values{"command": {"./y"}, "runtime": {""}}, "update shop {Command:./y Runtime: Line: Fallback:false}", "/applications/shop?done=saved&tab=settings"},
		{"/applications/shop/restart", url.Values{}, "restart shop", "/applications/shop?done=started&tab=overview"},
		{"/applications/shop/stop", url.Values{}, "stop shop", "/applications/shop?done=stopped&tab=overview"},
		{"/applications/shop/delete", url.Values{}, "delete shop false", "/applications?done=kept"},
		{"/applications/shop/delete", url.Values{"files": {"delete"}}, "delete shop true", "/applications?done=deleted"},
		{"/applications/shop/variables", url.Values{"kind": {"secret"}, "key": {"A"}, "value": {"b"}}, "set shop true  A b", "/applications/shop?done=variable&tab=secrets"},
		{"/applications/shop/variables/delete", url.Values{"kind": {"variable"}, "key": {"A"}}, "unset shop false A", "/applications/shop?done=variable&tab=variables"},
		{"/runtimes/restart", url.Values{"runtime": {"go"}, "line": {"1.26"}}, "restart shop", "/runtimes?done=restarted"},
	} {
		b.applications.calls = nil
		if response := b.do(http.MethodPost, test.path, test.form); response.Code != http.StatusForbidden || len(b.applications.calls) != 0 {
			t.Errorf("%s accepted a forged request", test.path)
		}
		test.form.Set("csrf_token", token)
		response := b.do(http.MethodPost, test.path, test.form)
		if response.Code != http.StatusSeeOther || response.Header().Get("Location") != test.next || strings.Join(b.applications.calls, ",") != test.call {
			t.Errorf("%s: status %d, location %q, calls %q", test.path, response.Code, response.Header().Get("Location"), b.applications.calls)
		}
	}
	for err, status := range map[error]int{&apps.InputError{Message: "Not <allowed>."}: 400, apps.ErrStopped: 409, errors.New("hidden detail"): 500} {
		b.applications.err = err
		for path, form := range map[string]url.Values{"/applications": {"type": {"service"}, "command": {"kept input"}}, "/applications/shop/settings": {"command": {"kept input"}}, "/applications/shop/restart": {}, "/applications/shop/delete": {}, "/applications/shop/variables": {"kind": {"secret"}, "key": {"A"}, "value": {"hidden detail"}}} {
			form.Set("csrf_token", token)
			response := b.do(http.MethodPost, path, form)
			body := response.Body.String()
			if response.Code != status || strings.Contains(body, "hidden detail") || strings.Contains(body, "<allowed>") {
				t.Errorf("%s with %v: status %d", path, err, response.Code)
			}
			if form.Has("command") && !strings.Contains(body, `value="kept input"`) {
				t.Errorf("%s lost the input", path)
			}
		}
	}
}

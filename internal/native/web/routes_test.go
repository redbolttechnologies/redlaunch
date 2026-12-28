package web

import (
	"errors"
	"net/http"
	"net/url"
	"strings"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/native/proxy"
)

func TestRouteAndProxyChanges(t *testing.T) {
	service := &fakeProxy{installed: true}
	b := newBrowser(t, service)
	b.signIn()
	token := b.token("/applications/new")
	for _, test := range []struct {
		path string
		form url.Values
		call string
		next string
	}{
		// The port and the application never come from the form.
		{"/applications/shop/routes", url.Values{"host": {"a.example.com"}, "path": {"/x"}, "service_path": {"/"}, "port": {"22"}}, "save {ID:0 ApplicationID:0 Host:a.example.com Path:/x ServicePath:/ Port:20000}", "/applications/shop?done=route&tab=domains"},
		{"/applications/shop/routes", url.Values{"route_id": {"4"}, "host": {"a.example.com"}}, "save {ID:4 ApplicationID:0 Host:a.example.com Path: ServicePath: Port:20000}", "/applications/shop?done=route&tab=domains"},
		{"/applications/shop/routes/delete", url.Values{"route_id": {"4"}}, "delete 0 4", "/applications/shop?done=unrouted&tab=domains"},
		{"/applications/shop/proxy", url.Values{"body_enabled": {"on"}, "body_bytes": {"100"}}, "settings 0 &{Bytes:100}", "/applications/shop?done=proxy&tab=domains"},
		{"/settings/proxy", url.Values{}, "settings 0 <nil>", "/settings?saved=proxy"},
	} {
		service.calls = nil
		if response := b.do(http.MethodPost, test.path, test.form); response.Code != http.StatusForbidden || len(service.calls) != 0 {
			t.Errorf("%s accepted a forged request", test.path)
		}
		test.form.Set("csrf_token", token)
		response := b.do(http.MethodPost, test.path, test.form)
		if response.Code != http.StatusSeeOther || response.Header().Get("Location") != test.next || strings.Join(service.calls, ",") != test.call {
			t.Errorf("%s: status %d, location %q, calls %q", test.path, response.Code, response.Header().Get("Location"), service.calls)
		}
	}
	for err, status := range map[error]int{proxy.ErrDomainInvalid: 400, proxy.ErrPathInvalid: 400, proxy.ErrHostInUse: 400, proxy.ErrRouteNotFound: 400, errors.New("hidden detail"): 502} {
		service.err = err
		response := b.do(http.MethodPost, "/applications/shop/routes", url.Values{"csrf_token": {token}, "host": {"<kept>"}})
		if body := response.Body.String(); response.Code != status || !strings.Contains(body, `value="&lt;kept&gt;"`) || !strings.Contains(body, `role="alert"`) || strings.Contains(body, "hidden detail") {
			t.Errorf("%v: status %d", err, response.Code)
		}
	}
	for err, status := range map[error]int{application.ErrInvalidProxySettings: 400, errors.New("hidden detail"): 502} {
		service.err = err
		response := b.do(http.MethodPost, "/settings/proxy", url.Values{"csrf_token": {token}, "cache_enabled": {"on"}, "cache_control": {"no-store"}})
		if body := response.Body.String(); response.Code != status || !strings.Contains(body, `value="no-store"`) || strings.Contains(body, "hidden detail") {
			t.Errorf("settings with %v: status %d", err, response.Code)
		}
	}
	service.err = nil
	if response := b.do(http.MethodPost, "/settings/proxy", url.Values{"csrf_token": {token}, "body_enabled": {"on"}, "body_bytes": {"1x"}}); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), `value="1x"`) {
		t.Errorf("invalid number: status %d", response.Code)
	}
	service.err = proxy.ErrHostInUse
	if response := b.do(http.MethodPost, "/settings/domain", url.Values{"csrf_token": {token}, "domain": {"shop.example.com"}}); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "already uses this domain") {
		t.Errorf("panel domain in use: status %d", response.Code)
	}
}

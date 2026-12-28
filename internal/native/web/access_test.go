package web

import (
	"encoding/json"
	"errors"
	"net/http"
	"net/http/httptest"
	"net/url"
	"regexp"
	"strings"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/native/apps"
)

func TestSSHKeyChanges(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/applications/new")
	if response := b.do(http.MethodPost, "/applications/shop/ssh-keys", url.Values{"label": {"ci"}}); response.Code != http.StatusForbidden || len(b.applications.calls) != 0 {
		t.Fatal("a forged request created a key")
	}
	response := b.do(http.MethodPost, "/applications/shop/ssh-keys", url.Values{"csrf_token": {token}, "label": {"ci"}})
	if response.Code != http.StatusCreated || !strings.Contains(response.Body.String(), ">PRIVATE</textarea>") || response.Header().Get("Cache-Control") != "no-store" || strings.Contains(response.Body.String(), "<dialog") {
		t.Fatalf("status %d", response.Code)
	}
	if strings.Contains(b.do(http.MethodGet, "/applications/shop?tab=deploy", nil).Body.String(), "PRIVATE") {
		t.Fatal("the private key is shown again")
	}
	response = b.do(http.MethodPost, "/applications/shop/ssh-keys/revoke", url.Values{"csrf_token": {token}, "id": {"3"}})
	if response.Header().Get("Location") != "/applications/shop?tab=deploy" || strings.Join(b.applications.calls, ",") != "key shop ci,revoke shop 3" {
		t.Fatalf("location %q, calls %q", response.Header().Get("Location"), b.applications.calls)
	}
	for err, status := range map[error]int{&apps.InputError{Message: "Not accepted."}: 400, errors.New("hidden detail"): 500} {
		b.applications.err = err
		response := b.do(http.MethodPost, "/applications/shop/ssh-keys", url.Values{"csrf_token": {token}, "label": {"kept"}})
		if body := response.Body.String(); response.Code != status || !strings.Contains(body, `value="kept"`) || strings.Contains(body, "hidden detail") || strings.Contains(body, "PRIVATE") {
			t.Errorf("%v: status %d", err, response.Code)
		}
	}
}

var newTokenPattern = regexp.MustCompile(`rlr_[0-9a-f]{64}`)

func TestAPITokens(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	form := b.token("/applications/new")
	create := func(path, expires string) string {
		t.Helper()
		response := b.do(http.MethodPost, path, url.Values{"csrf_token": {form}, "label": {"ci"}, "expires": {expires}})
		token := newTokenPattern.FindString(response.Body.String())
		if response.Code != http.StatusCreated || token == "" {
			t.Fatalf("%s: status %d", path, response.Code)
		}
		return token
	}
	limited, server := create("/applications/shop/api-tokens", "90"), create("/settings/api-tokens", "never")
	tokens, err := b.tokens.List(t.Context())
	if err != nil || len(tokens) != 2 || tokens[0].ApplicationID != 1 || tokens[0].ExpiresAt == nil || tokens[1].Scope != application.APITokenScopeManage || tokens[1].ExpiresAt != nil {
		t.Fatalf("tokens = %+v, %v", tokens, err)
	}
	for _, expires := range []string{"", "0", "-1", "9999"} {
		if response := b.do(http.MethodPost, "/settings/api-tokens", url.Values{"csrf_token": {form}, "label": {"ci"}, "expires": {expires}}); response.Code != http.StatusBadRequest {
			t.Errorf("expiry %q: status %d", expires, response.Code)
		}
	}
	for _, path := range []string{"/settings", "/applications/shop?tab=deploy"} {
		if body := b.do(http.MethodGet, path, nil).Body.String(); newTokenPattern.MatchString(body) || strings.Count(body, "rlr_") != 1 {
			t.Errorf("%s shows a whole token, or tokens that belong elsewhere", path)
		}
	}

	call := func(method, path, authorization string) *httptest.ResponseRecorder {
		request := httptest.NewRequest(method, path, nil)
		request.Host = "127.0.0.1:8080"
		request.Header.Set("Authorization", authorization)
		response := httptest.NewRecorder()
		b.handler.ServeHTTP(response, request)
		return response
	}
	b.applications.calls = nil
	for _, test := range []struct {
		name, authorization string
		status, calls       int
	}{
		{"shop", "Bearer " + limited, 200, 1},
		{"shop", "bearer " + server, 200, 1},
		{"docs", "Bearer " + server, 200, 1},
		{"docs", "Bearer " + limited, 403, 0},
		{"missing", "Bearer " + limited, 403, 0},
		{"missing", "Bearer " + server, 404, 0},
		{"shop", "", 401, 0},
		{"shop", limited, 401, 0},
		{"shop", "Basic " + limited, 401, 0},
		{"shop", "Bearer " + limited[:67] + "g", 401, 0},
	} {
		b.applications.calls = nil
		response := call(http.MethodPost, "/api/v1/applications/"+test.name+"/restart", test.authorization)
		var body map[string]string
		if err := json.Unmarshal(response.Body.Bytes(), &body); err != nil || response.Code != test.status || len(b.applications.calls) != test.calls {
			t.Errorf("%s with %.12q: status %d, body %q", test.name, test.authorization, response.Code, response.Body)
		}
	}
	// A session is no substitute for a token, and a token none for a session.
	if response := b.do(http.MethodPost, "/api/v1/applications/shop/restart", nil); response.Code != http.StatusUnauthorized {
		t.Errorf("session on the API: status %d", response.Code)
	}
	if response := call(http.MethodGet, "/applications/shop", "Bearer "+server); response.Code != http.StatusSeeOther {
		t.Errorf("token on a page: status %d", response.Code)
	}
	if response := call(http.MethodPost, "/applications/shop/restart", "Bearer "+server); response.Code == http.StatusOK || len(b.applications.calls) != 0 {
		t.Errorf("token on a form: status %d", response.Code)
	}
	b.applications.err = apps.ErrStopped
	if response := call(http.MethodPost, "/api/v1/applications/shop/restart", "Bearer "+limited); response.Code != http.StatusConflict || !strings.Contains(response.Body.String(), "error") {
		t.Errorf("failed start: status %d", response.Code)
	}
	b.applications.err = nil

	// A page only revokes the tokens it lists.
	revoke := func(path, id string) {
		b.do(http.MethodPost, path, url.Values{"csrf_token": {form}, "id": {id}})
	}
	revoke("/settings/api-tokens/revoke", "1")
	revoke("/applications/shop/api-tokens/revoke", "2")
	if tokens, _ := b.tokens.List(t.Context()); len(tokens) != 2 {
		t.Fatal("a token was revoked from another page")
	}
	revoke("/applications/shop/api-tokens/revoke", "1")
	if response := call(http.MethodPost, "/api/v1/applications/shop/restart", "Bearer "+limited); response.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token: status %d", response.Code)
	}
}

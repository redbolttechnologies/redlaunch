package web

import (
	"encoding/json"
	"errors"
	"fmt"
	"net/http"
	"net/http/httptest"
	"net/url"
	"slices"
	"strings"
	"testing"

	"redlaunch/internal/application"
	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/job"
)

const (
	mcpCallback  = "http://127.0.0.1:1234/callback"
	mcpVerifier  = "dBjftJeZ4CVP-mB92K27uhbUJU1p1r_wW1gFWFOEjXk"
	mcpChallenge = "E9Melhoa2OwvFrEMTJguCHaoeK1t8URWbuGJSstw-cM"
)

// send makes a request without the cookies of the browser.
func (b *browser) send(method, path, body string, header map[string]string) *httptest.ResponseRecorder {
	request := httptest.NewRequest(method, path, strings.NewReader(body))
	request.Host = b.host
	for name, value := range header {
		request.Header.Set(name, value)
	}
	response := httptest.NewRecorder()
	b.handler.ServeHTTP(response, request)
	return response
}

func decodeJSON[T any](t *testing.T, response *httptest.ResponseRecorder) T {
	t.Helper()
	var result T
	if err := json.Unmarshal(response.Body.Bytes(), &result); err != nil {
		t.Fatalf("status %d, body %q: %v", response.Code, response.Body, err)
	}
	return result
}

func (b *browser) authorization(resource, client string) url.Values {
	return url.Values{"client_id": {client}, "redirect_uri": {mcpCallback}, "response_type": {"code"}, "state": {"state-1"},
		"code_challenge": {mcpChallenge}, "code_challenge_method": {"S256"}, "resource": {resource}}
}

func (b *browser) registerClient() string {
	b.t.Helper()
	response := b.send(http.MethodPost, "/oauth/register", `{"client_name":"<b>Assistant","redirect_uris":["`+mcpCallback+`"]}`, map[string]string{"Content-Type": "application/json"})
	id, _ := decodeJSON[map[string]any](b.t, response)["client_id"].(string)
	if response.Code != http.StatusCreated || id == "" {
		b.t.Fatalf("registration: status %d", response.Code)
	}
	return id
}

// connect approves a client for an MCP endpoint and returns its access token.
func (b *browser) connect(path string) string {
	b.t.Helper()
	resource := "http://" + b.host + path
	form := b.authorization(resource, b.registerClient())
	consent := b.do(http.MethodGet, "/oauth/authorize?"+form.Encode(), nil)
	token := tokenPattern.FindStringSubmatch(consent.Body.String())
	if consent.Code != http.StatusOK || token == nil || strings.Contains(consent.Body.String(), "<b>Assistant") {
		b.t.Fatalf("consent: status %d, body %s", consent.Code, consent.Body)
	}
	form.Set("csrf_token", token[1])
	form.Set("decision", "approve")
	location, err := url.Parse(b.do(http.MethodPost, "/oauth/authorize", form).Header().Get("Location"))
	if err != nil || location.Query().Get("code") == "" || location.Query().Get("state") != "state-1" {
		b.t.Fatalf("approval: %v, %v", location, err)
	}
	exchange := url.Values{"grant_type": {"authorization_code"}, "client_id": form["client_id"], "code": {location.Query().Get("code")},
		"redirect_uri": {mcpCallback}, "code_verifier": {mcpVerifier}, "resource": {resource}}
	response := b.send(http.MethodPost, "/oauth/token", exchange.Encode(), map[string]string{"Content-Type": "application/x-www-form-urlencoded"})
	access, _ := decodeJSON[map[string]any](b.t, response)["access_token"].(string)
	if access == "" {
		b.t.Fatalf("token: status %d", response.Code)
	}
	return access
}

func (b *browser) rpc(path, token, method string, params any) *httptest.ResponseRecorder {
	message, _ := json.Marshal(map[string]any{"jsonrpc": "2.0", "id": 1, "method": method, "params": params})
	return b.send(http.MethodPost, path, string(message), map[string]string{"Authorization": "Bearer " + token, "Content-Type": "application/json", "Accept": "application/json, text/event-stream"})
}

// tool returns the text of a tool's answer, and whether it is an error of the
// tool or of the protocol.
func (b *browser) tool(path, token, name string, arguments map[string]any) (text string, failed bool) {
	b.t.Helper()
	answer := decodeJSON[struct {
		Result struct {
			Content []struct{ Text string }
			IsError bool
		}
		Error *struct{ Message string }
	}](b.t, b.rpc(path, token, "tools/call", map[string]any{"name": name, "arguments": arguments}))
	if answer.Error != nil {
		return answer.Error.Message, true
	}
	return answer.Result.Content[0].Text, answer.Result.IsError
}

func newConnectedBrowser(t *testing.T) *browser {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	return b
}

func TestMCPSignIn(t *testing.T) {
	b := newConnectedBrowser(t)
	for _, path := range []string{mcpReadPath, mcpManagePath} {
		response := b.rpc(path, "", "tools/list", map[string]any{})
		challenge := response.Header().Get("WWW-Authenticate")
		if response.Code != http.StatusUnauthorized || !strings.Contains(challenge, `resource_metadata="http://localhost:8080/.well-known/oauth-protected-resource`+path+`"`) {
			t.Fatalf("%s: status %d, challenge %q", path, response.Code, challenge)
		}
		metadata := decodeJSON[map[string]any](t, b.send(http.MethodGet, "/.well-known/oauth-protected-resource"+path, "", nil))
		if metadata["resource"] != "http://localhost:8080"+path || metadata["resource_name"] != "Redlaunch Native MCP" {
			t.Fatalf("metadata = %v", metadata)
		}
	}
	server := decodeJSON[map[string]any](t, b.send(http.MethodGet, "/.well-known/oauth-authorization-server", "", nil))
	if server["issuer"] != "http://localhost:8080" {
		t.Fatalf("server = %v", server)
	}

	client := b.registerClient()
	form := b.authorization("http://localhost:8080"+mcpManagePath, client)
	if response := b.send(http.MethodGet, "/oauth/authorize?"+form.Encode(), "", nil); !strings.HasPrefix(response.Header().Get("Location"), "/login?next=") {
		t.Fatalf("anonymous consent: status %d", response.Code)
	}
	if response := b.do(http.MethodPost, "/oauth/authorize", form); response.Code != http.StatusForbidden {
		t.Fatalf("forged approval: status %d", response.Code)
	}
	for _, resource := range []string{"", "http://localhost:8080/mcp", "http://localhost:8080/mcp/apps/1", "https://other.example.com/mcp/read"} {
		if response := b.do(http.MethodGet, "/oauth/authorize?"+b.authorization(resource, client).Encode(), nil); response.Code != http.StatusBadRequest {
			t.Errorf("resource %q: status %d", resource, response.Code)
		}
	}
	if body := b.do(http.MethodGet, "/oauth/authorize?"+form.Encode(), nil).Body.String(); !strings.Contains(body, "delete applications and databases") || !strings.Contains(body, "Redlaunch Native") {
		t.Error("the consent page does not explain the access")
	}

	manual, err := b.tokens.Create(t.Context(), application.APITokenInput{Scope: application.APITokenScopeManage, DisplayName: "ci"})
	if err != nil {
		t.Fatal(err)
	}
	read, manage := b.connect(mcpReadPath), b.connect(mcpManagePath)
	for _, test := range []struct {
		path, token string
		status      int
	}{
		{mcpReadPath, read, 200}, {mcpManagePath, manage, 200},
		{mcpManagePath, read, 403}, {mcpReadPath, manage, 403},
		{mcpManagePath, manual.Plaintext, 401}, {mcpReadPath, "wrong", 401},
	} {
		if response := b.rpc(test.path, test.token, "tools/list", map[string]any{}); response.Code != test.status {
			t.Errorf("%s with %.8s: status %d, want %d", test.path, test.token, response.Code, test.status)
		}
	}
	// A session does not replace the token, and other sites cannot use one.
	if response := b.do(http.MethodPost, mcpReadPath, nil); response.Code != http.StatusUnauthorized {
		t.Errorf("session: status %d", response.Code)
	}
	header := map[string]string{"Authorization": "Bearer " + read, "Origin": "https://attacker.example"}
	if response := b.send(http.MethodPost, mcpReadPath, "{}", header); response.Code != http.StatusForbidden {
		t.Errorf("foreign origin: status %d", response.Code)
	}
	// Reading over MCP gives no access to the API.
	for _, name := range []string{"shop", "missing"} {
		if response := b.send(http.MethodPost, "/api/v1/applications/"+name+"/restart", "", map[string]string{"Authorization": "Bearer " + read}); response.Code != http.StatusForbidden {
			t.Errorf("restart %s with a read-only token: status %d", name, response.Code)
		}
	}
	if len(b.applications.calls) != 0 {
		t.Errorf("calls = %q", b.applications.calls)
	}
}

func TestMCPNeedsPublicDomainAndSetup(t *testing.T) {
	service := &fakeProxy{installed: true, domain: "panel.example.com"}
	b := newBrowser(t, service)
	b.host = "panel.example.com"
	metadata := decodeJSON[map[string]any](t, b.send(http.MethodGet, "/.well-known/oauth-protected-resource/mcp/read", "", nil))
	if metadata["resource"] != "https://panel.example.com/mcp/read" {
		t.Fatalf("metadata = %v", metadata)
	}
	b.host = "attacker.example"
	if response := b.send(http.MethodGet, "/.well-known/oauth-protected-resource/mcp/read", "", nil); response.Code != http.StatusNotFound {
		t.Fatalf("other host: status %d", response.Code)
	}
	b.host = "localhost:8080"
	b.signIn()
	token := b.connect(mcpReadPath)
	service.installed = false
	if response := b.rpc(mcpReadPath, token, "tools/list", map[string]any{}); response.Code != http.StatusServiceUnavailable {
		t.Fatalf("before setup: status %d", response.Code)
	}
}

func TestMCPReadOnlyConnection(t *testing.T) {
	b := newConnectedBrowser(t)
	token := b.connect(mcpReadPath)
	b.databases.progress = &job.Progress{Title: "Backing up shop", State: "failed", Err: errors.New("disk full")}
	arguments := map[string]map[string]any{
		"get_application": {"application": "shop"}, "get_application_logs": {"application": "shop", "lines": 1},
		"get_database": {"database": "shop"}, "get_database_engine_logs": {"engine": "postgres"},
	}
	wants := map[string][]string{
		"list_applications":        {`"name":"docs"`, `"state":"running"`},
		"get_application":          {`"variables":["MODE"]`, `"secrets":["TOKEN"]`, `"upload_directory":"/srv/redlaunch/applications/shop/app"`, `"domain":"shop.example.com"`},
		"get_application_logs":     {`"log":"password [secret]"`},
		"get_proxy_settings":       {`"defaults":{}`},
		"list_runtimes":            {`"update":"1.26.12"`, `"line":"1.27"`},
		"list_databases":           {`"engine":"postgres"`, `"last_backup_status":"failed"`, "only for x86-64"},
		"get_database":             {"shop_owner:PASSWORD@", "backup-1.sql"},
		"list_database_users":      {`"owns":["shop"]`, `"can_use":["blog"]`},
		"get_database_engine_logs": {"<script>"},
		"get_progress":             {`"error":"disk full"`, `"runtimes":{"state":"none"}`},
	}
	listed := decodeJSON[struct {
		Result struct {
			Tools []struct {
				Name        string
				InputSchema struct{ Required []string }
				Annotations struct{ ReadOnlyHint bool }
			}
		}
	}](t, b.rpc(mcpReadPath, token, "tools/list", map[string]any{}))
	if len(listed.Result.Tools) != len(wants) {
		t.Fatalf("tools = %+v", listed.Result.Tools)
	}
	for _, tool := range listed.Result.Tools {
		text, failed := b.tool(mcpReadPath, token, tool.Name, arguments[tool.Name])
		if failed || !tool.Annotations.ReadOnlyHint || tool.InputSchema.Required == nil || wants[tool.Name] == nil {
			t.Errorf("%s failed: %s", tool.Name, text)
		}
		for _, want := range wants[tool.Name] {
			if !strings.Contains(text, want) {
				t.Errorf("%s misses %s: %s", tool.Name, want, text)
			}
		}
		if strings.Contains(text, "<i>x</i>") {
			t.Errorf("%s returns the value of a variable", tool.Name)
		}
	}
	for _, tool := range mcpTools {
		if tool.changes {
			if text, failed := b.tool(mcpReadPath, token, tool.name, map[string]any{"application": "shop"}); !failed || !strings.Contains(text, "cannot use it") {
				t.Errorf("%s is available: %s", tool.name, text)
			}
		}
	}
	if len(b.applications.calls)+len(b.databases.calls)+len(b.runtimes.calls) != 0 {
		t.Fatal("a read-only connection changed something")
	}
}

func TestMCPChanges(t *testing.T) {
	service := &fakeProxy{installed: true}
	b := newBrowser(t, service)
	b.signIn()
	token := b.connect(mcpManagePath)
	for _, test := range []struct {
		tool      string
		arguments map[string]any
		want      string
	}{
		{"create_application", map[string]any{"name": "shop", "type": "service", "command": "./shop", "runtime": "go", "line": "1.26"}, "create shop service {Command:./shop Runtime:go Line:1.26 Fallback:false}"},
		{"update_application", map[string]any{"application": "shop", "command": "./new"}, "update shop {Command:./new Runtime:go Line:1.26 Fallback:false}"},
		{"update_application", map[string]any{"application": "shop", "runtime": ""}, `update shop {Command:./shop "<b>" Runtime: Line: Fallback:false}`},
		{"restart_application", map[string]any{"application": "shop"}, "restart shop"},
		{"stop_application", map[string]any{"application": "shop"}, "stop shop"},
		{"delete_application", map[string]any{"application": "docs", "delete_files": false}, "delete docs false"},
		{"set_environment_variable", map[string]any{"application": "shop", "name": "NEW", "value": "", "secret": false}, "set shop false  NEW "},
		{"set_environment_variable", map[string]any{"application": "shop", "name": "TOKEN", "value": "v", "secret": true}, "set shop true TOKEN TOKEN v"},
		{"delete_environment_variable", map[string]any{"application": "shop", "name": "MODE", "secret": false}, "unset shop false MODE"},
		{"add_domain", map[string]any{"application": "shop", "domain": "new.example.com"}, "save {ID:0 ApplicationID:1 Host:new.example.com Path:/ ServicePath:/ Port:20000}"},
		{"update_domain", map[string]any{"application": "shop", "id": 4, "path": "/v2"}, "save {ID:4 ApplicationID:1 Host:shop.example.com Path:/v2 ServicePath:/ Port:20000}"},
		{"delete_domain", map[string]any{"application": "shop", "id": 4}, "delete 1 4"},
		{"update_proxy_settings", map[string]any{"application": "shop", "settings": map[string]any{"body_limit": map[string]any{"bytes": 5}}}, "settings 1 &{Bytes:5}"},
		{"update_proxy_settings", map[string]any{"settings": map[string]any{}}, "settings 0 <nil>"},
		{"check_runtime_updates", nil, "check  "},
		{"install_runtime", map[string]any{"runtime": "go", "line": "1.27"}, "install go 1.27"},
		{"roll_back_runtime", map[string]any{"runtime": "go", "line": "1.26"}, "rollback go 1.26"},
		{"create_database", map[string]any{"engine": "postgres", "name": "wiki", "owner": "reader"}, "create postgres wiki reader"},
		{"delete_database", map[string]any{"database": "shop"}, "delete shop"},
		{"set_database_access", map[string]any{"username": "reader", "databases": []string{"shop"}}, "access reader [shop]"},
		{"delete_database_user", map[string]any{"username": "reader"}, "delete-user reader"},
		{"control_database_engine", map[string]any{"engine": "postgres", "action": "restart"}, "restart postgres"},
		{"start_backup", map[string]any{"database": "shop"}, "backup shop"},
		{"restore_backup", map[string]any{"database": "shop", "file": "backup-1.sql"}, "restore shop backup-1.sql"},
		{"set_backup_schedule", map[string]any{"database": "shop", "enabled": true, "frequency": "daily", "hour": 4, "minute": 5, "retention_days": 6}, "schedule shop {Enabled:true ScheduleType:daily Hour:4 Minute:5 Weekday: RetentionDays:6}"},
	} {
		b.applications.calls, b.databases.calls, b.runtimes.calls, service.calls = nil, nil, nil, nil
		text, failed := b.tool(mcpManagePath, token, test.tool, test.arguments)
		calls := slices.Concat(b.applications.calls, b.databases.calls, b.runtimes.calls, service.calls)
		if failed || len(calls) != 1 || calls[0] != test.want || strings.Contains(text, "GENERATED") {
			t.Errorf("%s: calls %q, answer %s", test.tool, calls, text)
		}
	}
}

func TestMCPStoresGeneratedPasswords(t *testing.T) {
	b := newConnectedBrowser(t)
	token := b.connect(mcpManagePath)
	for _, test := range []struct {
		tool      string
		arguments map[string]any
		database  string
		saved     string
	}{
		{"create_database", map[string]any{"engine": "postgres", "name": "wiki", "owner": "wiki", "application": "shop"},
			"create postgres wiki wiki", "set shop true  DATABASE_URL postgresql://wiki:GENERATED@127.0.0.1/wiki"},
		{"create_database_user", map[string]any{"username": "shop_owner", "database": "shop", "application": "shop", "variable": "OTHER_URL"},
			"create-user postgres shop_owner [shop]", "set shop true  OTHER_URL postgresql://shop_owner:GENERATED@127.0.0.1:5432/shop"},
		{"reset_database_password", map[string]any{"username": "shop_owner", "database": "shop", "application": "shop", "variable": "TOKEN"},
			"password shop_owner", "set shop true TOKEN TOKEN postgresql://shop_owner:GENERATED@127.0.0.1:5432/shop"},
	} {
		b.applications.calls, b.databases.calls, b.applications.err = nil, nil, nil
		text, failed := b.tool(mcpManagePath, token, test.tool, test.arguments)
		if failed || !slices.Equal(b.databases.calls, []string{test.database}) || !slices.Equal(b.applications.calls, []string{test.saved}) || strings.Contains(text, "GENERATED") {
			t.Errorf("%s: %q, %q, %s", test.tool, b.databases.calls, b.applications.calls, text)
		}
		b.applications.err = errors.New("hidden detail")
		if text, failed := b.tool(mcpManagePath, token, test.tool, test.arguments); !failed || !strings.Contains(text, "reset_database_password") || strings.Contains(text, "GENERATED") || strings.Contains(text, "hidden") {
			t.Errorf("%s that cannot save: %s", test.tool, text)
		}
	}
	// Nothing is created when the password would be lost.
	b.applications.err, b.databases.calls = nil, nil
	for _, arguments := range []map[string]any{
		{"owner": "new"},
		{"owner": "new", "application": "docs"},
		{"owner": "new", "application": "missing"},
		{"owner": "new", "application": "shop", "variable": "TOKEN"},
		{"owner": "new", "application": "shop", "variable": "MODE"},
		{"owner": "new", "application": "shop", "variable": "PORT"},
		{"owner": "new", "application": "shop", "variable": "A=B"},
		{"owner": "reader", "application": "shop"},
	} {
		arguments["engine"], arguments["name"] = "postgres", "wiki"
		if text, failed := b.tool(mcpManagePath, token, "create_database", arguments); !failed {
			t.Errorf("%v: %s", arguments, text)
		}
	}
	if _, failed := b.tool(mcpManagePath, token, "reset_database_password", map[string]any{"username": "reader", "database": "shop", "application": "shop"}); !failed {
		t.Error("a password was reset without a connection string")
	}
	if len(b.databases.calls) != 0 {
		t.Errorf("calls = %q", b.databases.calls)
	}
}

func TestMCPRejectsInvalidCalls(t *testing.T) {
	proxy := &fakeProxy{installed: true}
	b := newBrowser(t, proxy)
	b.signIn()
	token := b.connect(mcpManagePath)
	for name, arguments := range map[string]map[string]any{
		"restart_application":         {"application": nil},
		"stop_application":            {},
		"delete_application":          {"application": "shop"},
		"get_application":             {"application": "shop", "extra": 1},
		"get_application_logs":        {"application": "shop", "lines": 1001},
		"control_database_engine":     {"engine": "postgres", "action": "remove"},
		"delete_domain":               {"application": "shop", "id": 5},
		"delete_environment_variable": {"application": "shop", "name": "MISSING", "secret": true},
		"set_environment_variable":    {"application": "docs", "name": "A", "value": "b", "secret": true},
		"start_backup":                {"database": 5},
		"install_database_engine":     {"engine": "postgres"},
		"update_panel":                {},
	} {
		if text, failed := b.tool(mcpManagePath, token, name, arguments); !failed {
			t.Errorf("%s: %s", name, text)
		}
	}
	if calls := slices.Concat(b.applications.calls, b.databases.calls); len(calls) != 0 {
		t.Fatalf("calls = %q", calls)
	}
	for err, want := range map[error]string{apps.ErrStopped: "does not keep running", errors.New("hidden detail"): "panel log"} {
		b.applications.err = err
		if text, failed := b.tool(mcpManagePath, token, "restart_application", map[string]any{"application": "shop"}); !failed || !strings.Contains(text, want) || strings.Contains(text, "hidden") {
			t.Errorf("%v: %s", err, text)
		}
	}
	proxy.err = fmt.Errorf("%w: body limit is too high", application.ErrInvalidProxySettings)
	if text, failed := b.tool(mcpManagePath, token, "update_proxy_settings", map[string]any{"settings": map[string]any{}}); !failed || !strings.Contains(text, "body limit is too high") {
		t.Errorf("invalid proxy settings: %s", text)
	}
	if text, failed := b.tool(mcpManagePath, token, "get_application_logs", map[string]any{"application": "shop"}); !failed || strings.Contains(text, "hidden") {
		t.Errorf("failed read: %s", text)
	}
}

func TestMCPSettings(t *testing.T) {
	b := newConnectedBrowser(t)
	if body := b.do(http.MethodGet, "/settings", nil).Body.String(); !strings.Contains(body, "No MCP connections") || !strings.Contains(body, "http://127.0.0.1:8080/mcp/read") || !strings.Contains(body, "SSH tunnel") {
		t.Fatal("the settings do not explain MCP")
	}
	token := b.connect(mcpManagePath)
	body := b.do(http.MethodGet, "/settings", nil).Body.String()
	if !strings.Contains(body, "&lt;b&gt;Assistant") || strings.Contains(body, "rlr_") || !strings.Contains(body, "No API tokens") {
		t.Fatal("the connection is missing, or listed as an API token")
	}
	_, id, _ := strings.Cut(body, "action=revoke-connection&amp;id=")
	id, _, _ = strings.Cut(id, `"`)
	if body := b.do(http.MethodGet, "/settings?action=revoke-connection&id="+id, nil).Body.String(); !strings.Contains(body, `action="/settings/mcp/revoke"`) {
		t.Fatal("the confirmation is missing")
	}
	if response := b.do(http.MethodPost, "/settings/mcp/revoke", url.Values{"id": {id}}); response.Code != http.StatusForbidden {
		t.Fatalf("forged revocation: status %d", response.Code)
	}
	form := url.Values{"csrf_token": {b.token("/settings")}, "id": {id}}
	for range 2 {
		if response := b.do(http.MethodPost, "/settings/mcp/revoke", form); response.Code != http.StatusSeeOther {
			t.Fatalf("revocation: status %d", response.Code)
		}
	}
	if response := b.rpc(mcpManagePath, token, "tools/list", map[string]any{}); response.Code != http.StatusUnauthorized {
		t.Fatalf("revoked token: status %d", response.Code)
	}
}

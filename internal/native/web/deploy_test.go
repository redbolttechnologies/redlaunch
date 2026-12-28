package web

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"mime/multipart"
	"net/http"
	"net/http/httptest"
	"net/url"
	"strings"
	"testing"

	"redlaunch/internal/native/apps"
	"redlaunch/internal/native/store"
)

// upload submits a form with a file, or without one if the archive is empty.
func (b *browser) upload(path string, scripted bool, archive string, fields ...string) *httptest.ResponseRecorder {
	b.t.Helper()
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	for i := 0; i < len(fields); i += 2 {
		if err := form.WriteField(fields[i], fields[i+1]); err != nil {
			b.t.Fatal(err)
		}
	}
	name := "app.zip"
	if archive == "" {
		name = ""
	}
	file, err := form.CreateFormFile("archive", name)
	if err != nil {
		b.t.Fatal(err)
	}
	if _, err := file.Write([]byte(archive)); err != nil {
		b.t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		b.t.Fatal(err)
	}
	request := httptest.NewRequest(http.MethodPost, path, &body)
	request.Host = b.host
	request.Header.Set("Content-Type", form.FormDataContentType())
	if scripted {
		request.Header.Set("X-Requested-With", "XMLHttpRequest")
	}
	for _, cookie := range b.cookies {
		request.AddCookie(cookie)
	}
	response := httptest.NewRecorder()
	b.handler.ServeHTTP(response, request)
	return response
}

func TestDeployForm(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	token := b.token("/applications/new")
	for _, fields := range [][]string{nil, {"csrf_token", "wrong"}} {
		if response := b.upload("/applications/shop/deploy", true, "ZIP", fields...); response.Code != http.StatusForbidden || len(b.applications.calls) != 0 {
			t.Fatalf("a forged upload was accepted: status %d", response.Code)
		}
	}
	if response := b.upload("/applications/shop/deploy", false, "", "csrf_token", token); response.Code != http.StatusBadRequest || !strings.Contains(response.Body.String(), "Choose a zip file.") || len(b.applications.calls) != 0 {
		t.Fatalf("missing file: status %d", response.Code)
	}
	if response := b.upload("/applications/shop/deploy", false, "ZIP", "csrf_token", token, "x", strings.Repeat("x", maxUploadFieldSize)); response.Code != http.StatusBadRequest || len(b.applications.calls) != 0 {
		t.Fatalf("large field: status %d", response.Code)
	}
	for _, test := range []struct {
		err    error
		folder string
		next   string
		status int
		shown  string
	}{
		{nil, "", "/applications/shop?done=deployed&tab=overview", 200, "The files were deployed."},
		{nil, "<b>dist", "/applications/shop?done=deployed-folder&tab=overview", 200, "single folder"},
		{errors.Join(apps.ErrRestored, apps.ErrStopped), "", "/applications/shop?done=restored&tab=logs", 200, "is running again"},
		{errors.Join(apps.ErrRestoredStopped, apps.ErrStopped), "", "/applications/shop?done=restore-stopped&tab=logs", 200, "neither does the previous one"},
		{apps.ErrStopped, "", "/applications/shop?done=not-running&tab=logs", 200, "does not keep running"},
		{&apps.InputError{Message: "Not <allowed>."}, "", "", 400, "Not <allowed>."},
		{apps.ErrDeploying, "", "", 409, "already being deployed"},
		{errors.Join(apps.ErrUpload, errors.New("hidden detail")), "", "", 400, "Nothing was changed"},
		{errors.New("hidden detail"), "", "", 500, "Check the panel log"},
	} {
		b.applications.calls, b.applications.err, b.applications.deployment = nil, test.err, apps.Deployment{RemovedFolder: test.folder}
		response := b.upload("/applications/shop/deploy", true, "ZIP", "csrf_token", token)
		var answer map[string]string
		if err := json.Unmarshal(response.Body.Bytes(), &answer); err != nil || response.Code != test.status || answer["location"] != test.next || strings.Join(b.applications.calls, ",") != "deploy shop ZIP" {
			t.Errorf("%v: status %d, body %q, calls %q", test.err, response.Code, response.Body, b.applications.calls)
		}
		plain := b.upload("/applications/shop/deploy", false, "ZIP", "csrf_token", token)
		if test.next == "" {
			if !strings.Contains(answer["error"], test.shown) || strings.Contains(answer["error"], "hidden") {
				t.Errorf("%v: message %q", test.err, answer["error"])
			}
			if body := plain.Body.String(); plain.Code != test.status || strings.Contains(body, "hidden detail") || strings.Contains(body, "<allowed>") {
				t.Errorf("%v without JavaScript: status %d", test.err, plain.Code)
			}
			continue
		}
		if plain.Code != http.StatusSeeOther || plain.Header().Get("Location") != test.next {
			t.Errorf("%v without JavaScript: status %d, location %q", test.err, plain.Code, plain.Header().Get("Location"))
		}
		if body := b.do(http.MethodGet, test.next, nil).Body.String(); !strings.Contains(body, test.shown) {
			t.Errorf("%s lacks %q", test.next, test.shown)
		}
	}
}

func TestCreateWithRelease(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true})
	b.signIn()
	fields := []string{"csrf_token", b.token("/applications/new"), "name", "shop", "type", "service", "command", "kept input"}
	const input = "create shop service {Command:kept input Runtime: Line: Fallback:false}"
	for _, test := range []struct {
		archive string
		err     error
		created bool
		status  int
		next    string
		call    string
	}{
		{"", nil, false, 303, "/applications/shop?done=created&tab=overview", input},
		{"ZIP", nil, false, 303, "/applications/shop?done=deployed&tab=overview", input + " from ZIP"},
		{"ZIP", apps.ErrStopped, true, 303, "/applications/shop?done=not-running&tab=logs", input + " from ZIP"},
		{"ZIP", errors.New("hidden detail"), true, 303, "/applications/shop?done=not-deployed&tab=deploy", input + " from ZIP"},
		{"ZIP", &apps.InputError{Message: "Bad zip."}, false, 400, "", input + " from ZIP"},
	} {
		b.applications.calls, b.applications.err, b.applications.created = nil, test.err, test.created
		response := b.upload("/applications", false, test.archive, fields...)
		if response.Code != test.status || response.Header().Get("Location") != test.next || strings.Join(b.applications.calls, ",") != test.call {
			t.Errorf("%q, %v: status %d, location %q, calls %q", test.archive, test.err, response.Code, response.Header().Get("Location"), b.applications.calls)
		}
		if body := response.Body.String(); test.next == "" && (!strings.Contains(body, `value="kept input"`) || !strings.Contains(body, "Bad zip.")) {
			t.Error("the form lost its input or the error")
		}
	}
}

func TestDeployThroughAPI(t *testing.T) {
	b := newBrowser(t, &fakeProxy{installed: true, domain: "panel.example.com"})
	b.host = "panel.example.com"
	b.signIn()
	form := b.token("/applications/new")
	create := func(path, permission string) string {
		t.Helper()
		response := b.do(http.MethodPost, path, url.Values{"csrf_token": {form}, "label": {"ci"}, "expires": {"30"}, "permission": {permission}})
		token := newTokenPattern.FindString(response.Body.String())
		if token == "" {
			t.Fatalf("%s: status %d", path, response.Code)
		}
		return token
	}
	restart, deploy := create("/applications/shop/api-tokens", "restart"), create("/applications/shop/api-tokens", "deploy")
	serverRestart, serverDeploy := create("/settings/api-tokens", ""), create("/settings/api-tokens", "deploy")
	body := b.do(http.MethodGet, "/applications/shop?tab=deploy", nil).Body.String()
	for _, want := range []string{"<td>Restart</td>", "<td>Deploy and restart</td>", "https://panel.example.com/api/v1/applications/shop/deploy"} {
		if !strings.Contains(body, want) {
			t.Errorf("the page lacks %q", want)
		}
	}

	call := func(name, token string) *httptest.ResponseRecorder {
		b.applications.calls = nil
		request := httptest.NewRequest(http.MethodPost, "/api/v1/applications/"+name+"/deploy", strings.NewReader("ZIP"))
		request.Header.Set("Authorization", "Bearer "+token)
		response := httptest.NewRecorder()
		b.handler.ServeHTTP(response, request)
		return response
	}
	b.applications.deployment = apps.Deployment{RemovedFolder: "dist"}
	for _, test := range []struct {
		name, token string
		status      int
		body        string
	}{
		{"shop", deploy, 200, `{"removed_folder":"dist","status":"running"}`},
		{"docs", serverDeploy, 200, `{"removed_folder":"dist","status":"static"}`},
		{"shop", restart, 403, "cannot deploy"},
		{"shop", serverRestart, 403, "cannot deploy"},
		{"docs", deploy, 403, "no access"},
		{"missing", deploy, 403, "no access"},
		{"missing", serverDeploy, 404, "does not exist"},
		{"shop", "", 401, "valid API token"},
	} {
		response := call(test.name, test.token)
		calls := ""
		if test.status == 200 {
			calls = fmt.Sprintf("deploy %s ZIP", test.name)
		}
		if response.Code != test.status || !strings.Contains(response.Body.String(), test.body) || strings.Join(b.applications.calls, ",") != calls {
			t.Errorf("%s: status %d, body %q, calls %q", test.name, response.Code, response.Body, b.applications.calls)
		}
	}
	for err, status := range map[error]int{
		errors.Join(apps.ErrRestored, apps.ErrStopped): 409, apps.ErrStopped: 409, apps.ErrDeploying: 409,
		apps.ErrUpload: 400, &apps.InputError{Message: "Bad zip."}: 400, store.ErrApplicationNotFound: 404, errors.New("hidden detail"): 500,
	} {
		b.applications.err = err
		if response := call("shop", deploy); response.Code != status || !strings.Contains(response.Body.String(), `"error"`) || strings.Contains(response.Body.String(), "hidden detail") {
			t.Errorf("%v: status %d, body %q", err, response.Code, response.Body)
		}
	}
}

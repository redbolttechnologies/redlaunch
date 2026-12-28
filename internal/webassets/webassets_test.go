package webassets

import (
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
)

func TestRegisterServesSharedAssetsAlongsideApplicationAssets(t *testing.T) {
	mux := http.NewServeMux()
	mux.HandleFunc("/static/", func(w http.ResponseWriter, _ *http.Request) {
		w.WriteHeader(http.StatusTeapot)
	})
	if err := Register(mux); err != nil {
		t.Fatal(err)
	}
	for path, contentType := range map[string]string{
		"/static/app.css":             "text/css",
		"/static/htmx.min.js":         "javascript",
		"/static/upload.js":           "javascript",
		"/static/InterVariable.woff2": "font/woff2",
	} {
		response := httptest.NewRecorder()
		mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, path, nil))
		if response.Code != http.StatusOK || !strings.Contains(response.Header().Get("Content-Type"), contentType) {
			t.Errorf("%s: status %d, type %q", path, response.Code, response.Header().Get("Content-Type"))
		}
	}
	response := httptest.NewRecorder()
	mux.ServeHTTP(response, httptest.NewRequest(http.MethodGet, "/static/own.js", nil))
	if response.Code != http.StatusTeapot {
		t.Fatalf("application asset status = %d, want its own handler", response.Code)
	}
}

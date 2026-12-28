package service

import (
	"os"
	"path/filepath"
	"testing"

	"redlaunch/internal/application"
)

// TestRenderCaddyfileGolden pins the complete generated Caddyfile, including
// the Docker upstream names, so changes to the shared renderer cannot alter
// existing installations unnoticed.
func TestRenderCaddyfileGolden(t *testing.T) {
	cache := "private, no-store"
	policies := map[int64]application.ProxySettings{
		0: {
			Compression:     &application.ProxyCompression{Gzip: true, Zstandard: true, Brotli: true, MinimumLength: 512},
			CacheControl:    &cache,
			SecurityHeaders: &application.ProxySecurityHeaders{ContentTypeOptions: "nosniff", ContentSecurityPolicy: `default-src 'self'; report-uri "/report"`},
			BodyLimit:       &application.ProxyBodyLimit{Bytes: 4096},
			Timeouts:        &application.ProxyTimeouts{Dial: "3s", ResponseHeader: "30s", Read: "1m", Write: "1m"},
		},
		2: {Compression: &application.ProxyCompression{}, BodyLimit: &application.ProxyBodyLimit{}, CacheControl: new(string)},
	}
	routings := []application.Routing{
		{ID: 1, ApplicationID: 1, DomainName: "example.com", Path: "/", ServiceName: "web", ServicePort: 80, ServicePath: "/"},
		{ID: 2, ApplicationID: 2, DomainName: "example.com", Path: "/api", ServiceName: "api", ServicePort: 3000, ServicePath: "/"},
		{ID: 3, ApplicationID: 2, DomainName: "example.com", Path: "/app", ServiceName: "frontend", ServicePort: 8080, ServicePath: "/v1.0$"},
		{ID: 4, ApplicationID: 3, DomainName: "example.com", Subdomain: "admin", Path: "/files/*", ServiceName: "files", ServicePath: "/data"},
		{ID: 5, ApplicationID: 3, DomainName: "zeta.example", Path: "/", ServiceName: "web", ServicePort: 80, ServicePath: "/base"},
		{ID: 6, ApplicationID: 3, Path: "/", ServiceName: "no-host", ServicePort: 80, ServicePath: "/"},
	}
	domains := []application.RedlaunchDomain{{Name: " Admin.Example.com "}, {Name: "panel.example.com"}, {Name: " "}}

	got := renderCaddyfileWithSettings(routings, domains, 9090, policies)
	want, err := os.ReadFile(filepath.Join("testdata", "Caddyfile.golden"))
	if err != nil {
		t.Fatal(err)
	}
	if got != string(want) {
		t.Fatalf("generated Caddyfile changed:\n%s", got)
	}
}

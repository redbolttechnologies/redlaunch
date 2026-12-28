package caddy

import (
	"strings"
	"testing"

	"redlaunch/internal/application"
)

func TestRenderUsesSuppliedUpstreams(t *testing.T) {
	got := Render(Config{
		Routings:           []application.Routing{{ID: 1, DomainName: "example.com", Path: "/", ServicePath: "/"}},
		Upstream:           func(application.Routing) string { return "127.0.0.1:4001" },
		ManagementDomains:  []application.RedlaunchDomain{{Name: "panel.example.com"}},
		ManagementUpstream: "127.0.0.1:8080",
	})
	for _, want := range []string{"reverse_proxy 127.0.0.1:4001\n", "reverse_proxy 127.0.0.1:8080\n"} {
		if !strings.Contains(got, want) {
			t.Fatalf("missing %q:\n%s", want, got)
		}
	}
	if strings.Contains(got, "docker") || strings.Contains(got, "redbolt-") {
		t.Fatalf("renderer added a Docker upstream:\n%s", got)
	}
}

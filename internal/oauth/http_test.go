package oauth

import (
	"strings"
	"testing"

	"redlaunch/internal/httpsecurity"
)

func TestOAuthConsentPolicyAllowsOnlyCallbackOrigin(t *testing.T) {
	for _, tc := range []struct{ uri, source string }{
		{"http://127.0.0.1:19876/callback?state=not-in-policy", "http://127.0.0.1:19876"},
		{"http://localhost:54321/callback", "http://localhost:54321"},
		{"http://[::1]:54321/callback", "http://[::1]:54321"},
		{"https://assistant.example.com/oauth/callback?next=%3B", "https://assistant.example.com"},
	} {
		t.Run(tc.uri, func(t *testing.T) {
			policy, err := consentPolicy(tc.uri)
			if err != nil {
				t.Fatal(err)
			}
			want := strings.Replace(httpsecurity.DefaultContentSecurityPolicy, "form-action 'self';", "form-action 'self' "+tc.source+";", 1)
			if policy != want {
				t.Fatalf("policy = %q, want %q", policy, want)
			}
		})
	}
	for _, uri := range []string{
		"http://remote.example.com/callback",
		"javascript:alert(1)",
		"https://user@example.com/callback",
		"https://example.com/callback#fragment",
		"https://*.example.com/callback",
		"https://example.com;script-src/callback",
		"https://example.com\n/callback",
	} {
		if policy, err := consentPolicy(uri); err == nil || policy != "" {
			t.Fatalf("unsafe callback %q produced policy %q", uri, policy)
		}
	}
}

package httpsecurity

import (
	"net/http"
	"net/http/httptest"
	"testing"
)

func TestSameOrigin(t *testing.T) {
	for _, tc := range []struct {
		name, host, origin, scheme string
		want                       bool
	}{
		{"same", "localhost:8080", "http://localhost:8080", "http", true},
		{"TLS proxy", "panel.example.com", "https://panel.example.com", "http", true},
		{"downgrade", "panel.example.com", "http://panel.example.com", "https", false},
		{"other host", "panel.example.com", "https://evil.example", "http", false},
		{"other port", "localhost:8080", "http://localhost:9090", "http", false},
		{"credentials", "panel.example.com", "https://user@panel.example.com", "http", false},
		{"null", "panel.example.com", "null", "http", false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			r := httptest.NewRequest(http.MethodPost, "/", nil)
			r.Host = tc.host
			if got := SameOrigin(r, tc.origin, tc.scheme); got != tc.want {
				t.Fatalf("SameOrigin = %t, want %t", got, tc.want)
			}
		})
	}
}

func TestCSRFToken(t *testing.T) {
	token, err := NewCSRFToken()
	if err != nil {
		t.Fatal(err)
	}
	other, err := NewCSRFToken()
	if err != nil {
		t.Fatal(err)
	}
	if !ValidCSRFToken(token, token) || ValidCSRFToken(token, other) || ValidCSRFToken("", "") {
		t.Fatal("CSRF token comparison is wrong")
	}
}

package main

import (
	"bytes"
	"net/http"
	"net/http/httptest"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"
)

func TestDispatch(t *testing.T) {
	t.Setenv("REDLAUNCH_NATIVE_STATE_DIR", t.TempDir())
	var output bytes.Buffer
	if err := dispatch(t.Context(), []string{"version"}, nil, &output); err != nil || !strings.HasPrefix(output.String(), "redlaunch-native ") {
		t.Fatalf("version = %q, %v", output.String(), err)
	}
	if err := dispatch(t.Context(), []string{"typo"}, nil, &output); err == nil {
		t.Fatal("an unknown command was accepted")
	}
	output.Reset()
	if err := dispatch(t.Context(), []string{"has-users"}, nil, &output); err != nil || output.String() != "no\n" {
		t.Fatalf("has-users = %q, %v", output.String(), err)
	}
	args := []string{"--email", "admin@example.com", "--password-stdin"}
	if err := dispatch(t.Context(), append([]string{"user-create"}, args...), strings.NewReader("first password\n"), &output); err != nil {
		t.Fatal(err)
	}
	if err := dispatch(t.Context(), append([]string{"user-create"}, args...), strings.NewReader("first password\n"), &output); err == nil {
		t.Fatal("a duplicate user was accepted")
	}
	if err := dispatch(t.Context(), append([]string{"user-reset-password"}, args...), strings.NewReader("second password\n"), &output); err != nil {
		t.Fatal(err)
	}
	if err := dispatch(t.Context(), append([]string{"user-reset-password"}, args...), strings.NewReader("short\n"), &output); err == nil {
		t.Fatal("a short password was accepted")
	}
	output.Reset()
	if err := dispatch(t.Context(), []string{"has-users"}, nil, &output); err != nil || output.String() != "yes\n" {
		t.Fatalf("has-users = %q, %v", output.String(), err)
	}
}

func TestRequireLoopback(t *testing.T) {
	for address, valid := range map[string]bool{"127.0.0.1:8080": true, "[::1]:8080": true, "0.0.0.0:8080": false, ":8080": false, "192.0.2.1:8080": false, "localhost": false} {
		if err := requireLoopback(address); (err == nil) != valid {
			t.Errorf("requireLoopback(%q) = %v", address, err)
		}
	}
}

func TestSessionSecretIsStableAndPrivate(t *testing.T) {
	path := filepath.Join(t.TempDir(), "session.key")
	first, err := sessionSecret(path)
	if err != nil || len(first) != 64 {
		t.Fatalf("secret length = %d, %v", len(first), err)
	}
	if second, err := sessionSecret(path); err != nil || second != first {
		t.Fatalf("secret changed: %v", err)
	}
	if info, err := os.Stat(path); err != nil || info.Mode().Perm() != 0o600 {
		t.Fatalf("mode = %v, %v", info.Mode(), err)
	}
	if err := os.WriteFile(path, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	if _, err := sessionSecret(path); err == nil {
		t.Fatal("an empty key was accepted")
	}
}

func TestWaitHealthyRejectsACrashingPanel(t *testing.T) {
	requests := 0
	crashing := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
		if requests++; requests%4 == 0 {
			w.WriteHeader(http.StatusBadGateway)
		}
	}))
	defer crashing.Close()
	if err := waitHealthy(t.Context(), crashing.URL, time.Millisecond, 200*time.Millisecond); err == nil {
		t.Fatal("an unreliable panel was accepted")
	}
	stable := httptest.NewServer(http.HandlerFunc(func(http.ResponseWriter, *http.Request) {}))
	defer stable.Close()
	if err := waitHealthy(t.Context(), stable.URL, time.Millisecond, 10*time.Second); err != nil {
		t.Fatal(err)
	}
}

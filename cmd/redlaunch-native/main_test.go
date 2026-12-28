package main

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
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

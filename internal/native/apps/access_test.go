package apps

import (
	"context"
	"errors"
	"os"
	"path/filepath"
	"strings"
	"testing"

	"redlaunch/internal/application"
)

const testPublicKey = "ssh-ed25519 AAAAC3NzaC1lZDI1NTE5AAAAIAABAgMEBQYHCAkKCwwNDg8QERITFBUWFxgZGhscHR4f"

type fakeKeys struct{}

func (fakeKeys) Generate(context.Context, string) (string, string, error) {
	return "private", testPublicKey + " comment", nil
}

func TestSSHKeys(t *testing.T) {
	f := newFixture(t)
	f.config.Keys = fakeKeys{}
	f.create("shop", TypeService, Input{Command: "./x"})
	f.create("docs", TypeStatic, Input{})
	const keys = shopFolder + "/.ssh/authorized_keys"
	f.write(keys, "from=\"192.0.2.1\" "+testPublicKey+" mine\n")
	first, err := f.CreateSSHKey(t.Context(), "shop", " CI ")
	if err != nil || first.PrivateKey != "private" || first.Name != "CI" || !strings.HasPrefix(first.Fingerprint, "SHA256:") {
		t.Fatalf("key = %+v, %v", first, err)
	}
	second, err := f.CreateSSHKey(t.Context(), "shop", "laptop")
	if err != nil {
		t.Fatal(err)
	}
	manual := "from=\"192.0.2.1\" " + testPublicKey + " mine\n"
	if want := manual + testPublicKey + " redlaunch-ssh-key:1\n" + testPublicKey + " redlaunch-ssh-key:2\n"; f.read(keys) != want {
		t.Fatalf("authorized keys = %q", f.read(keys))
	}
	// SSH ignores keys that others can write, and the application must not be
	// able to add one.
	for name, mode := range map[string]os.FileMode{"/.ssh": 0o750, "/.ssh/authorized_keys": 0o640, "/.bashrc": 0o640, "/.profile": 0o640} {
		info, err := os.Stat(filepath.Join(f.root, shopFolder+name))
		if err != nil || info.Mode().Perm() != mode || f.owners[shopFolder+name] != "0:991" {
			t.Errorf("%s: %v, owner %s, %v", name, info, f.owners[shopFolder+name], err)
		}
	}
	if err := f.RevokeSSHKey(t.Context(), "docs", second.ID); !errors.Is(err, application.ErrSSHKeyNotFound) {
		t.Errorf("revoked another application's key: %v", err)
	}
	if err := f.RevokeSSHKey(t.Context(), "shop", first.ID); err != nil {
		t.Fatal(err)
	}
	if want := manual + testPublicKey + " redlaunch-ssh-key:2\n"; f.read(keys) != want {
		t.Fatalf("authorized keys = %q", f.read(keys))
	}
	for _, label := range []string{"", "a\nb", strings.Repeat("a", 101)} {
		var input *InputError
		if _, err := f.CreateSSHKey(t.Context(), "shop", label); !errors.As(err, &input) {
			t.Errorf("label %q: %v", label, err)
		}
	}
	// Kept files must not keep the access.
	if err := f.Delete(t.Context(), "shop", false); err != nil {
		t.Fatal(err)
	}
	if f.exists(shopFolder+"/.ssh") || f.exists(shopFolder+"/.bashrc") || !f.exists(shopFolder+"/app") {
		t.Error("the SSH access was kept, or the files were not")
	}
}

func TestShellUsesTheSelectedRuntime(t *testing.T) {
	f := newFixture(t)
	f.create("shop", TypeService, Input{Command: "./x"})
	if strings.Contains(f.read(shopFolder+"/.bashrc"), "runtimes") {
		t.Fatal("a runtime is on the PATH without being selected")
	}
	if err := f.Update(t.Context(), "shop", Input{Command: "./x", Runtime: "bun", Line: "1.5"}); err != nil {
		t.Fatal(err)
	}
	shell := f.read(shopFolder + "/.bashrc")
	if !strings.Contains(shell, "export PATH='/opt/redlaunch-native/runtimes/bun/1.5/current:/usr/local/bin:") || !strings.Contains(shell, "export XDG_CACHE_HOME='/"+shopFolder+"/data/.cache'") {
		t.Fatalf("shell = %s", shell)
	}
	for line := range strings.Lines(shell) {
		// Output would break rsync.
		if !strings.HasPrefix(line, "#") && !strings.HasPrefix(line, "export ") {
			t.Errorf("unexpected line %q", line)
		}
	}
}

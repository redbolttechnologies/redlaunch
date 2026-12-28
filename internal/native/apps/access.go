package apps

import (
	"context"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strconv"
	"strings"

	"redlaunch/internal/application"
	"redlaunch/internal/native/runtimes"
	"redlaunch/internal/native/store"
	"redlaunch/internal/sshkeys"
)

const (
	keysDirectory = ".ssh"
	keysFile      = keysDirectory + "/authorized_keys"
	shellFile     = ".bashrc"
	profileFile   = ".profile"
	keyComment    = "redlaunch-ssh-key:"
)

// accessFiles are the files that give SSH access to an application.
var accessFiles = []string{keysDirectory, shellFile, profileFile}

// NewSSHKey is a key that was just created. The private key is not stored.
type NewSSHKey struct {
	store.SSHKey
	PrivateKey string
}

// SSHKeys returns the keys that can sign in as an application's user.
func (s *Service) SSHKeys(ctx context.Context, name string) ([]store.SSHKey, error) {
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return nil, err
	}
	return s.config.Store.SSHKeys(ctx, a.ID)
}

// HostKeys returns the server's public keys, for a known_hosts file.
func (s *Service) HostKeys() ([]application.SSHHostKey, error) {
	return sshkeys.HostKeys(s.path("/etc/ssh"))
}

// CreateSSHKey creates a key that can sign in as an application's user.
func (s *Service) CreateSSHKey(ctx context.Context, name, label string) (NewSSHKey, error) {
	label, err := application.ValidateSSHKeyDisplayName(label)
	if err != nil {
		return NewSSHKey{}, &InputError{Message: "Enter a key name of up to 100 characters."}
	}
	ctx, done := s.change(ctx)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return NewSSHKey{}, err
	}
	private, public, err := s.config.Keys.Generate(ctx, "redlaunch-"+a.Name)
	if err != nil {
		return NewSSHKey{}, err
	}
	fingerprint, err := sshkeys.Fingerprint(public)
	if err != nil {
		return NewSSHKey{}, err
	}
	key, err := s.config.Store.CreateSSHKey(ctx, store.SSHKey{ApplicationID: a.ID, Name: label, PublicKey: public, Fingerprint: fingerprint})
	if err != nil {
		return NewSSHKey{}, err
	}
	if err := s.writeAccess(ctx, a); err != nil {
		return NewSSHKey{}, errors.Join(err, s.config.Store.DeleteSSHKey(ctx, a.ID, key.ID), s.writeAccess(ctx, a))
	}
	return NewSSHKey{SSHKey: key, PrivateKey: private}, nil
}

// RevokeSSHKey removes a key of an application. Sessions that are already open
// are not closed.
func (s *Service) RevokeSSHKey(ctx context.Context, name string, id int64) error {
	ctx, done := s.change(ctx)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return err
	}
	if err := s.config.Store.DeleteSSHKey(ctx, a.ID, id); err != nil {
		return err
	}
	// If this fails, the next change or start of the panel removes the line.
	return s.writeAccess(ctx, a)
}

// writeAccess writes the files for SSH sessions of an application's user. The
// user can read but not change them, so an application cannot let itself in.
func (s *Service) writeAccess(ctx context.Context, a store.Application) error {
	user, found, err := s.findUser(UserName(a.Name))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("the user %s does not exist", UserName(a.Name))
	}
	keys, err := s.config.Store.SSHKeys(ctx, a.ID)
	if err != nil {
		return err
	}
	folder := s.path(filepath.Join(directory(a.Name), keysDirectory))
	if err := os.Mkdir(folder, 0o700); err != nil && !errors.Is(err, fs.ErrExist) {
		return err
	}
	if err := errors.Join(os.Chmod(folder, 0o750), s.config.Chown(folder, 0, user.gid)); err != nil {
		return err
	}
	current, err := os.ReadFile(s.path(filepath.Join(directory(a.Name), keysFile)))
	if err != nil && !errors.Is(err, fs.ErrNotExist) {
		return fmt.Errorf("read the SSH keys: %w", err)
	}
	authorized, err := authorizedKeys(string(current), keys)
	if err != nil {
		return err
	}
	for name, contents := range map[string]string{
		keysFile:    authorized,
		shellFile:   shellEnvironment(a),
		profileFile: "# Written by Redlaunch Native. Changes are overwritten.\n. \"$HOME/" + shellFile + "\"\n",
	} {
		if err := s.writePrivate(a.Name, name, contents, user.gid); err != nil {
			return err
		}
	}
	return nil
}

var managedKey = regexp.MustCompile(`\s` + keyComment + `[0-9]+\s*$`)

// authorizedKeys replaces the panel's lines and keeps those added by hand.
func authorizedKeys(current string, keys []store.SSHKey) (string, error) {
	var b strings.Builder
	for line := range strings.Lines(current) {
		if line = strings.TrimRight(line, "\r\n"); line != "" && !managedKey.MatchString(line) {
			b.WriteString(line + "\n")
		}
	}
	for _, key := range keys {
		fields := strings.Fields(key.PublicKey)
		if len(fields) < 2 || fields[0] != "ssh-ed25519" {
			return "", fmt.Errorf("SSH key %d is not valid", key.ID)
		}
		b.WriteString(fields[0] + " " + fields[1] + " " + keyComment + strconv.FormatInt(key.ID, 10) + "\n")
	}
	return b.String(), nil
}

// shellEnvironment selects the application's runtime in SSH sessions. Bash also
// reads it for single commands and rsync, so it must not print anything. HOME
// stays the application's directory, which is not writable, so tools get a
// place of their own in data.
func shellEnvironment(a store.Application) string {
	data := filepath.Join(directory(a.Name), "data")
	variables := append(runtimes.Environment(a.Runtime, a.Line),
		"XDG_CACHE_HOME="+data+"/.cache", "XDG_CONFIG_HOME="+data+"/.config", "XDG_DATA_HOME="+data+"/.local/share",
		"BUN_INSTALL="+data+"/.bun", "DOTNET_CLI_HOME="+data, "NUGET_PACKAGES="+data+"/.nuget/packages",
		"GOPATH="+data+"/go", "GRADLE_USER_HOME="+data+"/.gradle")
	var b strings.Builder
	b.WriteString("# Written by Redlaunch Native. Changes are overwritten.\n")
	for _, variable := range variables {
		// Every value is a fixed or validated path without quotes.
		name, value, _ := strings.Cut(variable, "=")
		b.WriteString("export " + name + "='" + value + "'\n")
	}
	return b.String()
}

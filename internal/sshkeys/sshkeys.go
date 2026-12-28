// Package sshkeys creates SSH keys and reads the server's public host keys.
package sshkeys

import (
	"context"
	"crypto/sha256"
	"encoding/base64"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"sort"
	"strings"

	"redlaunch/internal/application"
)

// Generator creates an OpenSSH Ed25519 key pair. Keeping this behind an
// interface makes the service deterministic to test without persisting keys.
type Generator interface {
	Generate(context.Context, string) (privateKey, publicKey string, err error)
}

// CommandGenerator uses the system OpenSSH key generator with explicit
// arguments. It never puts key contents on a command line.
type CommandGenerator struct {
	Binary string
}

func (g CommandGenerator) Generate(ctx context.Context, comment string) (string, string, error) {
	binary := g.Binary
	if binary == "" {
		binary = "ssh-keygen"
	}
	directory, err := os.MkdirTemp("", "redlaunch-ssh-key-")
	if err != nil {
		return "", "", fmt.Errorf("create temporary SSH key directory: %w", err)
	}
	defer os.RemoveAll(directory)
	if err := os.Chmod(directory, 0o700); err != nil {
		return "", "", fmt.Errorf("protect temporary SSH key directory: %w", err)
	}
	keyPath := filepath.Join(directory, "id_ed25519")
	command := exec.CommandContext(ctx, binary, "-q", "-t", "ed25519", "-N", "", "-C", comment, "-f", keyPath)
	if output, err := command.CombinedOutput(); err != nil {
		return "", "", fmt.Errorf("generate SSH key: %w: %s", err, strings.TrimSpace(string(output)))
	}
	privateBytes, err := os.ReadFile(keyPath)
	if err != nil {
		return "", "", fmt.Errorf("read generated SSH private key: %w", err)
	}
	publicBytes, err := os.ReadFile(keyPath + ".pub")
	if err != nil {
		return "", "", fmt.Errorf("read generated SSH public key: %w", err)
	}
	return string(privateBytes), strings.TrimSpace(string(publicBytes)), nil
}

// Fingerprint returns the SHA-256 fingerprint OpenSSH shows for a public key.
func Fingerprint(publicKey string) (string, error) {
	fields := strings.Fields(publicKey)
	if len(fields) < 2 || !supportedAlgorithm(fields[0]) {
		return "", errors.New("public key is not a supported SSH public key")
	}
	decoded, err := base64.StdEncoding.DecodeString(fields[1])
	if err != nil {
		return "", fmt.Errorf("decode public key: %w", err)
	}
	if len(decoded) == 0 || len(decoded) > 4096 {
		return "", errors.New("public key has an invalid length")
	}
	sum := sha256.Sum256(decoded)
	return "SHA256:" + base64.RawStdEncoding.EncodeToString(sum[:]), nil
}

// supportedAlgorithm reports whether an OpenSSH public key
// algorithm may appear in a host key. Fingerprints accept the wider host set
// so existing RSA/ECDSA host keys can be displayed for SSH_KNOWN_HOSTS pinning.
func supportedAlgorithm(algorithm string) bool {
	switch algorithm {
	case "ssh-ed25519",
		"ecdsa-sha2-nistp256",
		"ecdsa-sha2-nistp384",
		"ecdsa-sha2-nistp521",
		"ssh-rsa":
		return true
	default:
		return false
	}
}

const maxHostKeySize = 8192

// preference orders host keys for CI display: Ed25519 first,
// then ECDSA variants, then RSA. Unknown algorithms are never returned.
func preference(algorithm string) int {
	switch algorithm {
	case "ssh-ed25519":
		return 0
	case "ecdsa-sha2-nistp256":
		return 1
	case "ecdsa-sha2-nistp384":
		return 2
	case "ecdsa-sha2-nistp521":
		return 3
	case "ssh-rsa":
		return 4
	default:
		return 99
	}
}

// HostKeys reads the *.pub files of /etc/ssh, or copies of them, from dir.
// An empty dir returns no keys. The directory must not be a symlink and each
// entry must be a regular non-symlink file; anything else is skipped. Files
// containing private-key material or unsupported algorithms are skipped so one
// bad file cannot hide the remaining host keys.
func HostKeys(dir string) ([]application.SSHHostKey, error) {
	trimmed := strings.TrimSpace(dir)
	if trimmed == "" {
		return nil, nil
	}
	if !filepath.IsAbs(trimmed) {
		return nil, errors.New("SSH host keys directory must be absolute")
	}
	cleaned := filepath.Clean(trimmed)
	info, err := os.Lstat(cleaned)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, fmt.Errorf("inspect SSH host keys directory: %w", err)
	}
	if info.Mode()&os.ModeSymlink != 0 {
		return nil, errors.New("SSH host keys directory must not be a symlink")
	}
	if !info.IsDir() {
		return nil, errors.New("SSH host keys path is not a directory")
	}
	entries, err := os.ReadDir(cleaned)
	if err != nil {
		return nil, fmt.Errorf("list SSH host keys: %w", err)
	}
	var keys []application.SSHHostKey
	for _, entry := range entries {
		if entry.IsDir() || !strings.HasSuffix(entry.Name(), ".pub") {
			continue
		}
		path := filepath.Join(cleaned, entry.Name())
		// Containment: entry names come from ReadDir and Join keeps them
		// inside cleaned; still verify after Clean.
		if relative, err := filepath.Rel(cleaned, filepath.Clean(path)); err != nil || relative == "." || relative == ".." || strings.HasPrefix(relative, ".."+string(filepath.Separator)) || strings.Contains(relative, string(filepath.Separator)) {
			continue
		}
		key, ok := readHostKey(path)
		if !ok {
			continue
		}
		keys = append(keys, key)
	}
	sort.Slice(keys, func(left, right int) bool {
		if preferenceLeft, preferenceRight := preference(keys[left].Algorithm), preference(keys[right].Algorithm); preferenceLeft != preferenceRight {
			return preferenceLeft < preferenceRight
		}
		if keys[left].Algorithm != keys[right].Algorithm {
			return keys[left].Algorithm < keys[right].Algorithm
		}
		return keys[left].Fingerprint < keys[right].Fingerprint
	})
	// Deduplicate identical public keys (for example copied twice).
	deduplicated := keys[:0]
	seen := make(map[string]struct{}, len(keys))
	for _, key := range keys {
		if _, ok := seen[key.PublicKey]; ok {
			continue
		}
		seen[key.PublicKey] = struct{}{}
		deduplicated = append(deduplicated, key)
	}
	return deduplicated, nil
}

// readHostKey parses one host .pub copy. It reports false for any file
// that must be ignored: symlinks, non-regular files, oversized files, private
// key material, or unsupported algorithms.
func readHostKey(path string) (application.SSHHostKey, bool) {
	info, err := os.Lstat(path)
	if err != nil || info.Mode()&os.ModeSymlink != 0 || !info.Mode().IsRegular() {
		return application.SSHHostKey{}, false
	}
	if info.Size() <= 0 || info.Size() > maxHostKeySize {
		return application.SSHHostKey{}, false
	}
	contents, err := os.ReadFile(path)
	if err != nil {
		return application.SSHHostKey{}, false
	}
	text := strings.TrimSpace(string(contents))
	if text == "" || strings.Contains(text, "PRIVATE KEY") || strings.Contains(text, "PRIVATE") && strings.Contains(text, "BEGIN") {
		return application.SSHHostKey{}, false
	}
	// Host .pub files are a single line; reject multi-line files outright
	// rather than guessing which line to trust.
	if strings.ContainsAny(text, "\r\n") {
		return application.SSHHostKey{}, false
	}
	fields := strings.Fields(text)
	if len(fields) < 2 || !supportedAlgorithm(fields[0]) {
		return application.SSHHostKey{}, false
	}
	canonical := fields[0] + " " + fields[1]
	fingerprint, err := Fingerprint(canonical)
	if err != nil {
		return application.SSHHostKey{}, false
	}
	return application.SSHHostKey{Algorithm: fields[0], PublicKey: canonical, Fingerprint: fingerprint}, true
}

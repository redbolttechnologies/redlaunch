package apps

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"strings"
	"unicode"
	"unicode/utf8"

	"redlaunch/internal/application"
	"redlaunch/internal/native/envfile"
	"redlaunch/internal/native/system"
)

const (
	variablesFile = "vars.env"
	secretsFile   = "secrets.env"

	maxEnvironmentSize = 256 << 10
)

// Environment contains the variables of an application. Secret values never
// leave this package.
type Environment struct {
	Variables []envfile.Variable
	Secrets   []string
}

// Environment reads the environment files of an application.
func (s *Service) Environment(ctx context.Context, name string) (Environment, error) {
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return Environment{}, err
	}
	variables, err := s.readEnvironment(a.Name, variablesFile)
	if err != nil {
		return Environment{}, err
	}
	secrets, err := s.readEnvironment(a.Name, secretsFile)
	if err != nil {
		return Environment{}, err
	}
	result := Environment{Variables: envfile.Parse(variables)}
	for _, secret := range envfile.Parse(secrets) {
		result.Secrets = append(result.Secrets, secret.Name)
	}
	return result, nil
}

// SetVariable changes a variable, or adds it when original is empty. A running
// service sees the change after a restart.
func (s *Service) SetVariable(ctx context.Context, name string, secret bool, original, key, value string) error {
	key, err := application.ValidateEnvironmentVariableName(key)
	if err != nil {
		return &InputError{Message: "Use a name of letters, digits, and underscores that does not start with a digit."}
	}
	if key == "PORT" {
		return &InputError{Message: "PORT is set by the panel and cannot be changed."}
	}
	// Browsers submit line breaks as CRLF.
	value = strings.ReplaceAll(value, "\r\n", "\n")
	if !utf8.ValidString(value) || strings.ContainsFunc(value, func(r rune) bool { return unicode.IsControl(r) && r != '\n' && r != '\t' }) {
		return &InputError{Message: "The value contains characters that are not allowed."}
	}
	return s.changeEnvironment(ctx, name, secret, func(contents, other string) (string, error) {
		for _, variable := range envfile.Parse(other) {
			if variable.Name == key {
				return "", &InputError{Message: key + " already exists in the other environment file."}
			}
		}
		contents, err := envfile.Set(contents, original, key, value)
		if errors.Is(err, envfile.ErrExists) {
			return "", &InputError{Message: key + " already exists."}
		}
		if len(contents) > maxEnvironmentSize {
			return "", &InputError{Message: "The environment file would become too large."}
		}
		return contents, err
	})
}

// DeleteVariable removes a variable.
func (s *Service) DeleteVariable(ctx context.Context, name string, secret bool, key string) error {
	return s.changeEnvironment(ctx, name, secret, func(contents, _ string) (string, error) {
		return envfile.Delete(contents, key), nil
	})
}

func (s *Service) changeEnvironment(ctx context.Context, name string, secret bool, edit func(contents, other string) (string, error)) error {
	ctx, done := s.change(ctx)
	defer done()
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return err
	}
	file, otherFile := variablesFile, secretsFile
	if secret {
		file, otherFile = secretsFile, variablesFile
	}
	contents, err := s.readEnvironment(a.Name, file)
	if err != nil {
		return err
	}
	other, err := s.readEnvironment(a.Name, otherFile)
	if err != nil {
		return err
	}
	changed, err := edit(contents, other)
	if err != nil || changed == contents {
		return err
	}
	user, found, err := s.findUser(UserName(a.Name))
	if err != nil {
		return err
	}
	if !found {
		return fmt.Errorf("the user %s does not exist", UserName(a.Name))
	}
	if err := s.writeEnvironment(a.Name, file, changed, user.gid); err != nil {
		return err
	}
	return s.config.Store.TouchApplication(ctx, a.ID)
}

func (s *Service) readEnvironment(name, file string) (string, error) {
	contents, err := os.ReadFile(s.path(filepath.Join(directory(name), file)))
	if err != nil {
		return "", fmt.Errorf("read %s: %w", file, err)
	}
	return string(contents), nil
}

// writeEnvironment replaces a file that only root and the application's group
// can read.
func (s *Service) writeEnvironment(name, file, contents string, gid int) error {
	path := s.path(filepath.Join(directory(name), file))
	if err := system.WriteFile(path, contents, 0o640); err != nil {
		return fmt.Errorf("write %s: %w", file, err)
	}
	return s.config.Chown(path, 0, gid)
}

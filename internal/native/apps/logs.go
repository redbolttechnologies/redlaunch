package apps

import (
	"context"
	"fmt"
	"io"
	"net/url"
	"regexp"
	"slices"
	"strconv"
	"strings"
	"unicode"

	"redlaunch/internal/native/envfile"
)

const (
	logLines = 1000
	// maxLogView limits what the page shows. The download is complete.
	maxLogView = 2 << 20
)

var terminalSequence = regexp.MustCompile(`\x1b(\[[0-?]*[ -/]*[@-~]|\][^\x07\x1b]*(\x07|\x1b\\)?|.)`)

// Logs returns the newest lines of a service's journal.
func (s *Service) Logs(ctx context.Context, name string) ([]string, error) {
	var output lastBytes
	if err := s.journal(ctx, name, &output, "--lines="+strconv.Itoa(logLines)); err != nil {
		return nil, err
	}
	text := string(output.data[max(0, len(output.data)-maxLogView):])
	if output.total > maxLogView {
		_, text, _ = strings.Cut(text, "\n")
	}
	text = terminalSequence.ReplaceAllString(strings.ToValidUTF8(text, "\ufffd"), "")
	text = strings.Map(func(r rune) rune {
		if unicode.IsControl(r) && r != '\n' && r != '\t' {
			return -1
		}
		return r
	}, text)
	if text = strings.TrimSuffix(text, "\n"); text == "" {
		return nil, nil
	}
	lines := strings.Split(text, "\n")
	return lines[max(0, len(lines)-logLines):], nil
}

// RedactedLogs returns the newest log lines without the values of the
// application's secrets. It cannot recognize a secret that the application wrote
// in another form.
func (s *Service) RedactedLogs(ctx context.Context, name string) ([]string, error) {
	lines, err := s.Logs(ctx, name)
	if err != nil {
		return nil, err
	}
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return nil, err
	}
	contents, err := s.readEnvironment(a.Name, secretsFile)
	if err != nil {
		return nil, err
	}
	var values []string
	for _, secret := range envfile.Parse(contents) {
		// Every line of a private key is secret.
		parts := append(strings.Split(secret.Value, "\n"), secret.Value)
		if address, err := url.Parse(secret.Value); err == nil && address.User != nil {
			if password, set := address.User.Password(); set {
				parts = append(parts, password)
			}
		}
		for _, part := range parts {
			// Short values such as "yes" are common words of a log.
			if part = strings.TrimSpace(part); len(part) >= 6 {
				values = append(values, part)
			}
		}
	}
	// A value can contain another one.
	slices.SortFunc(values, func(a, b string) int { return len(b) - len(a) })
	for i := range lines {
		for _, value := range values {
			lines[i] = strings.ReplaceAll(lines[i], value, "[secret]")
		}
	}
	return lines, nil
}

// WriteLogs copies a service's whole journal.
func (s *Service) WriteLogs(ctx context.Context, name string, output io.Writer) error {
	return s.journal(ctx, name, output)
}

func (s *Service) journal(ctx context.Context, name string, output io.Writer, options ...string) error {
	a, err := s.config.Store.Application(ctx, name)
	if err != nil {
		return err
	}
	// An earlier application may have used the same name.
	args := append([]string{"--unit=" + unitName(a.Name), "--since=@" + strconv.FormatInt(a.CreatedAt.Unix(), 10),
		"--output=short-iso", "--no-hostname", "--no-pager", "--quiet", "--all"}, options...)
	if err := s.config.Runner.Copy(ctx, output, "journalctl", args...); err != nil {
		return fmt.Errorf("read the journal: %w", err)
	}
	return nil
}

// lastBytes keeps at least the last maxLogView bytes that are written to it.
type lastBytes struct {
	data  []byte
	total int
}

func (l *lastBytes) Write(p []byte) (int, error) {
	l.data = append(l.data, p...)
	l.total += len(p)
	if len(l.data) > 2*maxLogView {
		l.data = append(l.data[:0], l.data[len(l.data)-maxLogView:]...)
	}
	return len(p), nil
}

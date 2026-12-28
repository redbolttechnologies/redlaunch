package apps

import (
	"context"
	"fmt"
	"io"
	"regexp"
	"strconv"
	"strings"
	"unicode"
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

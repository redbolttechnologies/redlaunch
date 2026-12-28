package system

import (
	"context"
	"errors"
	"strings"
	"testing"
)

func TestRunPassesArgumentsLiterally(t *testing.T) {
	output, err := Commands{}.Run(t.Context(), "printf", "%s", "$(id); `id` | cat")
	if err != nil || output != "$(id); `id` | cat" {
		t.Fatalf("output = %q, %v", output, err)
	}
}

func TestRunReportsOutputAndCancellation(t *testing.T) {
	_, err := Commands{}.Run(t.Context(), "ls", "/redlaunch-does-not-exist")
	var commandErr *Error
	if !errors.As(err, &commandErr) || !strings.Contains(commandErr.Output, "redlaunch-does-not-exist") {
		t.Fatalf("error = %v", err)
	}
	ctx, cancel := context.WithCancel(t.Context())
	cancel()
	if _, err := (Commands{}).Run(ctx, "sleep", "10"); !errors.Is(err, context.Canceled) {
		t.Fatalf("cancelled error = %v", err)
	}
}

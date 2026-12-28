// Package system runs host commands with explicit arguments.
package system

import (
	"bytes"
	"context"
	"fmt"
	"io"
	"os/exec"
	"strings"
	"sync"
	"time"
)

const maxErrorOutput = 4 << 10

// Runner executes one command. Implementations must never use a shell.
type Runner interface {
	Run(ctx context.Context, name string, args ...string) (string, error)
}

// Commands runs programs on this server.
type Commands struct{}

// Run executes a command with a fixed environment and returns its standard
// output. Errors contain the end of the combined output.
func (Commands) Run(ctx context.Context, name string, args ...string) (string, error) {
	command := prepare(ctx, name, args)
	var output bytes.Buffer
	var combined lockedBuffer
	command.Stdout = io.MultiWriter(&output, &combined)
	command.Stderr = &combined
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return output.String(), &Error{Command: name, Output: tail(combined.String()), Err: err}
	}
	return output.String(), nil
}

// Copy executes a command like Run and writes its standard output to a writer.
func (c Commands) Copy(ctx context.Context, output io.Writer, name string, args ...string) error {
	return c.Execute(ctx, Command{Name: name, Args: args, Output: output})
}

// Command is a program with redirected input or output.
type Command struct {
	Name string
	Args []string
	// Env contains additional variables. Unlike arguments, other users cannot
	// read them.
	Env    []string
	Input  io.Reader
	Output io.Writer
}

// Execute runs a command. Errors contain the end of its error output.
func (Commands) Execute(ctx context.Context, request Command) error {
	command := prepare(ctx, request.Name, request.Args)
	command.Env = append(command.Env, request.Env...)
	var problem bytes.Buffer
	command.Stdin, command.Stdout, command.Stderr = request.Input, request.Output, &problem
	if err := command.Run(); err != nil {
		if ctx.Err() != nil {
			err = ctx.Err()
		}
		return &Error{Command: request.Name, Output: tail(problem.String()), Err: err}
	}
	return nil
}

func prepare(ctx context.Context, name string, args []string) *exec.Cmd {
	command := exec.CommandContext(ctx, name, args...)
	command.Env = []string{
		"PATH=/usr/local/sbin:/usr/local/bin:/usr/sbin:/usr/bin:/sbin:/bin",
		"LC_ALL=C",
		"HOME=/root",
		"DEBIAN_FRONTEND=noninteractive",
	}
	// A cancelled command may leave children holding the output pipes.
	command.WaitDelay = 5 * time.Second
	return command
}

// Error describes a failed command.
type Error struct {
	Command string
	// Output is the end of the command's combined output.
	Output string
	Err    error
}

func (e *Error) Error() string {
	if e.Output == "" {
		return fmt.Sprintf("%s: %v", e.Command, e.Err)
	}
	return fmt.Sprintf("%s: %v: %s", e.Command, e.Err, e.Output)
}

func (e *Error) Unwrap() error { return e.Err }

func tail(output string) string {
	output = strings.TrimSpace(output)
	if len(output) > maxErrorOutput {
		output = output[len(output)-maxErrorOutput:]
	}
	return strings.ToValidUTF8(output, "")
}

// lockedBuffer collects stdout and stderr, which exec copies concurrently.
type lockedBuffer struct {
	mu     sync.Mutex
	buffer bytes.Buffer
}

func (b *lockedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.Write(p)
}

func (b *lockedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.buffer.String()
}

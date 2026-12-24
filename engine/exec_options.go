package engine

import (
	"errors"
	"fmt"
	"os/exec"
	"syscall"

	"github.com/lunguini/gocker/internal/termx"
)

// ExecOptions describes how to run a command in an existing container. The
// options are kept apart from the command because every backend requires them
// before the container name: anything after the name is the command itself.
type ExecOptions struct {
	Interactive bool     // -i: keep stdin open
	TTY         bool     // -t: allocate a TTY (only applied when stdin is one)
	Flags       []string // remaining CLI flags, e.g. ["-u", "root", "-e", "A=1"]
}

// Attached reports whether the caller's stdin/terminal should be connected.
func (o ExecOptions) Attached() bool { return o.Interactive || o.TTY }

// CLIArgs renders the options. -t is dropped when stdin is not a terminal:
// both CLIs fail on it with "not a console" / "not supported by device".
func (o ExecOptions) CLIArgs() []string {
	var args []string
	if o.Interactive {
		args = append(args, "-i")
	}
	if o.TTY && termx.StdinIsTTY() {
		args = append(args, "-t")
	}
	return append(args, o.Flags...)
}

// execArgs builds the full `exec` argument vector shared by both backends.
func execArgs(nameOrID string, opts ExecOptions, command []string) []string {
	args := append([]string{"exec"}, opts.CLIArgs()...)
	args = append(args, nameOrID)
	return append(args, command...)
}

// ExitError reports that a container's process ran and ended with a non-zero
// status. Its output has already been streamed to the user, so the CLI exits
// with Code and prints nothing more. Callers that add context with %w hide it
// from that shortcut on purpose: a wrapped error is gocker's own failure.
type ExitError struct {
	Code int
	Err  error
}

func (e *ExitError) Error() string {
	if e.Err != nil {
		return e.Err.Error()
	}
	return fmt.Sprintf("exit status %d", e.Code)
}

func (e *ExitError) Unwrap() error { return e.Err }

// AsExitError converts a failed child process into an ExitError. Errors that
// did not come from a finished process (binary missing, ...) pass through.
func AsExitError(err error) error {
	var ee *exec.ExitError
	if err == nil || !errors.As(err, &ee) {
		return err
	}
	code := ee.ExitCode()
	if ws, ok := ee.Sys().(syscall.WaitStatus); ok && ws.Signaled() {
		code = 128 + int(ws.Signal())
	}
	return &ExitError{Code: code, Err: err}
}

package engine

import (
	"context"
	"errors"
	"slices"
	"testing"
)

// Backends treat everything after the container name as the command.
func TestExecArgs_FlagsPrecedeContainer(t *testing.T) {
	got := execArgs("web", ExecOptions{Interactive: true, Flags: []string{"-u", "root"}}, []string{"ls", "-l"})
	if want := []string{"exec", "-i", "-u", "root", "web", "ls", "-l"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q", got, want)
	}
}

func TestContainerExitCodesArePreserved(t *testing.T) {
	apple := &Engine{Binary: makeFakeBinary(t, "exit 7")}
	nerd := &NerdctlRuntime{Binary: makeFakeBinary(t, `echo 'level=fatal msg="exec failed with exit code 5"' >&2; exit 1`)}
	ctx := context.Background()
	for name, tt := range map[string]struct {
		err  error
		want int
	}{
		"run":             {apple.ContainerRun(ctx, []string{"alpine"}, false), 7},
		"run interactive": {apple.ContainerRun(ctx, []string{"alpine"}, true), 7},
		"exec":            {apple.ContainerExec(ctx, "c", ExecOptions{}, []string{"x"}), 7},
		"nerdctl exec":    {nerd.ContainerExec(ctx, "c", ExecOptions{}, []string{"x"}), 5},
	} {
		// main checks the outermost type, so a wrapped ExitError must not pass.
		if e, ok := tt.err.(*ExitError); !ok || e.Code != tt.want {
			t.Errorf("%s: got %T %v, want ExitError %d", name, tt.err, tt.err, tt.want)
		}
	}
	if err := errors.New("no binary"); AsExitError(err) != err {
		t.Error("non-process errors must pass through")
	}
}

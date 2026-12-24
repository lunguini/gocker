package sandbox

import (
	"context"
	"errors"
	"strings"
	"testing"

	"github.com/lunguini/gocker/engine"
)

func runOpts() RunOptions {
	return RunOptions{Name: "s", Agent: "custom", Workspace: "/ws", ImageOverride: "alpine", Detach: true}
}

// direct returns a manager as used on Linux, where the agent is the
// container's main process.
func direct(rt engine.Runtime) *Manager { return &Manager{eng: rt} }

// ContainerRemove is never mocked in this file: Run must not delete containers.

func TestRun_RefusesForeignContainer(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rt := &engine.MockRuntime{ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
		return []byte(`[{"status":"stopped"}]`), nil
	}}
	if err := direct(rt).Run(context.Background(), runOpts()); err == nil || !strings.Contains(err.Error(), "not a gocker sandbox") {
		t.Errorf("got %v", err)
	}
}

func TestRun_UnknownStatusIsNotMissing(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_ = SaveState(&SandboxState{Name: "s", ContainerID: "s", Workspace: "/ws", Status: "running"})
	rt := &engine.MockRuntime{ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
		return nil, errors.New("XPC connection error")
	}}
	if err := direct(rt).Run(context.Background(), runOpts()); err == nil {
		t.Error("expected an error")
	}
	if _, err := LoadState("s"); err != nil {
		t.Errorf("state was dropped: %v", err)
	}
}

func TestRun_OtherWorkspaceIsRefused(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_ = SaveState(&SandboxState{Name: "s", ContainerID: "s", Workspace: "/other/app", Status: "running"})
	rt := &engine.MockRuntime{ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
		return []byte(`[{"status":"running"}]`), nil
	}}
	if err := direct(rt).Run(context.Background(), runOpts()); err == nil || !strings.Contains(err.Error(), "/other/app") {
		t.Errorf("got %v", err)
	}
}

// While the agent runs, the sandbox must already be recorded; when it exits
// with an error, the sandbox is kept and its exit code passed on.
func TestRun_FailedAgentKeepsSandbox(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	ran := false
	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
			if ran {
				return []byte(`[{"status":"stopped"}]`), nil
			}
			return []byte(`[]`), nil
		},
		ContainerRunFunc: func(context.Context, []string, bool) error {
			if _, err := LoadState("s"); err != nil {
				t.Errorf("no state while running: %v", err)
			}
			ran = true
			return &engine.ExitError{Code: 130}
		},
	}
	err := direct(rt).Run(context.Background(), runOpts())
	if e, ok := err.(*engine.ExitError); !ok || e.Code != 130 {
		t.Errorf("got %v, want ExitError 130", err)
	}
	if st, err := LoadState("s"); err != nil || st.Status != "stopped" {
		t.Errorf("state = %+v, %v", st, err)
	}
}

func TestRun_NothingCreatedLeavesNoState(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) { return []byte(`[]`), nil },
		ContainerRunFunc:     func(context.Context, []string, bool) error { return errors.New("pull failed") },
	}
	if err := direct(rt).Run(context.Background(), runOpts()); err == nil {
		t.Error("expected an error")
	}
	if _, err := LoadState("s"); err == nil {
		t.Error("stale state left behind")
	}
}

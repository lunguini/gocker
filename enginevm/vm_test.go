package enginevm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"slices"
	"strings"
	"testing"

	"github.com/lunguini/gocker/engine"
)

func TestRuntimePIDsMatchesOnlyThisVM(t *testing.T) {
	ps := `  101 /opt/x/container-runtime-linux start --root /a/gocker-engine --uuid gocker-engine
  102 /opt/x/container-runtime-linux start --root /a/gocker-engine-dev --uuid gocker-engine-dev
  103 grep container-runtime-linux --uuid
  104 vim --uuid gocker-engine
`
	if got := runtimePIDs(ps, "gocker-engine"); !slices.Equal(got, []int{101}) {
		t.Errorf("got %v", got)
	}
}

func TestIsOwned(t *testing.T) {
	for name, want := range map[string]bool{
		"gocker-engine": true, "gocker-engine-data": true, "gocker-engine-t1": true, "gocker-engineer": false, "web": false,
	} {
		if IsOwned(name) != want {
			t.Errorf("%s: want %v", name, want)
		}
	}
}

// fakeApple records the commands that change something.
func fakeApple(inspect func() ([]byte, error)) (*engine.MockRuntime, *[]string) {
	var calls []string
	return &engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) { return inspect() },
		ContainerStartFunc: func(_ context.Context, name string) error {
			calls = append(calls, "start "+name)
			return nil
		},
		ExecFunc: func(_ context.Context, args ...string) ([]byte, []byte, error) {
			if args[0] == "run" && args[1] == "--help" {
				return []byte("  --cap-add <cap>\n"), nil, nil
			}
			calls = append(calls, strings.Join(args[:min(2, len(args))], " "))
			return nil, nil, nil
		},
	}, &calls
}

func testVM(t *testing.T, rt engine.Runtime) *VM {
	if _, err := embeddedAgent(); err != nil {
		t.Skip("needs 'make agent'")
	}
	return NewVM(rt, Spec{Dir: t.TempDir(), Shares: []string{"/Users/me"}}, io.Discard)
}

func testFlags(t *testing.T, rt engine.Runtime) engine.RunFlags {
	t.Helper()
	f, err := engine.ReadRunFlags(context.Background(), rt)
	if err != nil {
		t.Fatal(err)
	}
	return f
}

// If creating fails because a VM is there after all, it must survive.
func TestFailedCreateSparesForeignVM(t *testing.T) {
	first := true
	rt, calls := fakeApple(func() ([]byte, error) {
		if first {
			first = false
			return []byte("[]"), nil
		}
		return []byte(`[{"status":{"state":"running"}}]`), nil
	})
	exec := rt.ExecFunc
	rt.ExecFunc = func(ctx context.Context, args ...string) ([]byte, []byte, error) {
		if args[0] == "run" && args[1] == "--label" {
			return nil, []byte("already exists"), errors.New("exit status 1")
		}
		return exec(ctx, args...)
	}
	if err := testVM(t, rt).Start(context.Background(), func(string) {}); err == nil {
		t.Error("want an error")
	}
	if got := strings.Join(*calls, "; "); strings.Contains(got, "delete") {
		t.Errorf("ran %s", got)
	}
}

func TestStopErrorDoesNotKill(t *testing.T) {
	rt, _ := fakeApple(func() ([]byte, error) { return []byte(`[{"status":{"state":"running"}}]`), nil })
	rt.ExecFunc = func(context.Context, ...string) ([]byte, []byte, error) {
		return nil, []byte("XPC connection error"), errors.New("exit status 1")
	}
	var log strings.Builder
	vm := NewVM(rt, Spec{Dir: t.TempDir()}, &log)
	if err := vm.Stop(context.Background()); err == nil || strings.Contains(log.String(), "ending its process") {
		t.Errorf("err %v, log %s", err, log.String())
	}
}

func TestParseShares(t *testing.T) {
	got, err := parseShares([]byte(`[{"configuration":{"mounts":[
		{"source":"/Users/me/","destination":"/Users/me"},{"source":"/Users/me/.gocker/engine/agent","destination":"/gocker"},
		{"source":"/x/volume.img","destination":"/var/lib/docker"}]}}]`))
	if err != nil || !slices.Equal(got, []string{"/Users/me"}) {
		t.Errorf("got %v, %v", got, err)
	}
}

// Not knowing the state must never lead to deleting or creating a VM.
func TestStartLeavesVMAloneWhenUnsure(t *testing.T) {
	for name, inspect := range map[string]func() ([]byte, error){
		"inspect fails": func() ([]byte, error) { return nil, errors.New("XPC connection error") },
		"unknown state": func() ([]byte, error) { return []byte(`[{"status":{"state":"paused"}}]`), nil },
	} {
		rt, calls := fakeApple(inspect)
		if err := testVM(t, rt).Start(context.Background(), func(string) {}); err == nil {
			t.Errorf("%s: want an error", name)
		}
		if len(*calls) > 0 {
			t.Errorf("%s: ran %v", name, *calls)
		}
	}
}

func TestStartRecreatesOnlyForNewSettings(t *testing.T) {
	stopped := func(spec string) func() ([]byte, error) {
		return func() ([]byte, error) {
			return fmt.Appendf(nil, `[{"configuration":{"labels":{%q:%q}},"status":{"state":"stopped"}}]`, specLabel, spec), nil
		}
	}
	rt, calls := fakeApple(stopped("old"))
	vm := testVM(t, rt)
	if err := vm.Start(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if got := strings.Join(*calls, "; "); !strings.Contains(got, "delete --force") || !strings.Contains(got, "run --label") || strings.Contains(got, "volume delete") {
		t.Errorf("changed settings: ran %s", got)
	}

	hash, err := InstallAgent(context.Background(), vm.Spec.agentDir())
	if err != nil {
		t.Fatal(err)
	}
	rt.ContainerInspectFunc = func(context.Context, string) ([]byte, error) {
		return stopped(specHash(vm.createArgs(testFlags(t, rt), hash)))()
	}
	*calls = nil
	if err := vm.Start(context.Background(), func(string) {}); err != nil {
		t.Fatal(err)
	}
	if !slices.Equal(*calls, []string{"start gocker-engine"}) {
		t.Errorf("same settings: ran %v", *calls)
	}
}

func TestCreateArgs(t *testing.T) {
	rt, _ := fakeApple(nil)
	args := strings.Join(testVM(t, rt).createArgs(testFlags(t, rt), "h"), " ")
	for _, want := range []string{"-v gocker-engine-data:/var/lib/docker", "-v /Users/me:/Users/me", "--cap-add ALL", "--ip=127.0.0.1", "@sha256:"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in %s", want, args)
		}
	}
	if strings.Contains(args, "--rosetta") {
		t.Error("passed a flag this CLI does not have")
	}
}

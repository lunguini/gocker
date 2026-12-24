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

	hash, err := installAgent(context.Background(), vm.Spec.agentDir())
	if err != nil {
		t.Fatal(err)
	}
	rt.ContainerInspectFunc = func(context.Context, string) ([]byte, error) {
		return stopped(specHash(vm.createArgs(context.Background(), hash)))()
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
	args := strings.Join(testVM(t, rt).createArgs(context.Background(), "h"), " ")
	for _, want := range []string{"-v gocker-engine-data:/var/lib/docker", "-v /Users/me:/Users/me", "--cap-add ALL", "--ip=127.0.0.1", "@sha256:"} {
		if !strings.Contains(args, want) {
			t.Errorf("missing %q in %s", want, args)
		}
	}
	if strings.Contains(args, "--rosetta") {
		t.Error("passed a flag this CLI does not have")
	}
}

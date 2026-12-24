package sharedvm

import (
	"context"
	"errors"
	"strings"
	"testing"
	"time"

	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
)

func newTestManager(rt engine.Runtime) *Manager {
	return &Manager{
		apple:  rt,
		config: config.SharedVM{},
		mounts: map[string]string{},
		name:   vmName,
	}
}

// ---- status resolution ----

func TestResolveStatus(t *testing.T) {
	inspectOK := func(out string) func(context.Context, string) ([]byte, error) {
		return func(context.Context, string) ([]byte, error) { return []byte(out), nil }
	}
	inspectErr := func(err error) func(context.Context, string) ([]byte, error) {
		return func(context.Context, string) ([]byte, error) { return nil, err }
	}
	tests := []struct {
		name    string
		inspect func(context.Context, string) ([]byte, error)
		answers bool
		want    string
		wantErr bool
	}{
		{"array, string status", inspectOK(`[{"status":"running"}]`), false, "running", false},
		{"object, string status", inspectOK(`{"status":"stopped"}`), false, "stopped", false},
		{"1.1.0 status object", inspectOK(`[{"status":{"state":"running","networks":[]}}]`), false, "running", false},
		{"shutting down", inspectOK(`[{"status":{"state":"stopping"}}]`), false, "stopping", false},
		{"unknown name", inspectOK(`[]`), false, "", false},
		{"not found error", inspectErr(errors.New("no such container")), false, "", false},
		{"classified not found", inspectErr(engine.ErrNotFound), false, "", false},
		// Everything below used to count as "missing" and got the VM deleted.
		{"failed inspect, VM silent", inspectErr(errors.New("XPC connection error")), false, "", true},
		{"failed inspect, VM answers", inspectErr(errors.New("XPC connection error")), true, "running", false},
		{"no status field", inspectOK(`[{"configuration":{}}]`), false, "", true},
		{"garbage", inspectOK(`not json`), false, "", true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			m := newTestManager(&engine.MockRuntime{
				ContainerInspectFunc: tt.inspect,
				ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) {
					if tt.answers {
						return nil, nil, nil
					}
					return nil, nil, errors.New("not running")
				},
			})
			got, err := m.resolveStatus(context.Background())
			if got != tt.want || (err != nil) != tt.wantErr {
				t.Errorf("got (%q, %v), want (%q, error=%v)", got, err, tt.want, tt.wantErr)
			}
		})
	}
}

// A VM whose state cannot be determined must never be removed or recreated:
// every image and volume lives inside it. The mock panics on Remove/Run.
func TestEnsureRunning_UnknownStateNeverTouchesVM(t *testing.T) {
	useTempState(t)
	m := newTestManager(&engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
			return nil, errors.New("XPC connection interrupted")
		},
		ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) {
			return nil, nil, errors.New("not running")
		},
	})
	if err := m.EnsureRunning(context.Background()); err == nil || !strings.Contains(err.Error(), "leaving it untouched") {
		t.Errorf("got %v, want a refusal", err)
	}
}

// If the name turns out to be taken after all, creation fails and the
// existing VM stays.
func TestEnsureRunning_NameTakenKeepsExistingVM(t *testing.T) {
	useTempState(t)
	inspects := 0
	m := newTestManager(&engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
			inspects++
			if inspects == 1 {
				return []byte(`[]`), nil // wrong answer
			}
			return []byte(`[{"status":"stopped"}]`), nil
		},
		ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) { return nil, nil, nil },
		ContainerRunFunc: func(context.Context, []string, bool) error {
			return errors.New("container already exists")
		},
	})
	if err := m.EnsureRunning(context.Background()); err == nil {
		t.Fatal("expected an error")
	}
}

func TestStart_WaitsForContainerd(t *testing.T) {
	useTempState(t)
	probes := 0
	m := newTestManager(&engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) { return []byte(`[{"status":"stopped"}]`), nil },
		ContainerStartFunc:   func(context.Context, string) error { return nil },
		ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) {
			probes++
			if probes < 3 {
				return nil, nil, errors.New("containerd.sock: no such file")
			}
			return nil, nil, nil
		},
	})
	if err := m.EnsureRunning(context.Background()); err != nil {
		t.Fatal(err)
	}
	if probes != 3 {
		t.Errorf("probed %d times, want 3", probes)
	}
}

func TestReleaseIfIdle(t *testing.T) {
	tests := []struct {
		name                 string
		running, all, vols   string
		fail                 bool
		wantStop, wantRemove bool
		wantErr              bool
	}{
		{name: "another project is running", running: "a", all: "a"},
		{name: "named volume left", vols: "db", wantStop: true},
		{name: "stopped container left", all: "a", wantStop: true},
		{name: "empty", wantRemove: true},
		{name: "contents unknown", fail: true, wantErr: true},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			useTempState(t)
			var stopped, removed bool
			m := newTestManager(&engine.MockRuntime{
				ContainerInspectFunc: func(context.Context, string) ([]byte, error) { return []byte(`[{"status":"running"}]`), nil },
				ExecFunc: func(_ context.Context, args ...string) ([]byte, []byte, error) {
					if tt.fail {
						return nil, nil, errors.New("containerd down")
					}
					switch strings.Join(args[3:], " ") {
					case "ps -q":
						return []byte(tt.running), nil, nil
					case "ps -a -q":
						return []byte(tt.all), nil, nil
					case "volume ls -q":
						return []byte(tt.vols), nil, nil
					}
					return nil, nil, nil
				},
				ContainerStopFunc:   func(context.Context, string) error { stopped = true; return nil },
				ContainerRemoveFunc: func(context.Context, string, bool) error { removed = true; return nil },
			})
			err := m.ReleaseIfIdle(context.Background())
			if stopped != tt.wantStop || removed != tt.wantRemove || (err != nil) != tt.wantErr {
				t.Errorf("stopped=%v removed=%v err=%v", stopped, removed, err)
			}
		})
	}
}

// Failing to look inside the VM is not the same as finding it empty.
func TestExpandMounts_UnknownContentsRefuses(t *testing.T) {
	for _, status := range []string{"running", "stopped"} {
		useTempState(t)
		m := newTestManager(&engine.MockRuntime{
			ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
				return []byte(`[{"status":"` + status + `"}]`), nil
			},
			ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) {
				return nil, nil, errors.New("containerd not up yet")
			},
		})
		err := m.ExpandMounts(context.Background(), []string{"/opt/data"})
		if err == nil || !strings.Contains(err.Error(), "could not be checked") {
			t.Errorf("%s: got %v, want a refusal", status, err)
		}
	}
}

func useTempState(t *testing.T) {
	t.Helper()
	dir, origDir, origInterval := t.TempDir(), stateDir, readyInterval
	stateDir = func() string { return dir }
	readyInterval = time.Millisecond
	t.Cleanup(func() { stateDir, readyInterval = origDir, origInterval })
}

// ---- EnsureRunning state machine tests ----

func TestEnsureRunning_AlreadyRunning(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return []byte(`[{"status":"running"}]`), nil
		},
	}
	m := newTestManager(rt)
	err := m.EnsureRunning(context.Background())
	if err != nil {
		t.Errorf("expected nil error, got %v", err)
	}
}

func TestEnsureRunning_Stopped_Starts(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	var startedName string
	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return []byte(`[{"status":"stopped"}]`), nil
		},
		ContainerStartFunc: func(ctx context.Context, nameOrID string) error {
			startedName = nameOrID
			return nil
		},
		ExecFunc: func(ctx context.Context, args ...string) ([]byte, []byte, error) { return nil, nil, nil },
	}
	m := newTestManager(rt)
	err := m.EnsureRunning(context.Background())
	if err != nil {
		t.Errorf("expected nil error, got %v", err)
	}
	if startedName != vmName {
		t.Errorf("expected ContainerStart called with %q, got %q", vmName, startedName)
	}
}

func TestEnsureRunning_Missing_Creates(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	var removeCalled bool
	var runCalled bool
	var runInteractive bool
	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return nil, errors.New("no such container")
		},
		ExecFunc: func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			// Before ContainerRun: probe fails (VM doesn't exist).
			// After ContainerRun: readiness probe succeeds (VM is up).
			if runCalled {
				return nil, nil, nil
			}
			return nil, nil, errors.New("container not running")
		},
		ContainerRemoveFunc: func(ctx context.Context, nameOrID string, force bool) error {
			removeCalled = true
			return nil
		},
		ContainerRunFunc: func(ctx context.Context, args []string, interactive bool) error {
			runCalled = true
			runInteractive = interactive
			return nil
		},
	}
	m := newTestManager(rt)
	err := m.EnsureRunning(context.Background())
	if err != nil {
		t.Errorf("expected nil error, got %v", err)
	}
	if removeCalled {
		t.Error("nothing may be removed before creating the VM")
	}
	if !runCalled {
		t.Error("expected ContainerRun to be called")
	}
	if runInteractive {
		t.Error("expected ContainerRun to be called with interactive=false")
	}
}

// A failed attempt cleans up what it created, recognised by its label.
func TestEnsureRunning_CreateFails_CleansUp(t *testing.T) {
	useTempState(t)
	removed := 0
	created := ""
	m := newTestManager(&engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
			if created == "" {
				return nil, errors.New("no such container")
			}
			return []byte(`[{"configuration":{"labels":{"` + strings.Replace(created, "=", `":"`, 1) + `"}}}]`), nil
		},
		ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) { return nil, nil, nil },
		ContainerRemoveFunc: func(context.Context, string, bool) error {
			removed++
			return nil
		},
		ContainerRunFunc: func(_ context.Context, args []string, _ bool) error {
			for i, a := range args {
				if a == "--label" {
					created = args[i+1]
				}
			}
			return errors.New("run failed")
		},
	})
	err := m.EnsureRunning(context.Background())
	if err == nil || !strings.Contains(err.Error(), "creating shared VM") {
		t.Errorf("unexpected error %v", err)
	}
	if removed != 1 {
		t.Errorf("removed %d times, want 1", removed)
	}
}

func TestEnsureRunning_InspectFails_ProbeSucceeds_SkipsCreate(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	// Pre-populate state file saying VM is running
	_ = SaveVMState(&VMState{Name: vmName, Status: "running", Image: "test"})

	var createCalled bool
	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return nil, errors.New("transient error")
		},
		ExecFunc: func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			// Probe succeeds — VM is actually alive
			return nil, nil, nil
		},
		ContainerRunFunc: func(ctx context.Context, args []string, interactive bool) error {
			createCalled = true
			return nil
		},
	}
	m := newTestManager(rt)
	err := m.EnsureRunning(context.Background())
	if err != nil {
		t.Errorf("expected nil error, got %v", err)
	}
	if createCalled {
		t.Error("expected ContainerRun NOT to be called when probe succeeds")
	}
}

func TestEnsureRunning_StartFails(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return []byte(`[{"status":"stopped"}]`), nil
		},
		ContainerStartFunc: func(ctx context.Context, nameOrID string) error {
			return errors.New("start failed")
		},
	}
	m := newTestManager(rt)
	err := m.EnsureRunning(context.Background())
	if err == nil {
		t.Fatal("expected error, got nil")
	}
	if !strings.Contains(err.Error(), "starting shared VM") {
		t.Errorf("expected error to contain \"starting shared VM\", got %q", err.Error())
	}
}

func TestExpandMounts_AddsNewMount(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	var removeCalled, runCalled bool
	rt := &engine.MockRuntime{
		ContainerListFunc: func(ctx context.Context, all bool) ([]engine.ContainerInfo, error) {
			return nil, nil
		},
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return []byte(`[{"status":"running"}]`), nil
		},
		ContainerRemoveFunc: func(ctx context.Context, nameOrID string, force bool) error {
			removeCalled = true
			return nil
		},
		ContainerStopFunc: func(ctx context.Context, nameOrID string) error {
			return nil
		},
		ContainerRunFunc: func(ctx context.Context, args []string, interactive bool) error {
			runCalled = true
			return nil
		},
		ExecFunc: func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			return nil, nil, nil
		},
	}

	m := newTestManager(rt)
	m.mounts = map[string]string{"/Users/adrian": "/host/Users/adrian"}

	err := m.ExpandMounts(context.Background(), []string{"/opt/data"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !removeCalled {
		t.Error("expected VM to be removed for recreation")
	}
	if !runCalled {
		t.Error("expected VM to be recreated")
	}
	if _, ok := m.mounts["/opt/data"]; !ok {
		t.Error("expected /opt/data to be added to mounts")
	}
}

func TestExpandMounts_AlreadyCovered(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	rt := &engine.MockRuntime{}
	m := newTestManager(rt)
	m.mounts = map[string]string{"/Users/adrian": "/host/Users/adrian"}

	err := m.ExpandMounts(context.Background(), []string{"/Users/adrian/code"})
	if err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
}

// When the VM holds state (containers/images) and the caller is
// non-interactive with no override, recreation is refused rather than
// silently destroying that state.
func TestExpandMounts_VMHasState_NonInteractiveRefuses(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()

	var runCalled bool
	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return []byte(`[{"status":"running"}]`), nil
		},
		ExecFunc: func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			// Any nerdctl ps/images probe reports one item — the VM has state.
			return []byte("abc123\n"), nil, nil
		},
		ContainerRunFunc: func(ctx context.Context, args []string, interactive bool) error {
			runCalled = true
			return nil
		},
	}
	m := newTestManager(rt)
	m.mounts = map[string]string{"/Users/adrian": "/host/Users/adrian"}

	err := m.ExpandMounts(context.Background(), []string{"/opt/data"})
	if err == nil {
		t.Fatal("expected refusal when the VM holds state and no confirmation is available")
	}
	if !strings.Contains(err.Error(), "Refusing without confirmation") {
		t.Errorf("expected refusal error, got: %v", err)
	}
	if runCalled {
		t.Error("VM must not be recreated without confirmation")
	}
	if _, ok := m.mounts["/opt/data"]; ok {
		t.Error("mounts must not be mutated when recreation is refused")
	}
}

// With GOCKER_ASSUME_YES set, the same state does not block recreation.
func TestExpandMounts_VMHasState_AssumeYesProceeds(t *testing.T) {
	tmpDir := t.TempDir()
	origStateDir := stateDir
	stateDir = func() string { return tmpDir }
	defer func() { stateDir = origStateDir }()
	t.Setenv("GOCKER_ASSUME_YES", "1")

	var runCalled bool
	rt := &engine.MockRuntime{
		ContainerInspectFunc: func(ctx context.Context, nameOrID string) ([]byte, error) {
			return []byte(`[{"status":"running"}]`), nil
		},
		ContainerStopFunc: func(ctx context.Context, nameOrID string) error { return nil },
		ContainerRemoveFunc: func(ctx context.Context, nameOrID string, force bool) error {
			return nil
		},
		ContainerRunFunc: func(ctx context.Context, args []string, interactive bool) error {
			runCalled = true
			return nil
		},
		ExecFunc: func(ctx context.Context, args ...string) ([]byte, []byte, error) {
			// State probes report an image; readiness probe after run succeeds.
			if runCalled {
				return nil, nil, nil
			}
			return []byte("img1\n"), nil, nil
		},
	}
	m := newTestManager(rt)
	m.mounts = map[string]string{"/Users/adrian": "/host/Users/adrian"}

	if err := m.ExpandMounts(context.Background(), []string{"/opt/data"}); err != nil {
		t.Fatalf("unexpected error: %v", err)
	}
	if !runCalled {
		t.Error("expected VM to be recreated when GOCKER_ASSUME_YES is set")
	}
	if _, ok := m.mounts["/opt/data"]; !ok {
		t.Error("expected /opt/data added to mounts after successful recreate")
	}
}

// Unknown flags are fatal to Apple's CLI, missing ones break nested containers.
func TestNestingArgs_FollowCLISupport(t *testing.T) {
	for help, want := range map[string]string{
		"  --name <name>": "",
		"  --cap-add <cap>\n  --read-only   Mount the root filesystem as read-only": "--cap-add ALL",
		"  --cap-add <cap>\n  --masked-path <path>\n  --read-only-path <path>":      "--cap-add ALL --read-only-path NONE --masked-path NONE",
	} {
		m := newTestManager(&engine.MockRuntime{ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) {
			return []byte(help), nil, nil
		}})
		if got := strings.Join(m.nestingArgs(), " "); got != want {
			t.Errorf("help %q: got %q, want %q", help, got, want)
		}
	}
}

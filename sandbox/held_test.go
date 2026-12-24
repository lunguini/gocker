package sandbox

import (
	"context"
	"encoding/json"
	"fmt"
	"maps"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"testing"
	"time"

	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/sandbox/guard"
)

const imageJSON = `[{"variants":[
 {"platform":{"os":"linux","architecture":"amd64"},"config":{"config":{"Cmd":["wrong"]}}},
 {"platform":{"os":"linux","architecture":"arm64"},"config":{"config":{"Entrypoint":["/entry"],"Cmd":["agent"]}}}]}]`

// heldRuntime is a fake backend that records what it was asked to run.
type heldRuntime struct {
	*engine.MockRuntime
	status string
	run    []string
	execs  [][]string
	stops  int
}

func newHeldRuntime() *heldRuntime {
	h := &heldRuntime{}
	h.MockRuntime = &engine.MockRuntime{
		ContainerInspectFunc: func(context.Context, string) ([]byte, error) {
			if h.status == "" {
				return []byte(`[]`), nil
			}
			return []byte(`[{"status":"` + h.status + `"}]`), nil
		},
		ExecFunc: func(_ context.Context, args ...string) ([]byte, []byte, error) {
			if args[0] == "run" {
				h.run, h.status = args, "running"
			}
			return []byte(imageJSON), nil, nil
		},
		ContainerExecFunc: func(_ context.Context, _ string, _ engine.ExecOptions, cmd []string) error {
			h.execs = append(h.execs, cmd)
			return &engine.ExitError{Code: 3}
		},
		ContainerStopFunc: func(context.Context, string) error { h.stops++; h.status = "stopped"; return nil },
		ContainerStartFunc: func(context.Context, string) error {
			h.status = "running"
			return nil
		},
	}
	return h
}

func heldOpts(t *testing.T) RunOptions {
	t.Helper()
	t.Setenv("HOME", t.TempDir())
	// The helper is not embedded in plain test builds.
	return RunOptions{Name: "s", Agent: "custom", Workspace: t.TempDir(), ImageOverride: "img", NetworkPolicy: "allow"}
}

func skipWithoutHelper(t *testing.T) {
	if _, err := os.Stat(filepath.Join("..", "enginevm", "agent", "vmagent-arm64.gz")); err != nil {
		t.Skip("needs 'make agent'")
	}
}

func TestHeld_AgentRunsInSessionsAndVMStopsAfterwards(t *testing.T) {
	skipWithoutHelper(t)
	opts, rt := heldOpts(t), newHeldRuntime()
	m := &Manager{eng: rt, held: true}
	for i := 1; i <= 2; i++ { // the second run resumes the same sandbox
		err := m.Run(context.Background(), opts)
		if e, ok := err.(*engine.ExitError); !ok || e.Code != 3 {
			t.Fatalf("run %d: got %v, want the agent's exit code 3", i, err)
		}
		if len(rt.execs) != i || !slices.Equal(rt.execs[i-1], []string{helper, "enter", "--", "/entry", "agent"}) {
			t.Fatalf("run %d: executed %v", i, rt.execs)
		}
		if rt.stops != i {
			t.Errorf("run %d: stopped %d times", i, rt.stops)
		}
	}
	if got := rt.run[len(rt.run)-1]; got != "hold" {
		t.Errorf("main process is %q", got)
	}
	if want := opts.Workspace + ":" + opts.Workspace; !slices.Contains(rt.run, want) {
		t.Errorf("workspace is not at its own path: %v", rt.run)
	}
}

// Two terminals in one sandbox: closing one must not end the other.
func TestHeld_BackgroundStaysUpUntilStopped(t *testing.T) {
	skipWithoutHelper(t)
	opts, rt := heldOpts(t), newHeldRuntime()
	m := &Manager{eng: rt, held: true}
	opts.Detach = true
	if err := m.Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	if rt.run[len(rt.run)-1] != "hold" || len(rt.execs) > 0 {
		t.Errorf("the agent was started without a terminal: %v, %v", rt.run, rt.execs)
	}
	_ = m.Exec(context.Background(), "s", engine.ExecOptions{}, []string{"id"})
	opts.Detach = false
	_ = m.Run(context.Background(), opts)
	if len(rt.execs) != 2 || rt.stops != 0 {
		t.Errorf("executed %v, stopped %d times", rt.execs, rt.stops)
	}
	if err := m.Stop(context.Background(), "s"); err != nil {
		t.Fatal(err)
	}
	// Used again without --detach, it stops with the session.
	if _ = m.Run(context.Background(), opts); rt.stops != 2 {
		t.Errorf("stopped %d times", rt.stops)
	}
}

func TestOtherAgentsSeedNoSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	for name, data := range map[string]string{
		".codex/config.toml":    "model = \"gpt-x\"\nnotify = [\"/Users/me/x\"]\nmodel_instructions_file = \"/Users/me/s\"\n[mcp_servers.a.env]\nmodel = \"secret\"\n",
		".codex/auth.json":      "secret",
		".gemini/settings.json": `{"ui":{"theme":"Dracula"},"mcpServers":{"a":{"env":{"K":"secret"}}},"model":{"name":"m"}}`,
		".gemini/GEMINI.md":     "be brief",
	} {
		if err := os.MkdirAll(filepath.Dir(filepath.Join(home, name)), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(home, name), []byte(data), 0o600); err != nil {
			t.Fatal(err)
		}
	}
	for agent, want := range map[string]map[string]string{
		"codex":  {".codex/host-config.toml": "model = \"gpt-x\"\n"},
		"gemini": {".gemini/host-settings.json": `{"ui":{"theme":"Dracula"},"model":{"name":"m"}}`, ".gemini/GEMINI.md": "be brief"},
	} {
		dir := t.TempDir()
		if err := writeSeed(dir, RunOptions{Agent: agent, SyncConfig: true}); err != nil {
			t.Fatal(err)
		}
		got := map[string]string{}
		_ = filepath.WalkDir(dir, func(path string, d os.DirEntry, _ error) error {
			if !d.IsDir() {
				data, _ := os.ReadFile(path)
				rel, _ := filepath.Rel(dir, path)
				got[rel] = string(data)
			}
			return nil
		})
		if !maps.Equal(got, want) {
			t.Errorf("%s: got %q", agent, got)
		}
	}
}

func TestGuardWithoutKeyIsReplaced(t *testing.T) {
	if exec.Command("ps", "-p", "1").Run() != nil {
		t.Skip("ps is blocked here, e.g. by a sandbox")
	}
	t.Setenv("HOME", t.TempDir())
	t.Setenv("ANTHROPIC_API_KEY", "x")
	if err := os.MkdirAll(filesDir("s"), 0o700); err != nil {
		t.Fatal(err)
	}
	state := &SandboxState{Name: "s", Guarded: true, Injected: []string{"anthropic"}}
	for _, tc := range []struct {
		keys   string
		killed bool
	}{{`["anthropic"]`, false}, {`null`, true}} {
		// Looks like a guard and holds the lock.
		cmd := exec.Command("sh", "-c", "while :; do sleep 0.1; done", "sandbox", "guard", "s")
		lock, err := os.Create(filepath.Join(filesDir("s"), "guard.lock"))
		if err != nil {
			t.Fatal(err)
		}
		if err := syscall.Flock(int(lock.Fd()), syscall.LOCK_EX); err != nil {
			t.Fatal(err)
		}
		if err := cmd.Start(); err != nil {
			t.Fatal(err)
		}
		_, _ = fmt.Fprintf(lock, `{"pid":%d,"keys":%s}`, cmd.Process.Pid, tc.keys)
		time.Sleep(100 * time.Millisecond)
		replaceGuardWithoutKeys(state)
		ended := make(chan error, 1)
		go func() { ended <- cmd.Wait() }()
		killed := false
		select {
		case <-ended: //nolint:errcheck // that it ended is what counts
			killed = true
		case <-time.After(500 * time.Millisecond):
			_ = cmd.Process.Kill()
		}
		_ = lock.Close()
		if killed != tc.killed {
			t.Errorf("keys %s: ended = %v", tc.keys, killed)
		}
	}
}

func TestHeld_ExecStartsAndStopsVM(t *testing.T) {
	opts, rt := heldOpts(t), newHeldRuntime()
	rt.status = "stopped"
	m := &Manager{eng: rt, held: true}
	_ = SaveState(&SandboxState{Name: "s", ContainerID: "s", Workspace: opts.Workspace, Command: []string{"agent"}})
	if err := m.Exec(context.Background(), "s", engine.ExecOptions{}, []string{"id"}); err == nil || len(rt.execs) != 1 || rt.stops != 1 {
		t.Errorf("got %v, executed %v, stopped %d times", err, rt.execs, rt.stops)
	}
	// Starting this one would run its command a second time.
	_ = SaveState(&SandboxState{Name: "s", ContainerID: "s", Workspace: opts.Workspace})
	if err := m.Exec(context.Background(), "s", engine.ExecOptions{}, []string{"id"}); err == nil || len(rt.execs) != 1 || rt.status != "stopped" {
		t.Errorf("got %v, executed %v", err, rt.execs)
	}
}

func TestHeld_SecondSessionKeepsVM(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	first, err := beginSession("s")
	if err != nil {
		t.Fatal(err)
	}
	second, err := beginSession("s")
	if err != nil {
		t.Fatal(err)
	}
	stopped := 0
	stop := func() error { stopped++; return nil }
	if _ = first(stop); stopped != 0 {
		t.Error("the first session ended the sandbox under the second")
	}
	if _ = second(stop); stopped != 1 {
		t.Error("the last session did not end the sandbox")
	}
}

func TestCreateArgs_DenyHasNoNetworkCard(t *testing.T) {
	skipWithoutHelper(t)
	opts := heldOpts(t)
	opts.NetworkPolicy = "deny"
	m := &Manager{eng: newHeldRuntime(), held: true}
	args, cleanup, err := m.createArgs(context.Background(), opts, &SandboxState{}, nil)
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	if got := strings.Join(args, " "); !strings.Contains(got, "--network none --dns 127.0.0.1") {
		t.Errorf("args: %s", got)
	}
}

// The real key must appear neither in the arguments nor in the VM.
func TestCreateArgs_KeyStaysOutside(t *testing.T) {
	skipWithoutHelper(t)
	opts := heldOpts(t)
	opts.Agent = "claude"
	t.Setenv("ANTHROPIC_API_KEY", "sk-real")
	rt := newHeldRuntime()
	m := &Manager{eng: rt, held: true}
	args, cleanup, err := m.createArgs(context.Background(), opts, &SandboxState{}, GetTemplate("claude"))
	if err != nil {
		t.Fatal(err)
	}
	defer cleanup()
	env, err := os.ReadFile(args[slices.Index(args, "--env-file")+1])
	if err != nil {
		t.Fatal(err)
	}
	if strings.Contains(string(env)+strings.Join(args, " "), "sk-real") {
		t.Error("the real key was passed into the sandbox")
	}
	if !strings.Contains(string(env), "ANTHROPIC_API_KEY="+guard.Placeholder) || !strings.Contains(string(env), "ANTHROPIC_BASE_URL=http://127.64.0.1:8401\n") {
		t.Errorf("env: %s", env)
	}
	if keys := hostKeys(GetTemplate("claude"), []string{"ANTHROPIC_API_KEY=mine"}); len(keys) > 0 {
		t.Error("a key given with --env must be used as is")
	}
}

func TestCheckWorkspace(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	project := filepath.Join(home, "app")
	for _, d := range []string{project, filepath.Join(home, ".gocker", "x"), filepath.Join(home, ".ssh")} {
		if err := os.MkdirAll(d, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	for dir, ok := range map[string]bool{project: true, home: false, filepath.Dir(home): false, "/": false, filepath.Join(home, ".gocker"): false, filepath.Join(home, ".gocker", "x"): false, filepath.Join(home, ".ssh"): false} {
		if err := checkWorkspace(dir); (err == nil) != ok {
			t.Errorf("%s: %v", dir, err)
		}
	}
}

func TestCheckWorkspace_IgnoresCase(t *testing.T) {
	home := filepath.Join(t.TempDir(), "me")
	if err := os.MkdirAll(filepath.Join(home, ".gocker"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("HOME", home)
	other := filepath.Join(filepath.Dir(home), "ME")
	if _, err := os.Stat(other); err != nil {
		t.Skip("file system is case-sensitive")
	}
	if checkWorkspace(other) == nil {
		t.Error("the home folder was accepted in another spelling")
	}
}

func TestStateNamesDifferInMoreThanCase(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_ = SaveState(&SandboxState{Name: "foo", Workspace: "/a"})
	if _, err := os.Stat(statePath("Foo")); err != nil {
		t.Skip("file system is case-sensitive")
	}
	opts := RunOptions{Name: "Foo", Agent: "custom", Workspace: t.TempDir(), ImageOverride: "img"}
	if err := (&Manager{eng: newHeldRuntime(), held: true}).Run(context.Background(), opts); err == nil {
		t.Error("Foo took over foo's state")
	}
	if s, err := LoadState("foo"); err != nil || s.Workspace != "/a" {
		t.Errorf("foo is gone: %+v, %v", s, err)
	}
}

// Prune relies on this list to spare sandboxes.
func TestListStatesReportsUnreadable(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	_ = SaveState(&SandboxState{Name: "good"})
	_ = os.WriteFile(statePath("bad"), []byte("{"), 0o600)
	if states, err := ListStates(); err == nil || len(states) != 1 {
		t.Errorf("got %d states, %v", len(states), err)
	}
}

// The container vanished; without flags, the new one must be as locked down.
func TestHeld_RecreateKeepsPolicy(t *testing.T) {
	skipWithoutHelper(t)
	opts, rt := heldOpts(t), newHeldRuntime()
	opts.Detach, opts.AllowedHosts = true, []string{"new.com"}
	_ = SaveState(&SandboxState{Name: "s", ContainerID: "s", Workspace: opts.Workspace, NetworkPolicy: "deny", AllowedHosts: []string{"example.com"}})
	m := &Manager{eng: rt, held: true, spawn: func(*SandboxState) error { return nil }}
	if err := m.Run(context.Background(), opts); err != nil {
		t.Fatal(err)
	}
	s, err := LoadState("s")
	if err != nil || s.NetworkPolicy != "deny" || !slices.Equal(s.AllowedHosts, []string{"example.com", "new.com"}) || !slices.Contains(rt.run, "none") {
		t.Errorf("state %+v, %v, run %v", s, err, rt.run)
	}
}

func TestSeedHoldsNoSecrets(t *testing.T) {
	home := t.TempDir()
	t.Setenv("HOME", home)
	_ = os.MkdirAll(filepath.Join(home, ".claude"), 0o755)
	_ = os.WriteFile(filepath.Join(home, ".claude.json"), []byte(`{"theme":"dark","oauthAccount":{"x":"SECRET"},"mcpServers":{"a":{"env":{"T":"SECRET"}}},"projects":{"/other":{"history":["SECRET"]}}}`), 0o600)
	_ = os.WriteFile(filepath.Join(home, ".claude", "settings.json"), []byte(`{"model":"opus","hooks":{"a":"SECRET"},"apiKeyHelper":"SECRET",
		"env":{"MY_TOKEN":"SECRET","EDITOR":"vi","ANTHROPIC_CUSTOM_HEADERS":"SECRET","HTTPS_PROXY":"http://u:SECRET@p","DATABASE_URL":"SECRET","ANTHROPIC_AUTH_TOKEN":"SECRET"},
		"extraKnownMarketplaces":{"a":{"source":{"source":"url","url":"https://x.io/m.json","headers":{"Authorization":"SECRET"}}},"b":{"source":{"source":"git","url":"https://u:SECRET@x.io/r"}}}}`), 0o600)

	dir := filepath.Join(t.TempDir(), "seed")
	if err := writeSeed(dir, RunOptions{Agent: "claude", Workspace: "/ws", SyncConfig: true, SyncState: true}); err != nil {
		t.Fatal(err)
	}
	all := ""
	for _, f := range []string{".claude.json", ".claude/host-settings.json"} {
		data, err := os.ReadFile(filepath.Join(dir, f))
		if err != nil {
			t.Fatal(err)
		}
		all += string(data)
	}
	if strings.Contains(all, "SECRET") {
		t.Errorf("secret copied:\n%s", all)
	}
	for _, want := range []string{`"theme": "dark"`, `"model": "opus"`, `"EDITOR": "vi"`, `https://x.io/m.json`} {
		if !strings.Contains(all, want) {
			t.Errorf("missing %s", want)
		}
	}
	var st map[string]any
	data, _ := os.ReadFile(filepath.Join(dir, ".claude.json"))
	if json.Unmarshal(data, &st) != nil || st["hasCompletedOnboarding"] != true {
		t.Errorf("state: %s", data)
	}
}

func TestDefaultName(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	if got := DefaultName("claude", "/a/my app"); got != "claude-my-app" {
		t.Errorf("got %q", got)
	}
	_ = SaveState(&SandboxState{Name: "claude-app", Workspace: "/a/app"})
	if got := DefaultName("claude", "/a/app"); got != "claude-app" {
		t.Errorf("same folder: got %q", got)
	}
	if got := DefaultName("claude", "/b/app"); got == "claude-app" || !strings.HasPrefix(got, "claude-app-") {
		t.Errorf("other folder of the same name: got %q", got)
	}
}

// Asking for a stricter policy than the sandbox has must not pass silently.
func TestHeld_OtherPolicyIsRefused(t *testing.T) {
	opts, rt := heldOpts(t), newHeldRuntime()
	rt.status = "stopped"
	_ = SaveState(&SandboxState{Name: "s", ContainerID: "s", Workspace: opts.Workspace, NetworkPolicy: "allow", Command: []string{"x"}})
	opts.NetworkPolicy, opts.PolicySet = "deny", true
	if err := (&Manager{eng: rt, held: true}).Run(context.Background(), opts); err == nil || !strings.Contains(err.Error(), "--network-policy allow") {
		t.Errorf("got %v", err)
	}
	if len(rt.execs) > 0 {
		t.Error("the agent was started anyway")
	}
}

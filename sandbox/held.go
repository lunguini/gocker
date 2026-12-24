package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/enginevm"
	"github.com/lunguini/gocker/internal/fsutil"
	"github.com/lunguini/gocker/internal/mux"
	"github.com/lunguini/gocker/internal/termx"
	"github.com/lunguini/gocker/sandbox/guard"
)

const helper = "/gocker/vmagent" // in the VM

// checkWorkspace refuses folders that contain gocker's own state: an agent
// could then rewrite its network policy. That is the home folder and above.
func checkWorkspace(dir string) error {
	home := fsutil.HomeDir()
	if real, err := filepath.EvalSymlinks(home); err == nil {
		home = real
	}
	if real, err := filepath.EvalSymlinks(dir); err == nil {
		dir = real
	}
	own := filepath.Join(home, ".gocker")
	if dir == "/" || own == dir || strings.HasPrefix(own, dir+"/") || strings.HasPrefix(dir, own+"/") {
		return fmt.Errorf("%s contains your home folder's settings and keys; choose a project folder as workspace", dir)
	}
	return nil
}

// create makes a new sandbox and runs its agent.
func (m *Manager) create(ctx context.Context, opts RunOptions, tmpl *AgentTemplate, image string, command []string) error {
	entry, cmd, err := m.imageCommand(ctx, image)
	if err != nil {
		return err
	}
	if len(command) == 0 {
		command = cmd
	}
	command = append(entry, command...)
	if len(command) == 0 {
		return fmt.Errorf("image %s has no default command; pass --entrypoint", image)
	}

	hosts := opts.AllowedHosts
	keys := hostKeys(tmpl, opts.ExtraEnv)
	if tmpl != nil && opts.NetworkPolicy == "deny" && len(keys) == 0 {
		hosts = append(slices.Clone(hosts), tmpl.AllowedHosts...) // to sign in and work
	}
	if _, err := guard.ParseRules(hosts); err != nil {
		return err
	}
	state := &SandboxState{
		Name:          opts.Name,
		Agent:         opts.Agent,
		Workspace:     opts.Workspace,
		ContainerID:   opts.Name,
		Status:        statusStarting,
		Created:       time.Now(),
		NetworkPolicy: opts.NetworkPolicy,
		AllowedHosts:  hosts,
		Guarded:       opts.NetworkPolicy == "deny" || len(keys) > 0,
	}
	if !opts.Detach {
		state.Command = command
	}

	args, cleanup, err := m.createArgs(ctx, opts, state, tmpl)
	if err != nil {
		return err
	}
	defer cleanup()
	args = append(args, "--entrypoint", helper, image)
	if opts.Detach {
		args = append(append(args, "enter"), waitFlag(state)...)
		args = append(append(args, "--"), command...)
	} else {
		args = append(args, "hold")
	}

	if err := SaveState(state); err != nil {
		return fmt.Errorf("saving sandbox state: %w", err)
	}
	if _, stderr, err := m.eng.Exec(ctx, append([]string{"run"}, args...)...); err != nil {
		if status, serr := m.resolveStatus(ctx, opts.Name); serr == nil && status == "" {
			_ = DeleteState(opts.Name)
			_ = os.RemoveAll(filesDir(opts.Name))
		}
		return fmt.Errorf("creating the sandbox: %w: %s", err, strings.TrimSpace(string(stderr)))
	}
	if err := UpdateState(opts.Name, func(s *SandboxState) { s.Status = "running" }); err != nil {
		return err
	}
	if opts.Detach {
		if err := m.startGuard(state); err != nil {
			return err
		}
		fmt.Printf("Sandbox %q created\n", opts.Name)
		return nil
	}
	return m.session(ctx, state)
}

func waitFlag(s *SandboxState) []string {
	if s.Guarded {
		return []string{"--wait"}
	}
	return nil
}

// createArgs returns the `run` arguments up to the image.
func (m *Manager) createArgs(ctx context.Context, opts RunOptions, state *SandboxState, tmpl *AgentTemplate) (args []string, cleanup func(), err error) {
	cleanup = func() {}
	agentDir := filepath.Join(fsutil.HomeDir(), ".gocker", "engine", "agent")
	if _, err := enginevm.InstallAgent(ctx, agentDir); err != nil {
		return nil, cleanup, err
	}
	seed := filepath.Join(filesDir(opts.Name), "seed")
	if err := writeSeed(seed, opts); err != nil {
		return nil, cleanup, fmt.Errorf("copying agent config: %w", err)
	}

	memory := opts.Memory
	if memory == "" {
		memory = "4G"
	}
	args = []string{"-d", "--name", opts.Name, "-m", memory}
	if opts.CPUs > 0 {
		args = append(args, "-c", strconv.Itoa(opts.CPUs))
	}
	args = append(args,
		// The same path as on the Mac, so that paths in output, git worktrees
		// and debug info are right on both sides.
		"-v", opts.Workspace+":"+opts.Workspace, "-w", opts.Workspace,
		"-v", agentDir+":"+filepath.Dir(helper)+":ro",
		"-v", seed+":/gocker-seed:ro",
	)
	if opts.NetworkPolicy == "deny" {
		args = append(args, "--network", "none", "--dns", "127.0.0.1")
	}
	args = append(args, GenerateMountFlags(GetConfigMounts(opts.Agent, opts.ManagedSettings))...)
	if opts.SyncSession {
		args = append(args, GenerateMountFlags(SessionSyncMounts(opts.Workspace, opts.Workspace))...)
	}

	keys := hostKeys(tmpl, opts.ExtraEnv)
	var env []string
	for _, in := range guard.Injectors {
		if keys[in.Name] != "" {
			env = append(env, in.KeyEnv+"="+guard.Placeholder, in.URLEnv+"="+in.URL())
		}
	}
	env = append(env, opts.ExtraEnv...)
	if term := os.Getenv("TERM"); term != "" {
		env = append(env, "TERM="+term)
	}
	if len(env) > 0 {
		file, err := writeSecretEnvFile(env) // --env values may be secrets
		if err != nil {
			return nil, cleanup, fmt.Errorf("writing sandbox env file: %w", err)
		}
		cleanup = func() { _ = os.Remove(file) }
		args = append(args, "--env-file", file)
	}
	return args, cleanup, nil
}

// hostKeys returns the API keys of the Mac that the guard adds to requests.
// A key passed with --env is meant to be inside the sandbox.
func hostKeys(tmpl *AgentTemplate, extraEnv []string) map[string]string {
	keys := map[string]string{}
	if tmpl == nil {
		return keys
	}
	for _, in := range guard.Injectors {
		given := slices.ContainsFunc(extraEnv, func(e string) bool {
			return strings.HasPrefix(e, in.KeyEnv+"=") || strings.HasPrefix(e, in.URLEnv+"=")
		})
		if v := os.Getenv(in.KeyEnv); v != "" && !given && slices.Contains(tmpl.EnvVars, in.KeyEnv) {
			keys[in.Name] = v
		}
	}
	return keys
}

// imageCommand returns the image's entrypoint and default command, pulling
// the image if needed.
func (m *Manager) imageCommand(ctx context.Context, image string) (entry, cmd []string, err error) {
	data, _, err := m.eng.Exec(ctx, "image", "inspect", image)
	if err != nil {
		if err := m.eng.ImagePull(ctx, image, engine.ImagePullOpts{}); err != nil {
			return nil, nil, fmt.Errorf("pulling %s: %w", image, err)
		}
		if data, _, err = m.eng.Exec(ctx, "image", "inspect", image); err != nil {
			return nil, nil, fmt.Errorf("inspecting %s: %w", image, err)
		}
	}
	return parseImageCommand(data)
}

func parseImageCommand(inspect []byte) (entry, cmd []string, err error) {
	var images []struct {
		Variants []struct {
			Platform struct{ OS, Architecture string }
			Config   struct {
				Config struct{ Entrypoint, Cmd []string }
			}
		}
	}
	if err := json.Unmarshal(inspect, &images); err != nil {
		return nil, nil, fmt.Errorf("reading the image's configuration: %w", err)
	}
	for _, img := range images {
		for _, v := range img.Variants {
			if v.Platform.OS == "linux" && v.Platform.Architecture == "arm64" {
				return v.Config.Config.Entrypoint, v.Config.Config.Cmd, nil
			}
		}
	}
	return nil, nil, errors.New("the image has no linux/arm64 variant")
}

// session runs the agent in a running sandbox and stops the sandbox when the
// last session ends, which frees its memory.
func (m *Manager) session(ctx context.Context, state *SandboxState) error {
	if err := m.startGuard(state); err != nil {
		return err
	}
	end, err := beginSession(state.Name)
	if err != nil {
		return err
	}
	command := append([]string{helper, "enter"}, waitFlag(state)...)
	command = append(append(command, "--"), state.Command...)
	runErr := m.eng.ContainerExec(ctx, state.ContainerID, engine.ExecOptions{Interactive: true, TTY: termx.StdinIsTTY()}, command)
	if end() {
		if err := m.Stop(context.WithoutCancel(ctx), state.Name); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: stopping the sandbox: %v\n", err)
		}
	}
	fmt.Fprintf(os.Stderr, "Sandbox %q was kept. Run the same command to continue, or 'gocker sandbox rm %s' to delete it.\n", state.Name, state.Name)
	return runErr
}

// beginSession counts sessions with a shared file lock, which the system
// releases even if gocker is killed. end reports whether it was the last.
func beginSession(name string) (end func() bool, err error) {
	if err := os.MkdirAll(filesDir(name), 0o700); err != nil {
		return nil, err
	}
	f, err := os.OpenFile(filepath.Join(filesDir(name), "sessions.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_SH); err != nil {
		_ = f.Close()
		return nil, err
	}
	return func() bool {
		defer func() { _ = f.Close() }()
		return syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) == nil
	}, nil
}

func networkLog(name string) string { return filepath.Join(filesDir(name), "network.log") }

// startGuard makes sure a guarded sandbox has its guard process. A second one
// notices the first and exits.
func (m *Manager) startGuard(state *SandboxState) error {
	if !state.Guarded {
		return nil
	}
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filesDir(state.Name), 0o700); err != nil {
		return err
	}
	out, err := os.OpenFile(networkLog(state.Name), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = out.Close() }()
	proc, err := os.StartProcess(exe, []string{exe, "sandbox", "guard", state.Name}, &os.ProcAttr{
		Dir:   "/",
		Env:   os.Environ(),
		Files: []*os.File{nil, out, out},
		Sys:   &syscall.SysProcAttr{Setsid: true},
	})
	if err != nil {
		return fmt.Errorf("starting the sandbox's network guard: %w", err)
	}
	return proc.Release()
}

// Guard serves the network of a sandbox until it stops. It is what the
// process started by startGuard runs.
func (m *Manager) Guard(ctx context.Context, name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	state, err := LoadState(name)
	if err != nil {
		return fmt.Errorf("sandbox %q not found", name)
	}
	lock, err := os.OpenFile(filepath.Join(filesDir(name), "guard.lock"), os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = lock.Close() }()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
		return nil // already guarded
	}

	logf := func(format string, args ...any) {
		fmt.Printf(time.Now().Format("2006-01-02 15:04:05 ")+format+"\n", args...)
	}
	current := func() []string {
		if s, err := LoadState(name); err == nil && s.NetworkPolicy == "deny" {
			return s.AllowedHosts
		}
		return nil
	}
	g := &guard.Guard{
		Keys: hostKeys(GetTemplate(state.Agent), nil),
		Log:  logf,
		Rules: func() []guard.Rule {
			rules, _ := guard.ParseRules(current()) // validated when saved
			return rules
		},
	}
	command := []string{"exec", "-i", "-u", "0", state.ContainerID, helper, "guard"}
	if state.NetworkPolicy == "deny" {
		command = append(command, "--dns")
	}
	var inject []string
	for _, in := range guard.Injectors {
		if g.Keys[in.Name] != "" {
			inject = append(inject, fmt.Sprintf("%d=%s", in.Port, in.Name))
		}
	}
	if len(inject) > 0 {
		command = append(command, "--inject", strings.Join(inject, ","))
	}

	failures := 0
	for ctx.Err() == nil {
		hosts := current()
		dialCtx, cancel := context.WithTimeout(ctx, 20*time.Second)
		sess, err := mux.Start(dialCtx, exec.Command(m.eng.BinaryPath(), command...), g.Handle, logf)
		cancel()
		if err == nil {
			failures = 0
			watchSession(ctx, sess, func() bool { return !slices.Equal(hosts, current()) })
		}
		status, serr := m.resolveStatus(ctx, state.ContainerID)
		if serr == nil && status != "running" {
			return nil
		}
		if err != nil {
			if failures++; failures > 20 {
				return fmt.Errorf("cannot reach the sandbox: %w", err)
			}
			time.Sleep(500 * time.Millisecond)
		}
	}
	return ctx.Err()
}

// watchSession returns when the session ended. It ends it itself when the
// allowlist has changed, as the VM side opens its listeners per name once.
func watchSession(ctx context.Context, sess *mux.Session, changed func() bool) {
	defer func() { _ = sess.Close() }()
	tick := time.NewTicker(time.Second)
	defer tick.Stop()
	for {
		select {
		case <-ctx.Done():
			return
		case <-sess.Done():
			return
		case <-tick.C:
			if changed() {
				return
			}
		}
	}
}

// Allow adds hosts to a sandbox's allowlist. A running sandbox follows within
// a second or two.
func (m *Manager) Allow(name string, hosts []string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	if _, err := guard.ParseRules(hosts); err != nil {
		return err
	}
	state, err := LoadState(name)
	if err != nil {
		return fmt.Errorf("sandbox %q not found", name)
	}
	if state.NetworkPolicy != "deny" {
		return fmt.Errorf("sandbox %q has unrestricted network access; create it with --network-policy deny to control it", name)
	}
	return UpdateState(name, func(s *SandboxState) {
		for _, h := range hosts {
			if !slices.Contains(s.AllowedHosts, h) {
				s.AllowedHosts = append(s.AllowedHosts, h)
			}
		}
	})
}

// applyNetworkOptions handles network options given for an existing sandbox.
// The policy is fixed at creation; ignoring another one would leave the user
// with less protection than asked for.
func (m *Manager) applyNetworkOptions(s *SandboxState, opts RunOptions) error {
	have := s.NetworkPolicy
	if have == "" {
		have = "allow"
	}
	if opts.PolicySet && opts.NetworkPolicy != have {
		return fmt.Errorf("sandbox %q was created with --network-policy %s; remove it with 'gocker sandbox rm %s' or pass --name for a second one", s.Name, have, s.Name)
	}
	if len(opts.AllowedHosts) == 0 {
		return nil
	}
	return m.Allow(s.Name, opts.AllowedHosts)
}

// NetworkLog returns what the guard allowed and denied.
func (m *Manager) NetworkLog(name string) (string, error) {
	if err := ValidateName(name); err != nil {
		return "", err
	}
	if _, err := LoadState(name); err != nil {
		return "", fmt.Errorf("sandbox %q not found", name)
	}
	data, err := os.ReadFile(networkLog(name))
	if errors.Is(err, os.ErrNotExist) {
		return "", nil
	}
	return string(data), err
}

package sandbox

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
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

// private folders in the home folder, which no agent should be given. With
// ~/.gocker it could rewrite its own network policy.
var private = []string{".gocker", ".ssh", ".gnupg", ".aws", ".azure", ".kube", ".docker", ".claude", ".config/gcloud", ".config/gh", "Library"}

// checkWorkspace refuses private folders, what is in them and what contains
// them, such as the home folder. It compares files, not names: the Mac's file
// system ignores case.
func checkWorkspace(dir string) error {
	home := fsutil.HomeDir()
	for _, p := range append([]string{""}, private...) {
		p = filepath.Join(home, p)
		if contains(dir, p) || (p != home && contains(p, dir)) {
			return fmt.Errorf("a sandbox with %s as workspace could read or change %s; choose a project folder", dir, p)
		}
	}
	return nil
}

// contains reports whether path is dir or lies in it.
func contains(dir, path string) bool {
	d, err := os.Stat(dir)
	if err != nil {
		return false
	}
	if real, err := filepath.EvalSymlinks(path); err == nil {
		path = real
	}
	for {
		if p, err := os.Stat(path); err == nil && os.SameFile(d, p) {
			return true
		}
		parent := filepath.Dir(path)
		if parent == path {
			return false
		}
		path = parent
	}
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
	for name := range keys {
		state.Injected = append(state.Injected, name)
	}
	// A detached command runs as the main process. An agent would find no
	// terminal there and give up, so it waits for somebody to connect.
	asMain := opts.Detach && opts.EntryOverride != ""
	if !asMain {
		state.Command = command
	}

	args, cleanup, err := m.createArgs(ctx, opts, state, tmpl)
	if err != nil {
		return err
	}
	defer cleanup()
	args = append(args, "--entrypoint", helper, image)
	if asMain {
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
	switch {
	case asMain:
		if err := m.startGuard(state); err != nil {
			return err
		}
		fmt.Printf("Sandbox %q created\n", opts.Name)
		return nil
	case opts.Detach:
		return m.background(ctx, state)
	}
	return m.session(ctx, state)
}

// background leaves a sandbox running with nobody connected to it.
func (m *Manager) background(ctx context.Context, state *SandboxState) error {
	warnMissingKeys(state)
	err := m.inSession(ctx, state, func(context.Context) error {
		return UpdateState(state.Name, func(s *SandboxState) { s.Background = true })
	})
	if err == nil {
		fmt.Printf("Sandbox %q is running. Start its agent with the same command without --detach.\n", state.Name)
	}
	return err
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

// session runs the agent.
func (m *Manager) session(ctx context.Context, state *SandboxState) error {
	return m.inSession(ctx, state, func(ctx context.Context) error {
		warnMissingKeys(state)
		command := append(m.enter(state), state.Command...)
		defer fmt.Fprintf(os.Stderr, "Sandbox %q was kept. Run the same command to continue, or 'gocker sandbox rm %s' to delete it.\n", state.Name, state.Name)
		return m.eng.ContainerExec(ctx, state.ContainerID, engine.ExecOptions{Interactive: true, TTY: termx.StdinIsTTY()}, command)
	})
}

// inSession calls run with the sandbox up. It starts the sandbox if necessary
// and stops it when the last session ends, which frees its memory.
func (m *Manager) inSession(ctx context.Context, state *SandboxState, run func(context.Context) error) error {
	end, err := beginSession(state.Name)
	if err != nil {
		return err
	}
	// Ctrl-C is for the command, which receives it too. gocker itself must
	// live on to stop the VM.
	ctrlC := make(chan os.Signal, 1)
	signal.Notify(ctrlC, os.Interrupt)
	defer signal.Stop(ctrlC)
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGHUP)
	defer cancel()
	// Nobody can stop it from here on.
	err = m.ensureRunning(ctx, state)
	if err == nil {
		err = run(ctx)
	}
	stopErr := end(func() error {
		now, err := LoadState(state.Name)
		if err != nil || len(now.Command) == 0 || now.Background {
			return nil // removed meanwhile, or not ours to stop
		}
		return m.Stop(context.WithoutCancel(ctx), state.Name)
	})
	if stopErr != nil && !errors.Is(stopErr, engine.ErrNotFound) {
		fmt.Fprintf(os.Stderr, "Warning: stopping the sandbox: %v\n", stopErr)
	}
	return err
}

func (m *Manager) ensureRunning(ctx context.Context, state *SandboxState) error {
	status, err := m.resolveStatus(ctx, state.ContainerID)
	switch {
	case err != nil:
		return err
	case status == "":
		return fmt.Errorf("the VM of sandbox %q is gone; 'gocker sandbox run' creates it again", state.Name)
	case status != "running" && len(state.Command) == 0:
		return fmt.Errorf("sandbox %q is not running", state.Name) // starting it would run its command again
	case status != "running":
		if err := m.eng.ContainerStart(ctx, state.ContainerID); err != nil {
			return fmt.Errorf("starting the sandbox: %w", err)
		}
		_ = UpdateState(state.Name, func(s *SandboxState) { s.Status = "running" })
	}
	return m.startGuard(state)
}

// enter is the prefix of commands run in a sandbox. It sets up the agent's
// config and waits for the guard's network.
func (m *Manager) enter(state *SandboxState) []string {
	return append(append([]string{helper, "enter"}, waitFlag(state)...), "--")
}

func warnMissingKeys(state *SandboxState) {
	for _, name := range missingKeys(state) {
		fmt.Fprintf(os.Stderr, "Warning: %s is not set, so the agent cannot use the %s API. It was set when the sandbox was created.\n", keyEnv(name), name)
	}
}

func keyEnv(injector string) string {
	for _, in := range guard.Injectors {
		if in.Name == injector {
			return in.KeyEnv
		}
	}
	return ""
}

func missingKeys(s *SandboxState) (names []string) {
	for _, n := range s.Injected {
		if os.Getenv(keyEnv(n)) == "" {
			names = append(names, n)
		}
	}
	return names
}

// beginSession counts sessions with a shared file lock, which the system
// releases even if gocker is killed. end runs last if no other session is
// left; new ones wait until it is done.
func beginSession(name string) (end func(last func() error) error, err error) {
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
	return func(last func() error) error {
		defer func() { _ = f.Close() }()
		if syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil {
			return nil
		}
		return last()
	}, nil
}

func networkLog(name string) string { return filepath.Join(filesDir(name), "network.log") }

// startGuard makes sure a guarded sandbox has its guard process. A second one
// notices the first and exits.
func (m *Manager) startGuard(state *SandboxState) error {
	if !state.Guarded {
		return nil
	}
	replaceGuardWithoutKeys(state)
	return m.spawn(state)
}

// guardInfo is what a guard writes into its lock file.
type guardInfo struct {
	PID  int      `json:"pid"`
	Keys []string `json:"keys"`
}

// replaceGuardWithoutKeys ends a guard that was started from a shell without
// an API key that this one has. The new guard takes over the connection.
func replaceGuardWithoutKeys(state *SandboxState) {
	lock, err := os.Open(filepath.Join(filesDir(state.Name), "guard.lock"))
	if err != nil {
		return
	}
	defer func() { _ = lock.Close() }()
	if syscall.Flock(int(lock.Fd()), syscall.LOCK_SH|syscall.LOCK_NB) == nil {
		return // no guard; closing the file unlocks it
	}
	var info guardInfo
	if json.NewDecoder(lock).Decode(&info) != nil || info.PID <= 1 {
		return
	}
	missing := func(name string) bool { return os.Getenv(keyEnv(name)) != "" && !slices.Contains(info.Keys, name) }
	if !slices.ContainsFunc(state.Injected, missing) {
		return
	}
	// The number could belong to another process by now.
	command, err := exec.Command("ps", "-o", "command=", "-p", strconv.Itoa(info.PID)).Output()
	if err == nil && strings.HasSuffix(strings.TrimSpace(string(command)), " sandbox guard "+state.Name) {
		_ = syscall.Kill(info.PID, syscall.SIGTERM)
	}
}

func spawnGuard(state *SandboxState) error {
	exe, err := os.Executable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filesDir(state.Name), 0o700); err != nil {
		return err
	}
	// Only for a crash of the guard itself; it opens the network log.
	out, err := os.Create(filepath.Join(filesDir(state.Name), "guard.err"))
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
	// A guard whose sandbox was just stopped takes a moment to leave.
	for try := 0; syscall.Flock(int(lock.Fd()), syscall.LOCK_EX|syscall.LOCK_NB) != nil; try++ {
		if try == 30 {
			return nil // already guarded
		}
		time.Sleep(100 * time.Millisecond)
	}
	info := guardInfo{PID: os.Getpid()}
	for _, in := range state.Injected {
		if os.Getenv(keyEnv(in)) != "" {
			info.Keys = append(info.Keys, in)
		}
	}
	if err := lock.Truncate(0); err != nil {
		return err
	}
	if err := json.NewEncoder(lock).Encode(info); err != nil {
		return err
	}
	log, err := guard.OpenLog(networkLog(name))
	if err != nil {
		return err
	}
	fromVM := func(format string, args ...any) { log.Printf("VM: %s", guard.Clean(fmt.Sprintf(format, args...))) }
	current := func() []string {
		if s, err := LoadState(name); err == nil && s.NetworkPolicy == "deny" {
			return s.AllowedHosts
		}
		return nil
	}
	g := &guard.Guard{
		Keys: map[string]string{},
		Log:  log.Printf,
		Rules: func() []guard.Rule {
			rules, _ := guard.ParseRules(current()) // validated when saved
			return rules
		},
	}
	for _, name := range state.Injected {
		g.Keys[name] = os.Getenv(keyEnv(name))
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
		sess, err := mux.Start(dialCtx, exec.Command(m.eng.BinaryPath(), command...), g.Handle, fromVM)
		cancel()
		if err == nil {
			began := time.Now()
			watchSession(ctx, sess, func() bool { return !slices.Equal(hosts, current()) })
			if time.Since(began) > 10*time.Second || !slices.Equal(hosts, current()) {
				failures = 0
				continue // to the next link, or to find the sandbox stopped
			}
			err = errors.New("the link ended early")
		}
		status, serr := m.resolveStatus(ctx, state.ContainerID)
		if serr == nil && status != "running" {
			return nil
		}
		if err != nil {
			if failures++; failures > 20 {
				log.Printf("giving up, the sandbox has no network: %s", guard.Clean(err.Error()))
				return err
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
	have := s.policy()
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

func (s *SandboxState) policy() string {
	if s.NetworkPolicy == "" {
		return "allow"
	}
	return s.NetworkPolicy
}

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"slices"
	"strings"
	"syscall"
	"time"

	"golang.org/x/term"

	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/enginevm"
	"github.com/lunguini/gocker/internal/fsutil"
)

func socketPath() string { return filepath.Join(gockerDir(), "gocker.sock") }

// engineSpec turns the user's config into a VM spec.
func engineSpec(cfg *config.Config) enginevm.Spec {
	return enginevm.Spec{
		Profile:    cfg.SharedVM.Profile,
		Image:      cfg.SharedVM.EngineImage,
		CPUs:       cfg.SharedVM.CPUs,
		Memory:     cfg.SharedVM.NormalizedMemory(),
		Shares:     sharedDirs(cfg.SharedVM.EffectiveWorkspaceDirs()),
		PublishAll: cfg.SharedVM.Publish == "all",
		Dir:        filepath.Join(gockerDir(), "engine"),
		ConfigFile: filepath.Join(gockerDir(), "daemon.json"),
	}
}

// sharedDirs adds the Mac's temporary directories, which tools like to bind
// mount, and drops missing and nested entries.
func sharedDirs(dirs []string) (out []string) {
	dirs = append(slices.Clone(dirs), "/private/tmp", "/private/var/folders")
	for i, d := range dirs {
		d = filepath.Clean(d)
		if real, err := filepath.EvalSymlinks(d); err == nil && strings.HasPrefix(real, "/private/") {
			d = real // /tmp and friends; the VM has the short names as aliases
		}
		dirs[i] = d
	}
	slices.Sort(dirs)
	for _, d := range slices.Compact(dirs) {
		if st, err := os.Stat(d); err != nil || !st.IsDir() {
			continue
		}
		if n := len(out); n > 0 && strings.HasPrefix(d, out[n-1]+"/") {
			continue
		}
		out = append(out, d)
	}
	return out
}

func newEngineVM(cfg *config.Config, rt engine.Runtime) *enginevm.VM {
	return enginevm.NewVM(rt, engineSpec(cfg), os.Stderr)
}

// ensureDocker makes sure the daemon runs and Docker Engine is ready,
// reporting progress only when it takes noticeable time.
func ensureDocker(ctx context.Context, version string) error {
	st, err := enginevm.QueryStatus(ctx, socketPath())
	if err != nil || st.Version != version {
		if err := startDaemonOnce(ctx, version); err != nil {
			return err
		}
	}
	st, err = enginevm.RequestStart(ctx, socketPath())
	for began, shown := time.Now(), ""; ; {
		switch {
		case err != nil:
			return fmt.Errorf("the gocker daemon stopped unexpectedly, see %s: %w", daemonLogPath(), err)
		case st.Phase == enginevm.PhaseReady:
			return nil
		case st.Phase == enginevm.PhaseFailed:
			return errors.New(st.Detail)
		}
		if st.Detail != shown && time.Since(began) > 700*time.Millisecond {
			shown = st.Detail
			fmt.Fprintln(os.Stderr, st.Detail+"...")
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(100 * time.Millisecond):
		}
		if st, err = enginevm.QueryStatus(ctx, socketPath()); err == nil && st.Phase == enginevm.PhaseIdle {
			st, err = enginevm.RequestStart(ctx, socketPath()) // it went down again
		}
	}
}

// startDaemonOnce starts the daemon, or replaces one of another version. The
// VM and its containers are not affected. Parallel commands start only one.
func startDaemonOnce(ctx context.Context, version string) error {
	return fsutil.WithLock(filepath.Join(gockerDir(), "daemon-start.lock"), func() error {
		st, err := enginevm.QueryStatus(ctx, socketPath())
		if err == nil && st.Version == version {
			return nil
		}
		if pid, ok := readDaemonPID(daemonPIDPath()); ok && daemonProcessAlive(pid) && daemonProcessLooksLikeGocker(pid) {
			if err := stopDaemonProcess(pid); err != nil {
				return err
			}
		}
		if err := spawnDaemon(socketPath()); err != nil {
			return err
		}
		for range 100 {
			if _, err := enginevm.QueryStatus(ctx, socketPath()); err == nil {
				return nil
			}
			select {
			case <-ctx.Done():
				return ctx.Err()
			case <-time.After(50 * time.Millisecond):
			}
		}
		return fmt.Errorf("the gocker daemon did not start, see %s", daemonLogPath())
	})
}

// ownCommands are handled by gocker itself; everything else is Docker's.
var ownCommands = []string{"ai", "daemon", "doctor", "sandbox", "setup"}

// Passthrough runs a Docker command with the docker CLI if this Mac is
// configured to use Docker Engine. handled is false for gocker's own commands.
func Passthrough(ctx context.Context, version string, argv []string) (handled bool, err error) {
	args, isolation := splitGlobalFlags(argv)
	if len(args) == 0 || slices.Contains(ownCommands, args[0]) {
		return false, nil
	}
	switch args[0] {
	case "help", "-h", "--help", "-v", "--version", "--generate-shell-completion":
		return false, nil
	}
	cfg := config.Load()
	if !cfg.UsesDockerEngine(cfg.IsolationFor("", isolation)) {
		return false, nil
	}
	if !slices.Contains([]string{"context", "completion"}, args[0]) {
		if err := ensureDocker(ctx, version); err != nil {
			return true, err
		}
	}
	return true, runDockerCLI(ctx, cfg, args)
}

// splitGlobalFlags removes gocker's own flags in front of the command.
func splitGlobalFlags(argv []string) (args []string, isolation string) {
	for len(argv) > 0 {
		switch name, val, eq := strings.Cut(argv[0], "="); {
		case name == "--debug":
			argv = argv[1:]
		case name == "--isolation" && eq:
			isolation, argv = val, argv[1:]
		case name == "--isolation" && len(argv) > 1:
			isolation, argv = argv[1], argv[2:]
		default:
			return argv, isolation
		}
	}
	return argv, isolation
}

// runDockerCLI replaces this process by the docker CLI, so that signals,
// terminal handling and exit codes are exactly Docker's. Without one on this
// Mac it uses the copy in the VM.
func runDockerCLI(ctx context.Context, cfg *config.Config, args []string) error {
	if bin := hostDockerCLI(); bin != "" && hostHasPlugin(ctx, bin, args[0]) {
		env := append(withoutEnv(os.Environ(), "DOCKER_HOST", "DOCKER_CONTEXT", "DOCKER_TLS_VERIFY", "DOCKER_CERT_PATH"), "DOCKER_HOST=unix://"+socketPath())
		return syscall.Exec(bin, append([]string{"docker"}, args...), env)
	}
	rt, err := engine.DetectRuntime(cfg.RuntimeBinary())
	if err != nil {
		return err
	}
	cwd, err := os.Getwd()
	if err != nil {
		return err
	}
	cwd, err = filepath.EvalSymlinks(cwd)
	if err != nil {
		return err
	}
	spec := engineSpec(cfg)
	argv := []string{"container", "exec", "-i"}
	if term.IsTerminal(int(os.Stdin.Fd())) && term.IsTerminal(int(os.Stdout.Fd())) {
		argv = append(argv, "-t")
	}
	if slices.ContainsFunc(spec.Shares, func(d string) bool { return cwd == d || strings.HasPrefix(cwd, d+"/") }) {
		argv = append(argv, "-w", cwd)
	}
	// By name only: values, which may be secret, stay out of the arguments.
	for _, e := range os.Environ() {
		if name, _, _ := strings.Cut(e, "="); forwardedToVM(name) {
			argv = append(argv, "-e", name)
		}
	}
	argv = append(argv,
		"-e", "DOCKER_HOST=unix:///run/gocker/docker.sock", // gocker's own, for ports and the like
		"-e", "DOCKER_CONFIG=/var/lib/docker/gocker-cli", // logins are kept with the data
		spec.Name(), "docker")
	return syscall.Exec(rt.BinaryPath(), append(argv, args...), os.Environ())
}

// forwardedToVM reports whether a variable makes sense for the docker CLI in
// the VM. Compose files may refer to any the user has set.
func forwardedToVM(name string) bool {
	if name == "" || strings.HasPrefix(name, "DOCKER_") || strings.HasPrefix(name, "SSH_") || strings.HasPrefix(name, "XPC_") || strings.HasPrefix(name, "__") {
		return false
	}
	return !slices.Contains([]string{"PATH", "HOME", "PWD", "OLDPWD", "SHELL", "TMPDIR", "USER", "LOGNAME", "SHLVL", "_"}, name)
}

// hostDockerCLI finds a docker CLI that is not gocker under another name.
func hostDockerCLI() string {
	self, _ := os.Executable()
	own, _ := os.Stat(self)
	for _, dir := range filepath.SplitList(os.Getenv("PATH")) {
		path := filepath.Join(dir, "docker")
		st, err := os.Stat(path)
		if err != nil || st.IsDir() || st.Mode()&0o111 == 0 || os.SameFile(st, own) {
			continue
		}
		if resolved, err := filepath.EvalSymlinks(path); err == nil && filepath.Base(resolved) == "gocker" {
			continue
		}
		return path
	}
	return ""
}

// hostHasPlugin reports whether the docker CLI can run a command that is a
// plugin. Homebrew's docker formula, for one, comes without compose.
func hostHasPlugin(ctx context.Context, bin, command string) bool {
	if command != "compose" && command != "buildx" {
		return true
	}
	return exec.CommandContext(ctx, bin, command, "version").Run() == nil
}

func withoutEnv(env []string, names ...string) []string {
	return slices.DeleteFunc(slices.Clone(env), func(e string) bool {
		name, _, _ := strings.Cut(e, "=")
		return slices.Contains(names, name)
	})
}

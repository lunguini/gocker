package sandbox

import (
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strings"
	"time"

	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/internal/jsonx"
	"github.com/lunguini/gocker/internal/termx"
)

// validSandboxName matches safe sandbox names: no path separators or
// traversal sequences, so a hostile --name can't escape ~/.gocker/sandboxes/
// when building state file paths.
var validSandboxName = regexp.MustCompile(`^[a-zA-Z0-9._-]+$`)

// ValidateName rejects sandbox names that could escape the sandbox state
// directory (e.g. "../../foo") when used to build a state file path.
func ValidateName(name string) error {
	if name == "" {
		return fmt.Errorf("sandbox name must not be empty")
	}
	if !validSandboxName.MatchString(name) || name == "." || name == ".." {
		return fmt.Errorf("invalid sandbox name %q: only letters, digits, '.', '_', and '-' are allowed", name)
	}
	return nil
}

type Manager struct {
	eng engine.Runtime
	// held sandboxes keep running between agent sessions and can be guarded.
	// That needs the helper program for Apple's VMs.
	held bool
	// spawn starts a guard process; tests replace it.
	spawn func(*SandboxState) error
}

type RunOptions struct {
	Name            string
	Agent           string
	Workspace       string
	NetworkPolicy   string
	AllowedHosts    []string
	ExtraEnv        []string
	ImageOverride   string
	EntryOverride   string
	Detach          bool
	SyncConfig      bool
	SyncState       bool
	SyncSession     bool
	ManagedSettings bool
	Memory          string
	CPUs            int
	PolicySet       bool // NetworkPolicy was given explicitly
}

func NewManager(eng engine.Runtime) *Manager {
	return &Manager{eng: eng, held: runtime.GOOS == "darwin", spawn: spawnGuard}
}

func (m *Manager) Run(ctx context.Context, opts RunOptions) error {
	if err := ValidateName(opts.Name); err != nil {
		return err
	}

	status, err := m.resolveStatus(ctx, opts.Name)
	if err != nil {
		return err
	}

	if err := checkWorkspace(opts.Workspace); err != nil {
		return err
	}

	existing, loadErr := LoadState(opts.Name)
	if loadErr == nil {
		if existing.Workspace != opts.Workspace {
			return fmt.Errorf("sandbox %q already exists for another workspace (%s); pass --name to create a second one", opts.Name, existing.Workspace)
		}
		if err := m.applyNetworkOptions(existing, opts); err != nil {
			return err
		}
		if existing, err = LoadState(opts.Name); err != nil { // with new hosts
			return err
		}
		if len(existing.Command) > 0 && (status == "running" || status == "stopped") {
			if opts.Detach {
				return m.background(ctx, existing)
			}
			return m.session(ctx, existing)
		}
		switch status {
		case "running":
			if opts.Detach {
				fmt.Printf("Sandbox %q is already running\n", opts.Name)
				return nil
			}
			fmt.Printf("Sandbox %q is already running, reattaching...\n", opts.Name)
			return m.Attach(ctx, opts.Name)
		case "stopped", "exited", "created": // Apple says stopped, nerdctl the others
			fmt.Printf("Sandbox %q exists but is stopped, starting...\n", opts.Name)
			if err := m.eng.ContainerStart(ctx, existing.ContainerID); err != nil {
				return fmt.Errorf("starting sandbox container: %w", err)
			}
			_ = UpdateState(opts.Name, func(s *SandboxState) { s.Status = "running" })
			if err := m.startGuard(existing); err != nil {
				return err
			}
			if !opts.Detach {
				return m.Attach(ctx, opts.Name)
			}
			return nil
		case "":
			if existing.Status == statusStarting && time.Since(existing.Created) < startGrace {
				return fmt.Errorf("sandbox %q is being created by another gocker process; try again in a moment", opts.Name)
			}
			fmt.Printf("Sandbox %q has stale state, recreating...\n", opts.Name)
			// Never recreate it with less protection than it had.
			opts.NetworkPolicy = existing.policy()
			opts.AllowedHosts = existing.AllowedHosts
			if err := DeleteState(opts.Name); err != nil {
				return err
			}
		default:
			return fmt.Errorf("sandbox %q is %s; try again in a moment", opts.Name, status)
		}
	} else if !errors.Is(loadErr, os.ErrNotExist) {
		return loadErr
	} else if status != "" {
		// State is saved before the container is created, so a container
		// without state is not one of ours. Never delete it.
		return fmt.Errorf("a container named %q already exists and is not a gocker sandbox; pass a different --name or remove it with 'gocker rm %s'", opts.Name, opts.Name)
	}

	// Get template and ensure image exists
	tmpl := GetTemplate(opts.Agent)
	image := opts.ImageOverride
	var entryCmd []string

	if tmpl != nil {
		if image == "" {
			image = tmpl.Image
		}
		entryCmd = tmpl.EntryCmd
	} else if opts.Agent != "custom" {
		return fmt.Errorf("unknown agent %q (available: claude, codex, gemini, custom)", opts.Agent)
	}

	if image == "" {
		return fmt.Errorf("--image is required for custom agent")
	}

	if opts.EntryOverride != "" {
		entryCmd = strings.Fields(opts.EntryOverride)
	}

	if m.held {
		return m.create(ctx, opts, tmpl, image, entryCmd)
	}
	if opts.NetworkPolicy == "deny" {
		return errors.New("--network-policy deny is only available on macOS")
	}

	// Build run args
	var args []string
	if !opts.Detach {
		args = append(args, "-i")
		if termx.StdinIsTTY() {
			args = append(args, "-t")
		}
	}
	if opts.Detach {
		args = append(args, "-d")
	}
	args = append(args, "--name", opts.Name)
	args = append(args, "-m", "4G")
	args = append(args, "-v", opts.Workspace+":/workspace")
	args = append(args, "-w", "/workspace")

	// Always forward TERM so TUI apps render correctly. Not a secret, so a
	// plain -e is fine — it's argv either way and TERM values aren't
	// sensitive.
	if term := os.Getenv("TERM"); term != "" {
		args = append(args, "-e", "TERM="+term)
	}

	// Required env vars from host (e.g. ANTHROPIC_API_KEY) and user-supplied
	// --env values often carry secrets. Apple's `container run --env-file`
	// reads a KEY=VALUE file instead of putting them on argv, where they'd
	// otherwise be visible to every local process via `ps aux` for the
	// lifetime of this command (C7b). Write them to a 0600 temp file instead.
	var secretEnvLines []string
	if tmpl != nil {
		for _, envName := range tmpl.EnvVars {
			if val := os.Getenv(envName); val != "" {
				secretEnvLines = append(secretEnvLines, envName+"="+val)
			}
		}
	}
	secretEnvLines = append(secretEnvLines, opts.ExtraEnv...)

	if len(secretEnvLines) > 0 {
		envFile, err := writeSecretEnvFile(secretEnvLines)
		if err != nil {
			return fmt.Errorf("writing sandbox env file: %w", err)
		}
		defer func() { _ = os.Remove(envFile) }()
		args = append(args, "--env-file", envFile)
	}

	// Config sync mounts
	args = append(args, GenerateMountFlags(GetConfigMounts(opts.Agent, opts.ManagedSettings))...)
	seedDir := filepath.Join(filesDir(opts.Name), "seed")
	if err := writeSeed(seedDir, opts); err != nil {
		return fmt.Errorf("copying agent config: %w", err)
	}
	seeds, err := seedMounts(seedDir)
	if err != nil {
		return err
	}
	args = append(args, GenerateMountFlags(seeds)...)

	// Session sync — mount host session dir so /resume works across host and sandbox
	if opts.SyncSession {
		sessionMounts := SessionSyncMounts(opts.Workspace, "/workspace")
		args = append(args, GenerateMountFlags(sessionMounts)...)
	}

	// Image and entry command
	args = append(args, image)
	args = append(args, entryCmd...)

	// Save state before running: an interactive run only returns when the
	// agent exits, and until then a second `sandbox run` must be able to see
	// that this sandbox exists.
	state := &SandboxState{
		Name:          opts.Name,
		Agent:         opts.Agent,
		Workspace:     opts.Workspace,
		ContainerID:   opts.Name, // Use name as ID for now
		Status:        statusStarting,
		Created:       time.Now(),
		NetworkPolicy: opts.NetworkPolicy,
		AllowedHosts:  opts.AllowedHosts,
	}
	if err := SaveState(state); err != nil {
		return fmt.Errorf("saving sandbox state: %w", err)
	}

	interactive := !opts.Detach && termx.StdinIsTTY()
	runErr := m.eng.ContainerRun(ctx, args, interactive)

	after, statusErr := m.resolveStatus(ctx, opts.Name)
	if statusErr != nil {
		after = "unknown"
	}
	if after == "" {
		// Nothing was created (e.g. the image could not be pulled).
		_ = DeleteState(opts.Name)
		if runErr != nil {
			return fmt.Errorf("running sandbox container: %w", runErr)
		}
		return fmt.Errorf("sandbox %q disappeared right after it was created", opts.Name)
	}
	state.Status = after
	_ = SaveState(state)

	if runErr != nil {
		// The agent ended with an error or was interrupted. Keep the sandbox:
		// it may hold work outside the mounted workspace.
		fmt.Fprintf(os.Stderr, "Sandbox %q was kept. Run the same command to resume it, or 'gocker sandbox rm %s' to delete it.\n", opts.Name, opts.Name)
		return runErr
	}
	fmt.Printf("Sandbox %q created\n", opts.Name)
	return nil
}

// statusStarting is the saved status while the container is being created.
const statusStarting = "starting"

// startGrace bounds how long a "starting" state without a container is taken
// to mean "in progress" (images are pulled in that window) and not "crashed".
const startGrace = 10 * time.Minute

// resolveStatus returns the container's status, or "" if it verifiably does
// not exist. A failed inspect is an error, so that callers never mistake a
// live sandbox for a missing one.
func (m *Manager) resolveStatus(ctx context.Context, name string) (string, error) {
	data, err := m.eng.ContainerInspect(ctx, name)
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return "", nil
		}
		return "", fmt.Errorf("checking sandbox %q: %w", name, err)
	}
	switch strings.TrimSpace(string(data)) {
	case "", "[]", "null":
		return "", nil
	}
	if status := jsonx.InspectStatus(data); status != "" {
		return strings.ToLower(status), nil
	}
	return "unknown", nil
}

// writeSecretEnvFile writes KEY=VALUE lines to a 0600 temp file for
// `container run --env-file`, keeping secrets off argv (ps aux visibility).
// Callers are responsible for removing the returned path once the backend
// CLI has read it (it's read synchronously during `container run`, so it's
// safe to remove as soon as ContainerRun returns, detached or not).
func writeSecretEnvFile(lines []string) (string, error) {
	f, err := os.CreateTemp("", "gocker-sandbox-env-*")
	if err != nil {
		return "", err
	}
	path := f.Name()
	if err := f.Chmod(0600); err != nil {
		_ = f.Close()
		_ = os.Remove(path)
		return "", err
	}
	for _, line := range lines {
		if _, err := f.WriteString(line + "\n"); err != nil {
			_ = f.Close()
			_ = os.Remove(path)
			return "", err
		}
	}
	if err := f.Close(); err != nil {
		_ = os.Remove(path)
		return "", err
	}
	return path, nil
}

// getContainerStatus checks the real container status via inspect.
// Returns "running", "stopped", or "" if the container doesn't exist.
//
// Apple's inspect output may be a JSON array or a single object depending on
// backend/version (see sharedvm.Manager.getContainerStatus for the same
// tolerant handling) — treating it as object-only here caused a live
// sandbox to be misread as gone and force-recreated (H4).
func (m *Manager) getContainerStatus(ctx context.Context, nameOrID string) string {
	data, err := m.eng.ContainerInspect(ctx, nameOrID)
	if err != nil {
		return ""
	}
	return jsonx.InspectStatus(data)
}

func (m *Manager) List() ([]*SandboxState, error) {
	return ListStates()
}

// ListLive returns sandbox states with Status refreshed against a live
// container inspect, instead of trusting the last-known value written to
// disk. `sandbox ls` previously reported "running" forever once a sandbox
// exited outside gocker's control (crash, `container stop`, host reboot);
// this keeps the on-disk state untouched (no write here) and just corrects
// what's displayed.
func (m *Manager) ListLive(ctx context.Context) ([]*SandboxState, error) {
	states, err := ListStates()
	for _, s := range states {
		if live := m.getContainerStatus(ctx, s.ContainerID); live != "" {
			s.Status = live
		} else {
			s.Status = "gone"
		}
	}
	return states, err
}

func (m *Manager) Stop(ctx context.Context, name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	state, err := LoadState(name)
	if err != nil {
		return fmt.Errorf("sandbox %q not found", name)
	}
	if err := m.eng.ContainerStop(ctx, state.ContainerID); err != nil {
		return err
	}
	return UpdateState(name, func(s *SandboxState) { s.Status, s.Background = "stopped", false })
}

func (m *Manager) Remove(ctx context.Context, name string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	state, err := LoadState(name)
	if err != nil {
		return fmt.Errorf("sandbox %q not found", name)
	}
	// Already gone is fine; for anything else keep the state, or the container
	// would be left behind with nothing pointing at it.
	if err := m.eng.ContainerRemove(ctx, state.ContainerID, true); err != nil && !errors.Is(err, engine.ErrNotFound) {
		return err
	}
	if err := os.RemoveAll(filesDir(name)); err != nil { // name was validated
		return err
	}
	return DeleteState(name)
}

// Attach opens a shell in a sandbox.
func (m *Manager) Attach(ctx context.Context, name string) error {
	// Apple's container CLI has no "attach" command.
	// Use "exec" with an interactive shell instead. Launch via /bin/sh
	// (present in virtually every image) and upgrade to bash when
	// available, so bash-less images don't fail with a cryptic exec error.
	shell := []string{"/bin/sh", "-c", "command -v bash >/dev/null 2>&1 && exec bash || exec sh"}
	return m.Exec(ctx, name, engine.ExecOptions{Interactive: true, TTY: termx.StdinIsTTY()}, shell)
}

// Exec runs a command in a sandbox, which it starts if necessary.
func (m *Manager) Exec(ctx context.Context, name string, opts engine.ExecOptions, command []string) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	state, err := LoadState(name)
	if err != nil {
		return fmt.Errorf("sandbox %q not found", name)
	}
	if len(state.Command) > 0 {
		command = append(m.enter(state), command...)
	}
	return m.inSession(ctx, state, func(ctx context.Context) error {
		return m.eng.ContainerExec(ctx, state.ContainerID, opts, command)
	})
}

func (m *Manager) Logs(ctx context.Context, name string, follow bool) error {
	if err := ValidateName(name); err != nil {
		return err
	}
	state, err := LoadState(name)
	if err != nil {
		return fmt.Errorf("sandbox %q not found", name)
	}
	return m.eng.ContainerLogs(ctx, state.ContainerID, engine.LogsOptions{Follow: follow})
}

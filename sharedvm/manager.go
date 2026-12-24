package sharedvm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"maps"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/internal/fsutil"
	"github.com/lunguini/gocker/internal/jsonx"
	"github.com/lunguini/gocker/internal/termx"
)

// Manager handles the lifecycle of the persistent shared VM.
type Manager struct {
	apple  engine.Runtime
	config config.SharedVM
	mounts map[string]string
	name   string // VM container name

	nestOnce sync.Once
	nestArgs []string
}

func NewManager(apple engine.Runtime, cfg config.SharedVM) *Manager {
	mounts := DefaultMounts(cfg.EffectiveWorkspaceDirs())
	return &Manager{
		apple:  apple,
		config: cfg,
		mounts: mounts,
		name:   vmName,
	}
}

// NewManagerWithName creates a manager for a VM with a custom name.
// Used for per-project compose VMs in full isolation mode.
func NewManagerWithName(apple engine.Runtime, cfg config.SharedVM, name string) *Manager {
	mounts := DefaultMounts(cfg.EffectiveWorkspaceDirs())
	return &Manager{
		apple:  apple,
		config: cfg,
		mounts: mounts,
		name:   name,
	}
}

// Name returns the VM container name.
func (m *Manager) Name() string {
	return m.name
}

// Mounts returns the host→VM path mappings.
func (m *Manager) Mounts() map[string]string {
	return m.mounts
}

// EnsureRunningIfExists starts the VM if it exists but is stopped, and
// returns (true, nil) if the VM is running after the call. If the VM does
// not exist, it returns (false, nil) *without* creating it. Use this for
// read-only operations (list, prune) that have nothing to do when the VM
// has never been created.
func (m *Manager) EnsureRunningIfExists(ctx context.Context) (bool, error) {
	var running bool
	err := fsutil.WithLock(lifecycleLockPath(m.name), func() error {
		var innerErr error
		running, innerErr = m.ensureRunningIfExistsLocked(ctx)
		return innerErr
	})
	return running, err
}

func (m *Manager) ensureRunningIfExistsLocked(ctx context.Context) (bool, error) {
	status, err := m.settledStatus(ctx)
	if err != nil || status == "" {
		return false, err
	}
	return true, m.startLocked(ctx, status)
}

// EnsureRunning ensures the shared VM is running, creating it if needed.
func (m *Manager) EnsureRunning(ctx context.Context) error {
	return fsutil.WithLock(lifecycleLockPath(m.name), func() error {
		return m.ensureRunningLocked(ctx)
	})
}

func (m *Manager) ensureRunningLocked(ctx context.Context) error {
	status, err := m.settledStatus(ctx)
	if err != nil {
		return err
	}
	if status != "" {
		return m.startLocked(ctx, status)
	}

	fmt.Fprintln(os.Stderr, "Creating shared VM...")
	if err := m.createLocked(ctx, m.mounts); err != nil {
		return fmt.Errorf("creating shared VM: %w", err)
	}
	fmt.Fprintln(os.Stderr, "Shared VM is ready")
	return nil
}

// startLocked brings an existing VM to a usable state.
func (m *Manager) startLocked(ctx context.Context, status string) error {
	if status == "stopped" {
		fmt.Fprintln(os.Stderr, "Starting shared VM...")
		if err := m.apple.ContainerStart(ctx, m.name); err != nil {
			return fmt.Errorf("starting shared VM: %w", err)
		}
		if err := m.waitReady(ctx); err != nil {
			return fmt.Errorf("starting shared VM: %w", err)
		}
		m.updateState("running")
	}
	m.syncMountsFromVM(ctx)
	return nil
}

// createLabel marks a VM with the attempt that created it, so cleanup after a
// failed attempt can never remove a VM that already existed under the name.
const createLabel = "com.gocker.create-id"

// createLocked creates the VM and waits until it can serve commands. Images,
// volumes and containers live inside the VM, so nothing is removed up front:
// if the name turns out to be taken, creation fails and the VM is kept.
func (m *Manager) createLocked(ctx context.Context, mounts map[string]string) error {
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	if err := m.apple.ContainerRun(ctx, m.buildCreateArgsWith(mounts, id), false); err != nil {
		m.removeAttempt(ctx, id)
		return err
	}
	if err := m.waitReady(ctx); err != nil {
		m.removeAttempt(ctx, id)
		return err
	}
	_ = SaveVMState(&VMState{
		Name:    m.name,
		Status:  "running",
		Image:   m.config.Image,
		Created: time.Now(),
		Mounts:  mounts,
	})
	return nil
}

// removeAttempt cleans up after creation attempt id, and only that attempt.
func (m *Manager) removeAttempt(ctx context.Context, id string) {
	data, err := m.apple.ContainerInspect(ctx, m.name)
	if err != nil || !strings.Contains(string(data), id) {
		return
	}
	_ = m.apple.ContainerRemove(ctx, m.name, true)
}

// readyInterval is a variable so tests do not have to wait.
var readyInterval = 500 * time.Millisecond

// waitReady waits for containerd inside the VM. The VM accepts exec well
// before its init script has containerd running, so probing with a no-op
// command made the first command after every boot fail.
func (m *Manager) waitReady(ctx context.Context) error {
	for range 60 {
		if _, _, err := m.apple.Exec(ctx, "exec", m.name, "nerdctl", "ps", "-q"); err == nil {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(readyInterval):
		}
	}
	return errors.New("containerd inside the VM did not become ready")
}

// nestingArgs returns the create flags the VM needs to run containers of its
// own. Apple's CLI confines container processes more tightly over time, and
// rejects flags it does not know, so each one is only passed when `run --help`
// (probed once per Manager) lists it:
//   - 1.1.0 dropped to Docker's default capabilities; containerd needs all of
//     them for overlayfs and bind mounts.
//   - 1.2 made /proc/sys and others read-only and masked parts of /proc; the
//     network setup of nested containers has to enable IP forwarding there.
//
// The VM itself remains the hardware isolation boundary.
func (m *Manager) nestingArgs() []string {
	m.nestOnce.Do(func() {
		stdout, _, err := m.apple.Exec(context.Background(), "run", "--help")
		if err != nil {
			return
		}
		for _, f := range [][2]string{
			{"--cap-add", "ALL"},
			{"--read-only-path", "NONE"},
			{"--masked-path", "NONE"},
		} {
			if strings.Contains(string(stdout), f[0]+" ") {
				m.nestArgs = append(m.nestArgs, f[0], f[1])
			}
		}
	})
	return m.nestArgs
}

func (m *Manager) buildCreateArgsWith(mounts map[string]string, createID string) []string {
	var args []string
	args = append(args, "-d")
	args = append(args, "--name", m.name)
	args = append(args, "--label", createLabel+"="+createID)
	args = append(args, m.nestingArgs()...)

	memory := normalizeMemory(m.config.Memory)
	args = append(args, "-m", memory)

	if m.config.CPUs > 0 {
		args = append(args, "-c", fmt.Sprintf("%d", m.config.CPUs))
	}

	// Mount workspace directories
	args = append(args, MountFlags(mounts)...)

	// Image
	image := m.config.Image
	if image == "" {
		image = "ghcr.io/lunguini/gocker-base:latest"
	}
	args = append(args, image)

	return args
}

// Stop stops the shared VM.
func (m *Manager) Stop(ctx context.Context) error {
	if err := m.apple.ContainerStop(ctx, m.name); err != nil {
		return fmt.Errorf("stopping shared VM: %w", err)
	}
	m.updateState("stopped")
	fmt.Println("Shared VM stopped")
	return nil
}

// Remove force-removes the shared VM and cleans up state.
func (m *Manager) Remove(ctx context.Context) error {
	return fsutil.WithLock(lifecycleLockPath(m.name), func() error {
		return m.removeLocked(ctx)
	})
}

func (m *Manager) removeLocked(ctx context.Context) error {
	if err := m.apple.ContainerRemove(ctx, m.name, true); err != nil && !isMissing(err) {
		return fmt.Errorf("removing shared VM: %w", err)
	}
	_ = DeleteVMState(m.name)
	fmt.Println("Shared VM removed")
	return nil
}

// ReleaseIfIdle frees a per-project VM after `compose down`. Several projects
// can share one VM and named volumes must survive `down`, so the VM is only
// removed when it verifiably holds neither containers nor volumes. With
// leftovers but nothing running it is stopped, which frees its memory.
func (m *Manager) ReleaseIfIdle(ctx context.Context) error {
	return fsutil.WithLock(lifecycleLockPath(m.name), func() error {
		status, err := m.settledStatus(ctx)
		if err != nil || status != "running" {
			return err
		}
		c, err := m.contents(ctx)
		switch {
		case err != nil:
			return fmt.Errorf("checking what is left in the compose VM (keeping it): %w", err)
		case c.running > 0:
			return nil
		case c.stopped > 0 || c.volumes > 0:
			return m.Stop(ctx)
		default:
			return m.removeLocked(ctx)
		}
	})
}

// Status returns the current VM status for display: "running", "stopped",
// "stopping", "unknown", or "" when it does not exist.
func (m *Manager) Status(ctx context.Context) string {
	status, err := m.resolveStatus(ctx)
	if err != nil {
		return "unknown"
	}
	return status
}

// isMissing reports whether err says the container does not exist.
func isMissing(err error) bool {
	if errors.Is(err, engine.ErrNotFound) {
		return true
	}
	msg := strings.ToLower(err.Error())
	return strings.Contains(msg, "not found") || strings.Contains(msg, "no such")
}

// resolveStatus returns "running", "stopped", "stopping", or "" when the VM
// verifiably does not exist. Anything it cannot tell is an error, never "":
// reading a failed inspect as "missing" is how a healthy VM, with every image
// and volume in it, used to be deleted and recreated.
func (m *Manager) resolveStatus(ctx context.Context) (string, error) {
	data, err := m.apple.ContainerInspect(ctx, m.name)
	if err != nil {
		if isMissing(err) {
			return "", nil
		}
		if m.answers(ctx) {
			return "running", nil
		}
		return "", fmt.Errorf("cannot determine the state of VM %q, leaving it untouched: %w", m.name, err)
	}
	// Apple's inspect exits 0 with an empty array for unknown names.
	switch strings.TrimSpace(string(data)) {
	case "", "[]", "null":
		return "", nil
	}
	status := strings.ToLower(jsonx.InspectStatus(data))
	switch status {
	case "running", "stopped", "stopping":
		return status, nil
	}
	if m.answers(ctx) {
		return "running", nil
	}
	return "", fmt.Errorf("VM %q is in unexpected state %q, leaving it untouched", m.name, status)
}

// answers reports whether the VM runs a trivial command.
func (m *Manager) answers(ctx context.Context) bool {
	_, _, err := m.apple.Exec(ctx, "exec", m.name, "true")
	return err == nil
}

// settledStatus is resolveStatus, waiting out a VM that is shutting down.
func (m *Manager) settledStatus(ctx context.Context) (string, error) {
	for range 60 {
		status, err := m.resolveStatus(ctx)
		if err != nil || status != "stopping" {
			return status, err
		}
		select {
		case <-ctx.Done():
			return "", ctx.Err()
		case <-time.After(readyInterval):
		}
	}
	return "", fmt.Errorf("VM %q is still shutting down, try again", m.name)
}

// VMIP returns the shared VM's IP address, or "" if unavailable.
func (m *Manager) VMIP(ctx context.Context) string {
	data, err := m.apple.ContainerInspect(ctx, m.name)
	if err != nil {
		return ""
	}
	var raw map[string]any
	if json.Unmarshal(data, &raw) != nil {
		var arr []map[string]any
		if json.Unmarshal(data, &arr) == nil && len(arr) > 0 {
			raw = arr[0]
		}
	}
	if raw == nil {
		return ""
	}
	// CLI 1.1.0 moved networks under "status".
	networks, ok := raw["networks"].([]any)
	if status, isObj := raw["status"].(map[string]any); !ok && isObj {
		networks, _ = status["networks"].([]any)
	}
	if len(networks) == 0 {
		return ""
	}
	net, _ := networks[0].(map[string]any)
	if net == nil {
		return ""
	}
	ip, _ := net["ipv4Address"].(string)
	if idx := strings.Index(ip, "/"); idx != -1 {
		ip = ip[:idx]
	}
	return ip
}

// ExpandMounts adds new host paths to the VM's mount set.
//
// Apple Container only accepts -v at creation time, so this stops and
// recreates the VM — which destroys everything inside it (running and stopped
// containers, images, named volumes, build cache). Because the blast radius is
// large and easy to trigger accidentally (a single `gocker run -v <new-path>`),
// recreation is gated on explicit consent when the VM holds any state:
//   - GOCKER_ASSUME_YES set (non-empty) → proceed without prompting;
//   - otherwise, if stdin is a TTY → prompt and proceed only on an explicit yes;
//   - otherwise (non-interactive, no override) → refuse with a clear message.
//
// m.mounts is only updated after a successful recreate, so a failed recreate
// never leaves the in-memory map claiming coverage the VM doesn't have.
func (m *Manager) ExpandMounts(ctx context.Context, paths []string) error {
	return fsutil.WithLock(lifecycleLockPath(m.name), func() error {
		return m.expandMountsLocked(ctx, paths)
	})
}

func (m *Manager) expandMountsLocked(ctx context.Context, paths []string) error {
	// Filter out paths already covered by existing mounts
	var needed []string
	for _, p := range paths {
		p = filepath.Clean(p)
		_, covered := TranslatePath(p, m.mounts)
		if !covered {
			needed = append(needed, p)
		}
	}
	if len(needed) == 0 {
		return nil
	}

	status, err := m.settledStatus(ctx)
	if err != nil {
		return err
	}
	if err := m.confirmDiscard(ctx, status, "recreating the shared VM to add a bind mount"); err != nil {
		return err
	}

	// Compute the expanded mount set *without* mutating m.mounts yet: if the
	// recreate fails, the map must not claim coverage the VM doesn't have.
	newMounts := make(map[string]string, len(m.mounts)+len(needed))
	maps.Copy(newMounts, m.mounts)
	for _, p := range needed {
		newMounts[p] = "/host" + p
	}

	if status != "" {
		fmt.Fprintf(os.Stderr, "Recreating shared VM to add mount(s): %v\n", needed)
		_ = m.apple.ContainerStop(ctx, m.name)
		if err := m.apple.ContainerRemove(ctx, m.name, true); err != nil && !isMissing(err) {
			return fmt.Errorf("removing shared VM to expand its mounts: %w", err)
		}
	}
	if err := m.createLocked(ctx, newMounts); err != nil {
		return fmt.Errorf("recreating shared VM with expanded mounts: %w", err)
	}
	m.mounts = newMounts

	fmt.Fprintln(os.Stderr, "Shared VM is ready")
	return nil
}

// ConfirmDiscard asks for consent before action (e.g. "updating the shared
// VM") destroys what the VM holds. See confirmConsent for the policy.
func (m *Manager) ConfirmDiscard(ctx context.Context, action string) error {
	status, err := m.settledStatus(ctx)
	if err != nil {
		return err
	}
	return m.confirmDiscard(ctx, status, action)
}

func (m *Manager) confirmDiscard(ctx context.Context, status, action string) error {
	if status == "" {
		return nil // no VM, nothing to lose
	}
	summary := "its contents could not be checked"
	if status == "running" {
		if c, err := m.contents(ctx); err == nil {
			if c == (vmContents{}) {
				return nil
			}
			summary = c.String()
		}
	}
	return confirmConsent(action, summary)
}

// vmContents counts what a recreate would destroy.
type vmContents struct{ running, stopped, images, volumes int }

func (c vmContents) String() string {
	return fmt.Sprintf("%d running container(s), %d stopped container(s), %d image(s), %d volume(s)", c.running, c.stopped, c.images, c.volumes)
}

// contents counts containers, images and volumes *inside* the VM. An error
// means "unknown" and must never be read as "empty".
func (m *Manager) contents(ctx context.Context) (vmContents, error) {
	// A hung containerd must not hang the caller, which holds the lock.
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()

	var c vmContents
	var all int
	for _, q := range []struct {
		dst  *int
		args []string
	}{
		{&c.running, []string{"ps", "-q"}},
		{&all, []string{"ps", "-a", "-q"}},
		{&c.images, []string{"images", "-q"}},
		{&c.volumes, []string{"volume", "ls", "-q"}},
	} {
		stdout, stderr, err := m.apple.Exec(ctx, append([]string{"exec", m.name, "nerdctl"}, q.args...)...)
		if err != nil {
			return vmContents{}, wrapExecErr(stderr, err)
		}
		*q.dst = len(strings.Fields(string(stdout)))
	}
	c.stopped = max(all-c.running, 0)
	return c, nil
}

// confirmConsent enforces the consent policy documented on ExpandMounts.
// summary describes what action would destroy.
func confirmConsent(action, summary string) error {
	if v := strings.TrimSpace(os.Getenv("GOCKER_ASSUME_YES")); v != "" {
		return nil
	}
	msg := fmt.Sprintf("%s will destroy everything inside it (%s)", action, summary)
	if !termx.StdinIsTTY() {
		return fmt.Errorf("%s. Refusing without confirmation: re-run in a terminal to confirm, or set GOCKER_ASSUME_YES=1", msg)
	}
	fmt.Fprintf(os.Stderr, "Warning: %s.\nProceed? [y/N]: ", msg)
	reader := bufio.NewReader(os.Stdin)
	line, _ := reader.ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	default:
		return errors.New("aborted: shared VM left untouched")
	}
}

// syncMountsFromVM reconciles the manager's in-memory mount map with what
// the VM container actually has. Needed because a VM created in an earlier
// session may have fewer mounts than the current config requests — without
// this, TranslatePath lies about coverage and commands fail with confusing
// "file not found" errors.
func (m *Manager) syncMountsFromVM(ctx context.Context) {
	data, err := m.apple.ContainerInspect(ctx, m.name)
	if err != nil {
		return
	}
	var raw []map[string]any
	if json.Unmarshal(data, &raw) != nil || len(raw) == 0 {
		var one map[string]any
		if json.Unmarshal(data, &one) != nil {
			return
		}
		raw = []map[string]any{one}
	}
	cfg, _ := raw[0]["configuration"].(map[string]any)
	if cfg == nil {
		return
	}
	mountsAny, _ := cfg["mounts"].([]any)
	actual := map[string]string{}
	for _, ma := range mountsAny {
		mm, _ := ma.(map[string]any)
		if mm == nil {
			continue
		}
		src, _ := mm["source"].(string)
		dst, _ := mm["destination"].(string)
		if src == "" || dst == "" {
			continue
		}
		src = filepath.Clean(src)
		actual[src] = dst
	}
	if len(actual) > 0 {
		m.mounts = actual
	}
}

// normalizeMemory turns a user-supplied memory spec into something Apple's
// container CLI understands. A bare integer (e.g. "4") is treated as bytes by
// that CLI, which then fails with "minimum memory amount allowed is 200 MiB".
// Users almost always mean gigabytes, so append G in that case. Empty or "0"
// falls back to 4G.
func normalizeMemory(mem string) string {
	mem = strings.TrimSpace(mem)
	if mem == "" || mem == "0" {
		return "4G"
	}
	last := mem[len(mem)-1]
	switch last {
	case 'K', 'k', 'M', 'm', 'G', 'g', 'T', 't', 'P', 'p', 'B', 'b':
		return mem
	}
	if _, err := strconv.Atoi(mem); err == nil {
		return mem + "G"
	}
	return mem
}

func (m *Manager) updateState(status string) {
	state, _ := LoadVMState(m.name)
	if state == nil {
		state = &VMState{Name: m.name, Image: m.config.Image, Created: time.Now()}
	}
	state.Status = status
	_ = SaveVMState(state)
}

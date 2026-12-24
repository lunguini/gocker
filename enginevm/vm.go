// Package enginevm runs Docker Engine in one Apple Container VM and makes it
// usable from the Mac: a Docker socket, published ports on localhost, and
// bind mounts at their usual paths.
package enginevm

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"time"

	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/internal/fsutil"
	"github.com/lunguini/gocker/internal/jsonx"
)

const (
	// DefaultImage is Docker's own image, pinned by digest so every gocker
	// release runs the engine it was tested with.
	DefaultImage = "docker.io/library/docker:29.10.2-dind@sha256:2e5afaf0dca61bfd7da2939d4d446772b9fdcd2f9da0d18a4613d4a454dfb30c"

	// NamePrefix starts the name of every engine VM and its data volume.
	NamePrefix = "gocker-engine"

	specLabel = "com.gocker.spec"

	// VM paths.
	agentMount  = "/gocker"
	dataMount   = "/var/lib/docker"
	hostAliasIP = "192.168.127.254" // keep in step with vmagent

	// stopSeconds is how long containers get to shut down cleanly.
	stopSeconds = 45
)

// IsOwned reports whether an Apple container or volume belongs to an engine
// VM. Pruning must never touch those.
func IsOwned(name string) bool {
	return name == NamePrefix || strings.HasPrefix(name, NamePrefix+"-")
}

// Spec describes the VM. A change takes effect when the VM is next started;
// images, volumes and containers live on the data volume and are kept.
type Spec struct {
	Profile    string // distinguishes several VMs; usually empty
	Image      string
	CPUs       int
	Memory     string
	Shares     []string // Mac directories, visible at the same path in the VM
	PublishAll bool     // publish ports on all interfaces unless told otherwise
	Dir        string   // state directory, ~/.gocker/engine
	ConfigFile string   // the user's daemon.json; may not exist
}

// Name returns the VM's name, which is also the prefix of its data volume.
func (s Spec) Name() string {
	if s.Profile == "" {
		return NamePrefix
	}
	return NamePrefix + "-" + s.Profile
}

func (s Spec) volume() string   { return s.Name() + "-data" }
func (s Spec) agentDir() string { return filepath.Join(s.Dir, "agent") }

// VM controls the lifecycle of one engine VM.
type VM struct {
	Spec Spec
	rt   engine.Runtime
	log  io.Writer

	daemonSocket string // on the Mac; for the docker CLI in the VM
}

func NewVM(rt engine.Runtime, spec Spec, log io.Writer) *VM {
	if spec.Image == "" {
		spec.Image = DefaultImage
	}
	return &VM{Spec: spec, rt: rt, log: log}
}

func (v *VM) logf(format string, args ...any) {
	_, _ = fmt.Fprintf(v.log, time.Now().Format("2006-01-02 15:04:05 ")+format+"\n", args...)
}

// State of the VM as Apple Container reports it.
type State string

const (
	Missing  State = "missing"
	Running  State = "running"
	Stopped  State = "stopped"
	Stopping State = "stopping"
)

// Inspect returns the VM's state and the spec it was created with. Anything
// it cannot determine is an error, never Missing.
func (v *VM) Inspect(ctx context.Context) (State, string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := v.rt.ContainerInspect(ctx, v.Spec.Name())
	if err != nil {
		if errors.Is(err, engine.ErrNotFound) {
			return Missing, "", nil
		}
		return "", "", fmt.Errorf("checking the Docker VM: %w", err)
	}
	switch strings.TrimSpace(string(data)) {
	case "", "[]", "null":
		return Missing, "", nil
	}
	var objs []struct {
		Configuration struct {
			Labels map[string]string `json:"labels"`
		} `json:"configuration"`
	}
	spec := ""
	if json.Unmarshal(data, &objs) == nil && len(objs) > 0 {
		spec = objs[0].Configuration.Labels[specLabel]
	}
	switch s := State(strings.ToLower(jsonx.InspectStatus(data))); s {
	case Running, Stopped, Stopping:
		return s, spec, nil
	default:
		return "", "", fmt.Errorf("the Docker VM is in an unexpected state (%q)", s)
	}
}

func (v *VM) lock(fn func() error) error {
	return fsutil.WithLock(filepath.Join(v.Spec.Dir, v.Spec.Name()+".lock"), fn)
}

// Start brings the VM up, creating it or applying a changed spec as needed.
// progress receives short status lines.
func (v *VM) Start(ctx context.Context, progress func(string)) error {
	return v.lock(func() error { return v.start(ctx, progress) })
}

func (v *VM) start(ctx context.Context, progress func(string)) error {
	if eng, ok := v.rt.(*engine.Engine); ok {
		if err := eng.EnsureSystemRunning(ctx); err != nil {
			return err
		}
	}
	hash, err := v.install(ctx)
	if err != nil {
		return err
	}
	flags, err := engine.ReadRunFlags(ctx, v.rt)
	if err != nil {
		return err
	}
	args := v.createArgs(flags, hash)
	want := specHash(args)

	state, have, err := v.settled(ctx)
	if err != nil {
		return err
	}
	if state == Running {
		return nil
	}
	if state == Stopped {
		if have == want {
			progress("Starting the Docker VM")
			err := v.rt.ContainerStart(ctx, v.Spec.Name())
			if err == nil {
				return nil
			}
			v.logf("starting the VM failed, recreating it: %v", err)
		}
		// Only the VM's own root disk goes; the data volume stays.
		progress("Applying new VM settings")
		if err := v.remove(ctx); err != nil {
			return err
		}
	}
	if err := v.ensureVolume(ctx); err != nil {
		return err
	}
	if !v.imagePresent(ctx) {
		progress("Downloading Docker Engine (first run only)")
		if err := v.pullImage(ctx); err != nil {
			return err
		}
	}
	progress("Creating the Docker VM")
	stderr, err := v.create(ctx, want, args)
	if err != nil && strings.Contains(string(stderr), "content with digest") {
		// Apple's image store lost a part of the image; inspecting it does not
		// tell. Downloading it again repairs that.
		progress("Downloading Docker Engine again, its image is damaged")
		if err := v.pullImage(ctx); err != nil {
			return err
		}
		stderr, err = v.create(ctx, want, args)
	}
	if err != nil {
		return fmt.Errorf("creating the Docker VM: %s", errText(stderr, err))
	}
	return nil
}

// create runs the VM once and cleans up after a failure.
func (v *VM) create(ctx context.Context, want string, args []string) (stderr []byte, err error) {
	id := strconv.FormatInt(time.Now().UnixNano(), 36)
	args = append([]string{"run", "--label", specLabel + "=" + want, "--label", "com.gocker.create-id=" + id}, args...)
	if _, stderr, err = v.rt.Exec(ctx, args...); err != nil {
		// Only what this attempt made. If the name was taken after all, that
		// is a VM in use.
		if data, ierr := v.rt.ContainerInspect(ctx, v.Spec.Name()); ierr == nil && strings.Contains(string(data), id) {
			_ = v.remove(ctx)
		}
	}
	return stderr, err
}

// MountedShares returns the Mac directories that the existing VM has mounted.
// They can differ from Spec.Shares until the VM is restarted.
func (v *VM) MountedShares(ctx context.Context) ([]string, error) {
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	data, err := v.rt.ContainerInspect(ctx, v.Spec.Name())
	if err != nil {
		return nil, err
	}
	return parseShares(data)
}

func parseShares(inspect []byte) (shares []string, err error) {
	var objs []struct {
		Configuration struct {
			Mounts []struct{ Source, Destination string }
		}
	}
	if err := json.Unmarshal(inspect, &objs); err != nil || len(objs) == 0 {
		return nil, fmt.Errorf("unexpected inspect data (%v)", err)
	}
	for _, m := range objs[0].Configuration.Mounts {
		if src := filepath.Clean(m.Source); src == filepath.Clean(m.Destination) {
			shares = append(shares, src)
		}
	}
	return shares, nil
}

// install puts the helper and the user's engine settings where the VM finds
// them, and returns a hash of both.
func (v *VM) install(ctx context.Context) (hash string, err error) {
	if hash, err = v.contentHash(ctx); err != nil {
		return "", err
	}
	dst := filepath.Join(v.Spec.agentDir(), "daemon.json")
	data, err := os.ReadFile(v.Spec.ConfigFile)
	if errors.Is(err, os.ErrNotExist) || v.Spec.ConfigFile == "" {
		if err := os.Remove(dst); err != nil && !errors.Is(err, os.ErrNotExist) {
			return "", err
		}
		return hash, nil
	}
	if err != nil {
		return "", err
	}
	if !json.Valid(data) { // Docker Engine would refuse to start
		return "", fmt.Errorf("%s is not valid JSON", v.Spec.ConfigFile)
	}
	return hash, fsutil.WriteFileAtomic(dst, data, 0o644)
}

func (v *VM) contentHash(ctx context.Context) (string, error) {
	hash, err := InstallAgent(ctx, v.Spec.agentDir())
	if err != nil {
		return "", err
	}
	if data, err := os.ReadFile(v.Spec.ConfigFile); err == nil {
		hash += "-" + specHash([]string{string(data)})
	}
	return hash, nil
}

// createArgs returns everything after `container run --label <spec>`.
func (v *VM) createArgs(flags engine.RunFlags, agentHash string) []string {
	s := v.Spec
	args := []string{"-d", "--name", s.Name(), "--label", "com.gocker.agent=" + agentHash}
	args = append(args, flags.Nesting()...)
	if s.CPUs > 0 {
		args = append(args, "-c", strconv.Itoa(s.CPUs))
	}
	if s.Memory != "" {
		args = append(args, "-m", s.Memory)
	}
	if flags.Has("--rosetta") {
		args = append(args, "--rosetta") // runs amd64 images
	}
	args = append(args,
		"-v", s.volume()+":"+dataMount,
		"-v", s.agentDir()+":"+agentMount+":ro",
	)
	for _, dir := range s.Shares {
		args = append(args, "-v", dir+":"+dir)
	}
	publish := "127.0.0.1"
	if s.PublishAll {
		publish = "0.0.0.0"
	}
	return append(args,
		"-e", "TINI_SUBREAPER=1",
		"--entrypoint", "docker-init",
		s.Image,
		"--", agentMount+"/"+agentFile, "init",
		"--host-gateway-ip="+hostAliasIP,
		// Default address of published ports, for the default network and
		// for user-defined ones. Other VMs cannot reach the loopback.
		"--ip="+publish,
		"--default-network-opt=bridge=com.docker.network.bridge.host_binding_ipv4="+publish,
	)
}

func specHash(args []string) string {
	sum := sha256.Sum256([]byte(strings.Join(args, "\x00")))
	return hex.EncodeToString(sum[:8])
}

func (v *VM) ensureVolume(ctx context.Context) error {
	name := v.Spec.volume()
	if _, _, err := v.rt.Exec(ctx, "volume", "inspect", name); err == nil {
		return nil
	}
	_, stderr, err := v.rt.Exec(ctx, "volume", "create", name)
	if err != nil && !strings.Contains(string(stderr), "exists") {
		return fmt.Errorf("creating the data volume: %s", errText(stderr, err))
	}
	return nil
}

func (v *VM) imagePresent(ctx context.Context) bool {
	_, _, err := v.rt.Exec(ctx, "image", "inspect", v.Spec.Image)
	return err == nil
}

// mirror serves Docker Hub's official images without its anonymous pull
// limit. The digest pin makes the source irrelevant for integrity.
const mirror = "mirror.gcr.io/"

func (v *VM) pullImage(ctx context.Context) error {
	_, stderr, err := v.rt.Exec(ctx, "image", "pull", v.Spec.Image)
	if err == nil {
		return nil
	}
	rest, isHub := strings.CutPrefix(v.Spec.Image, "docker.io/")
	if isHub && strings.Contains(rest, "@sha256:") {
		v.logf("pulling from Docker Hub failed, trying a mirror: %s", errText(stderr, err))
		if _, _, err := v.rt.Exec(ctx, "image", "pull", mirror+rest); err == nil {
			if _, _, err := v.rt.Exec(ctx, "image", "tag", mirror+rest, v.Spec.Image); err == nil {
				return nil
			}
		}
	}
	return fmt.Errorf("downloading Docker Engine: %s", errText(stderr, err))
}

func (v *VM) settled(ctx context.Context) (State, string, error) {
	for range 2 * stopSeconds {
		state, spec, err := v.Inspect(ctx)
		if err != nil || state != Stopping {
			return state, spec, err
		}
		select {
		case <-ctx.Done():
			return "", "", ctx.Err()
		case <-time.After(time.Second):
		}
	}
	return "", "", errors.New("the Docker VM is still shutting down, try again")
}

// Outdated reports whether the running VM was created with other settings
// than the current ones, which then need a restart to apply.
func (v *VM) Outdated(ctx context.Context) bool {
	hash, err := v.contentHash(ctx)
	if err != nil {
		return false
	}
	flags, err := engine.ReadRunFlags(ctx, v.rt)
	if err != nil {
		return false
	}
	state, have, err := v.Inspect(ctx)
	return err == nil && state == Running && have != specHash(v.createArgs(flags, hash))
}

// Stop shuts the VM down cleanly, or by force if it does not react.
func (v *VM) Stop(ctx context.Context) error {
	return v.lock(func() error {
		state, _, err := v.Inspect(ctx)
		if err != nil {
			return err
		}
		if state == Missing || state == Stopped {
			return nil
		}
		return v.stop(ctx)
	})
}

func (v *VM) stop(ctx context.Context) error {
	for try := 1; ; try++ {
		limited, cancel := context.WithTimeout(ctx, (stopSeconds+15)*time.Second)
		_, stderr, err := v.rt.Exec(limited, "stop", "-t", strconv.Itoa(stopSeconds), v.Spec.Name())
		hung := limited.Err() != nil && ctx.Err() == nil
		cancel()
		if err == nil {
			return nil
		}
		if state, _, ierr := v.Inspect(ctx); ierr == nil && (state == Stopped || state == Missing) {
			return nil
		}
		if hung {
			v.logf("the VM does not react to stop, ending its process")
			return v.kill(ctx)
		}
		// An error is no reason to pull the plug on running databases.
		if try == 3 {
			return fmt.Errorf("stopping the Docker VM: %s", errText(stderr, err))
		}
		time.Sleep(time.Second)
	}
}

// kill ends the process that runs the VM. A hung VM also hangs Apple's stop,
// kill and delete commands; this is the only way out short of a reboot. The
// data volume is a journaled filesystem and recovers as after a power cut.
func (v *VM) kill(ctx context.Context) error {
	out, err := exec.CommandContext(ctx, "ps", "-axo", "pid=,command=").Output()
	if err != nil {
		return fmt.Errorf("looking for the VM's process: %w", err)
	}
	for _, pid := range runtimePIDs(string(out), v.Spec.Name()) {
		if p, err := os.FindProcess(pid); err == nil {
			v.logf("killing VM process %d", pid)
			_ = p.Kill()
		}
	}
	for range 20 {
		if state, _, err := v.Inspect(ctx); err == nil && state != Running && state != Stopping {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(500 * time.Millisecond):
		}
	}
	return errors.New("the Docker VM does not stop; run 'container system stop' and try again")
}

// runtimePIDs finds Apple's helper process for exactly the named VM.
func runtimePIDs(ps, name string) (pids []int) {
	for line := range strings.Lines(ps) {
		f := strings.Fields(line)
		if len(f) < 3 || !strings.Contains(line, "container-runtime-linux") {
			continue
		}
		for i := range f[:len(f)-1] {
			if f[i] == "--uuid" && f[i+1] == name {
				if pid, err := strconv.Atoi(f[0]); err == nil {
					pids = append(pids, pid)
				}
			}
		}
	}
	return pids
}

// Recover force-restarts a VM that is running but does not answer.
func (v *VM) Recover(ctx context.Context, progress func(string)) error {
	return v.lock(func() error {
		progress("Restarting the Docker VM, it stopped responding")
		if err := v.kill(ctx); err != nil {
			return err
		}
		return v.start(ctx, progress)
	})
}

func (v *VM) remove(ctx context.Context) error {
	limited, cancel := context.WithTimeout(ctx, 30*time.Second)
	defer cancel()
	_, stderr, err := v.rt.Exec(limited, "delete", "--force", v.Spec.Name())
	if err == nil {
		return nil
	}
	if state, _, ierr := v.Inspect(ctx); ierr == nil && state == Missing {
		return nil
	}
	return fmt.Errorf("removing the old Docker VM: %s", errText(stderr, err))
}

// Delete removes the VM and, if data is set, everything stored in it.
func (v *VM) Delete(ctx context.Context, data bool) error {
	return v.lock(func() error {
		state, _, err := v.Inspect(ctx)
		if err != nil {
			return err
		}
		if state == Running || state == Stopping {
			if err := v.stop(ctx); err != nil {
				return err
			}
		}
		if state != Missing {
			if err := v.remove(ctx); err != nil {
				return err
			}
		}
		if !data {
			return nil
		}
		if _, _, err := v.rt.Exec(ctx, "volume", "inspect", v.Spec.volume()); err != nil {
			return nil // already gone
		}
		if _, stderr, err := v.rt.Exec(ctx, "volume", "delete", v.Spec.volume()); err != nil {
			return fmt.Errorf("deleting the data volume: %s", errText(stderr, err))
		}
		return nil
	})
}

// Logs returns the last lines Docker Engine and the agent wrote.
func (v *VM) Logs(ctx context.Context, lines int) string {
	ctx, cancel := context.WithTimeout(ctx, 5*time.Second)
	defer cancel()
	out, _, _ := v.rt.Exec(ctx, "logs", "-n", strconv.Itoa(lines), v.Spec.Name())
	return strings.TrimSpace(string(out))
}

func errText(stderr []byte, err error) string {
	if s := strings.TrimSpace(string(stderr)); s != "" {
		return strings.TrimPrefix(s, "Error: ")
	}
	return err.Error()
}

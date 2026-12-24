package sandbox

import (
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"time"

	"github.com/lunguini/gocker/internal/fsutil"
)

type SandboxState struct {
	Name          string    `json:"name"`
	Agent         string    `json:"agent"`
	Workspace     string    `json:"workspace"`
	ContainerID   string    `json:"container_id"`
	Status        string    `json:"status"` // running, stopped
	Created       time.Time `json:"created"`
	NetworkPolicy string    `json:"network_policy"`
	AllowedHosts  []string  `json:"allowed_hosts,omitempty"`
	ContainerIP   string    `json:"container_ip,omitempty"`

	// Command starts the agent. The VM stays up between runs of it. Empty if
	// the agent is the VM's main process: for a detached --entrypoint, and in
	// sandboxes made by older versions.
	Command []string `json:"command,omitempty"`
	// Background keeps the VM up when the last session ends, until it is
	// stopped.
	Background bool `json:"background,omitempty"`
	// Guarded sandboxes need a guard process while they run.
	Guarded bool `json:"guarded,omitempty"`
	// Injected names the APIs whose key the guard adds.
	Injected []string `json:"injected,omitempty"`
}

func sandboxDir() string {
	return filepath.Join(fsutil.HomeDir(), ".gocker", "sandboxes")
}

func statePath(name string) string {
	return filepath.Join(sandboxDir(), name+".json")
}

// filesDir holds a sandbox's own files: copied agent config, network log.
func filesDir(name string) string {
	return filepath.Join(sandboxDir(), name)
}

func lockPath() string {
	return filepath.Join(fsutil.HomeDir(), ".gocker", "sandboxes.lock")
}

func SaveState(s *SandboxState) error {
	return fsutil.WithLock(lockPath(), func() error { return writeState(s) })
}

func writeState(s *SandboxState) error {
	if err := os.MkdirAll(sandboxDir(), 0o755); err != nil {
		return err
	}
	data, err := json.MarshalIndent(s, "", "  ")
	if err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(statePath(s.Name), data, 0o644)
}

// UpdateState changes a saved state without losing concurrent changes.
func UpdateState(name string, change func(*SandboxState)) error {
	return fsutil.WithLock(lockPath(), func() error {
		s, err := LoadState(name)
		if err != nil {
			return err
		}
		change(s)
		return writeState(s)
	})
}

func LoadState(name string) (*SandboxState, error) {
	data, err := os.ReadFile(statePath(name))
	if err != nil {
		return nil, err
	}
	var s SandboxState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, fmt.Errorf("reading %s: %w", statePath(name), err)
	}
	if s.Name != name { // the Mac's file system ignores case
		return nil, fmt.Errorf("a sandbox named %q exists; choose a name that differs in more than case", s.Name)
	}
	return &s, nil
}

// ListStates returns all sandboxes. With an error it still returns those it
// could read; a caller that deletes things must not go on.
func ListStates() ([]*SandboxState, error) {
	dir := sandboxDir()
	entries, err := os.ReadDir(dir)
	if err != nil {
		if os.IsNotExist(err) {
			return nil, nil
		}
		return nil, err
	}
	var states []*SandboxState
	var errs []error
	for _, e := range entries {
		if filepath.Ext(e.Name()) != ".json" {
			continue
		}
		name := e.Name()[:len(e.Name())-5]
		s, err := LoadState(name)
		if err != nil {
			errs = append(errs, err)
			continue
		}
		states = append(states, s)
	}
	return states, errors.Join(errs...)
}

func DeleteState(name string) error {
	return fsutil.WithLock(lockPath(), func() error {
		return os.Remove(statePath(name))
	})
}

// DefaultName names a sandbox after its agent and folder. Folders of the same
// name get different sandboxes.
func DefaultName(agent, workspace string) string {
	base := strings.Trim(unsafeChars.ReplaceAllString(filepath.Base(workspace), "-"), "-.")
	name := agent + "-" + base
	if s, err := LoadState(name); err != nil || s.Workspace == workspace {
		return name
	}
	sum := sha256.Sum256([]byte(workspace))
	return name + "-" + hex.EncodeToString(sum[:3])
}

var unsafeChars = regexp.MustCompile(`[^a-zA-Z0-9._-]+`)

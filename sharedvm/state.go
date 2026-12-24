package sharedvm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"strings"
	"time"

	"github.com/lunguini/gocker/internal/fsutil"
)

const vmName = "gocker-shared"

// ComposeVMPrefix names the per-project VMs used by compose in full isolation.
const ComposeVMPrefix = "gocker-compose-"

// IsVMName reports whether a container name belongs to a gocker-managed VM.
func IsVMName(name string) bool {
	return name == vmName || strings.HasPrefix(name, ComposeVMPrefix)
}

// VMState tracks the persistent shared VM.
type VMState struct {
	Name    string            `json:"name"`
	Status  string            `json:"status"` // running, stopped
	Image   string            `json:"image"`
	Created time.Time         `json:"created"`
	Mounts  map[string]string `json:"mounts"` // host path -> VM path
}

var stateDir = func() string {
	return filepath.Join(fsutil.HomeDir(), ".gocker", "sharedvm")
}

// statePath is per VM: full isolation runs one VM per compose project next to
// the shared one, and they must not overwrite each other's state.
func statePath(name string) string {
	if name == vmName {
		return filepath.Join(stateDir(), "state.json")
	}
	return filepath.Join(stateDir(), name+".state.json")
}

func lockPath() string {
	return filepath.Join(stateDir(), ".lock")
}

// lifecycleLockPath is the per-VM lock serializing VM lifecycle operations
// (create/start/remove/expand). It is deliberately a *different* file from
// lockPath: the lifecycle methods call SaveVMState/DeleteVMState, which take
// the state lock, and flock on the same path from the same process would
// deadlock (each WithLock opens a fresh file description).
func lifecycleLockPath(name string) string {
	return filepath.Join(stateDir(), name+".lifecycle.lock")
}

func SaveVMState(s *VMState) error {
	return fsutil.WithLock(lockPath(), func() error {
		dir := stateDir()
		_ = os.MkdirAll(dir, 0755)
		data, err := json.MarshalIndent(s, "", "  ")
		if err != nil {
			return err
		}
		return fsutil.WriteFileAtomic(statePath(s.Name), data, 0644)
	})
}

func LoadVMState(name string) (*VMState, error) {
	data, err := os.ReadFile(statePath(name))
	if err != nil {
		return nil, err
	}
	var s VMState
	if err := json.Unmarshal(data, &s); err != nil {
		return nil, err
	}
	return &s, nil
}

// DeleteVMState removes one VM's state file. It must leave the directory
// alone: the lock files in it may be held by other processes.
func DeleteVMState(name string) error {
	return fsutil.WithLock(lockPath(), func() error {
		if err := os.Remove(statePath(name)); err != nil && !os.IsNotExist(err) {
			return err
		}
		return nil
	})
}

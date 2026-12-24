package config

import (
	"fmt"
	"os"
	"path/filepath"
	"regexp"
	"runtime"
	"strconv"
	"strings"

	"gopkg.in/yaml.v3"

	"github.com/lunguini/gocker/internal/fsutil"
)

// cleanSemverTag matches exactly X.Y.Z with no pre-release / build suffix. The
// "v" is optional: goreleaser injects {{.Version}}, which drops it.
// git describe on a commit ahead of the tag appends -<n>-g<sha>; on a dirty
// tree, -dirty — both fail this match and are treated as dev builds.
var cleanSemverTag = regexp.MustCompile(`^v?\d+\.\d+\.\d+$`)

// IsDevVersion reports whether the given ldflags-injected version string
// represents a non-release build. Used to pick :base-dev over :base-latest
// by default so `go install @main` gets a matching in-VM gocker binary.
func IsDevVersion(v string) bool {
	if v == "" || v == "dev" {
		return true
	}
	return !cleanSemverTag.MatchString(v)
}

const (
	baseLatestImage = "docker.io/adyjay/gocker:base-latest"
	baseAlphaImage  = "docker.io/adyjay/gocker:base-alpha"
	baseDevImage    = "docker.io/adyjay/gocker:base-dev"
)

var (
	defaultImage = baseLatestImage
	imageChannel = "latest"
	preRelease   = regexp.MustCompile(`^v?\d+\.\d+\.\d+-(alpha|beta|rc)\.\d+$`)
)

// ImageChannel is the suffix of the image tags that belong to this build:
// "alpha" for a pre-release, otherwise "latest".
func ImageChannel() string { return imageChannel }

// SetVersion tells the package which build this is. Dev builds use :base-dev
// by default, which tracks main; :base-latest only moves with a release.
func SetVersion(v string) {
	defaultImage, imageChannel = baseLatestImage, "latest"
	switch {
	case preRelease.MatchString(v):
		defaultImage, imageChannel = baseAlphaImage, "alpha"
	case IsDevVersion(v):
		defaultImage = baseDevImage
	}
}

// Config represents ~/.gocker/config.yaml.
type Config struct {
	Isolation string        `yaml:"isolation"` // full, hybrid, shared
	SharedVM  SharedVM      `yaml:"sharedVM,omitempty"`
	Compose   Subsystem     `yaml:"compose,omitempty"`
	Sandbox   SandboxConfig `yaml:"sandbox,omitempty"`
	Runtime   string        `yaml:"runtime,omitempty"`       // "container" or "nerdctl"
	Binary    string        `yaml:"runtimeBinary,omitempty"` // custom path to runtime binary

	// LegacyWorkspaceDirs accepts top-level `workspaceDirs:` for back-compat.
	// Old configs (and hand-edited ones) placed it here instead of under
	// sharedVM; Load() migrates it into SharedVM.WorkspaceDirs.
	LegacyWorkspaceDirs []string `yaml:"workspaceDirs,omitempty"`
}

// SharedVM configures the persistent shared VM for hybrid/shared modes.
type SharedVM struct {
	Image         string   `yaml:"image,omitempty"`
	CPUs          int      `yaml:"cpus,omitempty"`
	Memory        string   `yaml:"memory,omitempty"`
	WorkspaceDirs []string `yaml:"workspaceDirs,omitempty"` // host dirs to mount into VM

	// Engine selects what runs containers in the VM: "docker" (Docker Engine)
	// or "nerdctl" (the original implementation).
	Engine string `yaml:"engine,omitempty"`
	// EngineImage overrides the pinned Docker Engine image.
	EngineImage string `yaml:"engineImage,omitempty"`
	// Publish is where ports without an explicit address are published with
	// Docker Engine: "localhost" (default) or "all" interfaces.
	Publish string `yaml:"publish,omitempty"`
	// FileEvents reports changes made on the Mac to programs in containers
	// that watch bind-mounted files. Default: true.
	FileEvents *bool `yaml:"fileEvents,omitempty"`
	// Profile gives a separate VM with its own data, e.g. for tests.
	Profile string `yaml:"profile,omitempty"`
}

// Values of SharedVM.Engine.
const (
	EngineDocker  = "docker"
	EngineNerdctl = "nerdctl"
)

// UsesDockerEngine reports whether general commands go to Docker Engine in
// the shared VM. isolation is the effective mode.
func (c *Config) UsesDockerEngine(isolation string) bool {
	return runtime.GOOS == "darwin" && c.Runtime != "nerdctl" && c.SharedVM.Engine == EngineDocker &&
		(isolation == "hybrid" || isolation == "shared")
}

// EffectiveWorkspaceDirs returns WorkspaceDirs or defaults to user home.
func (s *SharedVM) EffectiveWorkspaceDirs() []string {
	if len(s.WorkspaceDirs) > 0 {
		return s.WorkspaceDirs
	}
	return []string{fsutil.HomeDir()}
}

// NormalizedMemory turns the user-supplied memory spec into something Apple's
// container CLI understands. A bare integer (e.g. "4") is treated as bytes by
// that CLI, which then fails with "minimum memory amount allowed is 200 MiB".
// Users almost always mean gigabytes, so append G in that case. Empty or "0"
// falls back to 4G.
func (s *SharedVM) NormalizedMemory() string {
	mem := strings.TrimSpace(s.Memory)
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

// Subsystem allows per-subsystem isolation override.
type Subsystem struct {
	Isolation string `yaml:"isolation,omitempty"`
}

// SandboxConfig extends Subsystem with sandbox-specific settings.
type SandboxConfig struct {
	Isolation         string `yaml:"isolation,omitempty"`
	SyncClaudeSession *bool  `yaml:"syncClaudeSession,omitempty"` // share Claude Code sessions between host and sandbox (default: false)
}

// Defaults returns a Config with sensible defaults.
func Defaults() *Config {
	return &Config{
		Isolation: "full",
		SharedVM: SharedVM{
			Image:  defaultImage,
			CPUs:   4,
			Memory: "4G",
		},
		Sandbox: SandboxConfig{
			Isolation: "full",
		},
	}
}

// Load reads ~/.gocker/config.yaml. Returns defaults if the file doesn't
// exist. A malformed file falls back to defaults with a warning on stderr —
// hard-failing here would break every command (including the docker alias)
// over a config typo.
func Load() *Config {
	path := configPath()
	cfg, err := LoadFrom(path)
	if err != nil {
		fmt.Fprintf(os.Stderr, "warning: ignoring invalid config %s: %v (using defaults: isolation=%s)\n", path, err, cfg.Isolation)
	}
	return cfg
}

// LoadFrom reads a config file from an explicit path. A missing file returns
// defaults with no error; a malformed file returns defaults alongside the
// parse error.
func LoadFrom(path string) (*Config, error) {
	cfg := Defaults()

	data, err := os.ReadFile(path)
	if err != nil {
		return cfg, nil
	}

	if err := yaml.Unmarshal(data, cfg); err != nil {
		return Defaults(), fmt.Errorf("parsing YAML: %w", err)
	}

	// Migrate top-level `workspaceDirs` into sharedVM.workspaceDirs.
	if len(cfg.LegacyWorkspaceDirs) > 0 && len(cfg.SharedVM.WorkspaceDirs) == 0 {
		cfg.SharedVM.WorkspaceDirs = cfg.LegacyWorkspaceDirs
	}
	cfg.LegacyWorkspaceDirs = nil

	return cfg, nil
}

// IsolationFor returns the effective isolation mode for a subsystem.
// Priority: CLI flag > subsystem config > global config > "full".
func (c *Config) IsolationFor(subsystem, cliOverride string) string {
	if cliOverride != "" {
		return cliOverride
	}
	switch subsystem {
	case "compose":
		if c.Compose.Isolation != "" {
			return c.Compose.Isolation
		}
	case "sandbox":
		if c.Sandbox.Isolation != "" {
			return c.Sandbox.Isolation
		}
	}
	if c.Isolation != "" {
		return c.Isolation
	}
	return "full"
}

// SyncClaudeSession returns whether sandboxes share the Mac's Claude Code
// sessions. Off by default: a sandboxed agent could then edit transcripts that
// Claude Code on the Mac resumes later.
func (c *Config) SyncClaudeSession() bool {
	if c.Sandbox.SyncClaudeSession != nil {
		return *c.Sandbox.SyncClaudeSession
	}
	return false
}

// RuntimeBinary returns the path to the container runtime binary.
func (c *Config) RuntimeBinary() string {
	if c.Binary != "" {
		return c.Binary
	}
	return ""
}

func configPath() string {
	return filepath.Join(fsutil.HomeDir(), ".gocker", "config.yaml")
}

// Path returns the location gocker reads its config from (~/.gocker/config.yaml).
func Path() string {
	return configPath()
}

package sandbox

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lunguini/gocker/internal/fsutil"
	"github.com/lunguini/gocker/sandbox/guard"
)

type ConfigMount struct {
	HostPath      string
	ContainerPath string
	ReadOnly      bool
	Optional      bool
}

// GetConfigMounts returns the read-only enterprise policy files of an agent.
// Everything else is copied, see writeSeed: the user's own config can hold
// credentials, and a writable mount would let the agent plant settings that
// the Mac acts on later.
func GetConfigMounts(agent string, managedSettings bool) []ConfigMount {
	if agent != "claude" || !managedSettings {
		return nil
	}
	return []ConfigMount{
		{"/Library/Application Support/ClaudeCode/managed-settings.json", "/etc/claude-code/managed-settings.json", true, true},
		{"/Library/Application Support/ClaudeCode/managed-mcp.json", "/etc/claude-code/managed-mcp.json", true, true},
	}
}

// writeSeed prepares the files that the helper copies into the sandbox's home
// directory when they do not exist there yet.
func writeSeed(dir string, opts RunOptions) error {
	if err := os.MkdirAll(dir, 0o755); err != nil { // the sandbox's user must read it
		return err
	}
	if opts.Agent != "claude" {
		return nil
	}
	home := fsutil.HomeDir()
	write := func(rel string, data []byte) error {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return fsutil.WriteFileAtomic(path, data, 0o644)
	}
	if opts.SyncConfig {
		if data, err := os.ReadFile(filepath.Join(home, ".claude", "settings.json")); err == nil {
			if out, err := filterSettings(data); err == nil {
				if err := write(".claude/host-settings.json", out); err != nil {
					return err
				}
			}
		}
		for _, f := range []string{".claude.md", ".claude/CLAUDE.md"} {
			if data, err := os.ReadFile(filepath.Join(home, f)); err == nil {
				if err := write(f, data); err != nil {
					return err
				}
			}
		}
	}
	if opts.SyncState {
		data, _ := os.ReadFile(filepath.Join(home, ".claude.json")) // may not exist
		out, err := filterClaudeState(data, opts.Workspace)
		if err != nil {
			return err
		}
		return write(".claude.json", out)
	}
	return nil
}

// seedMounts is for sandboxes without the helper, which mount their copies.
func seedMounts(dir string) (mounts []ConfigMount, err error) {
	err = filepath.WalkDir(dir, func(path string, d fs.DirEntry, err error) error {
		if err != nil || d.IsDir() {
			return err
		}
		rel, err := filepath.Rel(dir, path)
		mounts = append(mounts, ConfigMount{path, "/home/sandbox/" + rel, false, false})
		return err
	})
	return mounts, err
}

var secretName = regexp.MustCompile(`(?i)key|token|secret|passw|credential|auth`)

// filterSettings drops what is secret, or only makes sense on the Mac, from
// Claude Code's settings.
func filterSettings(data []byte) ([]byte, error) {
	var m map[string]any
	if err := json.Unmarshal(data, &m); err != nil {
		return nil, err
	}
	for _, k := range []string{"hooks", "sandbox", "installedPlugins", "statusLine", "apiKeyHelper", "awsAuthRefresh", "awsCredentialExport", "otelHeadersHelper"} {
		delete(m, k)
	}
	if env, ok := m["env"].(map[string]any); ok {
		for k := range env {
			if secretName.MatchString(k) {
				delete(env, k)
			}
		}
	}
	return json.MarshalIndent(m, "", "  ")
}

// filterClaudeState keeps the preferences from ~/.claude.json that spare the
// user the first-run questions. The file also holds the account, the history
// of all projects and MCP servers with their credentials; those stay out.
func filterClaudeState(data []byte, workspace string) ([]byte, error) {
	var in map[string]any
	if len(data) > 0 {
		if err := json.Unmarshal(data, &in); err != nil {
			in = nil
		}
	}
	out := map[string]any{"hasCompletedOnboarding": true}
	for _, k := range []string{"theme", "editorMode", "lastOnboardingVersion", "verbose", "autoCompactEnabled", "preferredNotifChannel"} {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	out["projects"] = map[string]any{workspace: map[string]any{
		"hasTrustDialogAccepted": true, "hasCompletedProjectOnboarding": true,
	}}
	// Claude Code asks before using a key from the environment, and
	// remembers the answer by the key's last 20 characters.
	out["customApiKeyResponses"] = map[string]any{
		"approved": []string{guard.Placeholder[len(guard.Placeholder)-20:]}, "rejected": []string{},
	}
	return json.MarshalIndent(out, "", "  ")
}

// SessionSyncMounts returns mounts that share the Mac's Claude Code sessions
// for a workspace with the sandbox, so /resume works across both.
//
// Claude Code stores sessions at ~/.claude/projects/<path-hash>/ where
// path-hash is the workspace path with "/" replaced by "-".
func SessionSyncMounts(hostWorkspace, containerWorkspace string) []ConfigMount {
	hostSessionDir := filepath.Join(fsutil.HomeDir(), ".claude", "projects", pathToHash(hostWorkspace))
	containerSessionDir := "/home/sandbox/.claude/projects/" + pathToHash(containerWorkspace)

	// Create host session dir if it doesn't exist so sandbox sessions
	// persist back to the host (enables /resume outside the sandbox)
	_ = os.MkdirAll(hostSessionDir, 0o755)

	return []ConfigMount{
		{hostSessionDir, containerSessionDir, false, false},
	}
}

// pathToHash converts a workspace path to Claude Code's session directory name.
// /Users/adrian/Projects/myapp → -Users-adrian-Projects-myapp
func pathToHash(path string) string {
	path = filepath.Clean(path)
	return strings.ReplaceAll(path, "/", "-")
}

func GenerateMountFlags(mounts []ConfigMount) []string {
	var flags []string
	for _, m := range mounts {
		if m.Optional {
			if _, err := os.Stat(m.HostPath); os.IsNotExist(err) {
				continue
			}
		}
		flag := fmt.Sprintf("%s:%s", m.HostPath, m.ContainerPath)
		if m.ReadOnly {
			flag += ":ro"
		}
		flags = append(flags, "-v", flag)
	}
	return flags
}

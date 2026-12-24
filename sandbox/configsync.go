package sandbox

import (
	"encoding/json"
	"fmt"
	"io/fs"
	"net/url"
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
	home := fsutil.HomeDir()
	write := func(rel string, data []byte) error {
		path := filepath.Join(dir, rel)
		if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
			return err
		}
		return fsutil.WriteFileAtomic(path, data, 0o644)
	}
	switch {
	case opts.Agent == "codex" && opts.SyncConfig:
		config, _ := os.ReadFile(filepath.Join(home, ".codex", "config.toml"))
		if err := write(".codex/host-config.toml", filterCodexConfig(config)); err != nil {
			return err
		}
		if data, err := os.ReadFile(filepath.Join(home, ".codex", "AGENTS.md")); err == nil {
			return write(".codex/AGENTS.md", data)
		}
	case opts.Agent == "gemini" && opts.SyncConfig:
		settings, _ := os.ReadFile(filepath.Join(home, ".gemini", "settings.json"))
		if err := write(".gemini/host-settings.json", filterGeminiSettings(settings)); err != nil {
			return err
		}
		if data, err := os.ReadFile(filepath.Join(home, ".gemini", "GEMINI.md")); err == nil {
			return write(".gemini/GEMINI.md", data)
		}
	}
	if opts.Agent != "claude" {
		return nil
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

// Only settings known to be harmless are copied. Many others can hold a
// credential, or are commands and paths that only make sense on the Mac.
var (
	copiedSettings = []string{
		"model", "language", "outputStyle", "includeCoAuthoredBy", "attribution", "alwaysThinkingEnabled", "effortLevel",
		"cleanupPeriodDays", "spinnerTipsEnabled", "autoCompactEnabled", "enabledPlugins",
	}
	copiedEnv = regexp.MustCompile(`^(EDITOR|DISABLE_[A-Z_]+|BASH_(DEFAULT|MAX)_[A-Z_]+|MAX_[A-Z_]+|MCP_(TOOL_)?TIMEOUT|ANTHROPIC_([A-Z0-9_]+_)?MODEL|CLAUDE_CODE_(DISABLE|ENABLE|MAX|EFFORT|SUBAGENT)_[A-Z_]+)$`)
)

func filterSettings(data []byte) ([]byte, error) {
	var in map[string]any
	if err := json.Unmarshal(data, &in); err != nil {
		return nil, err
	}
	out := map[string]any{}
	for _, k := range copiedSettings {
		if v, ok := in[k]; ok {
			out[k] = v
		}
	}
	env := map[string]any{}
	all, _ := in["env"].(map[string]any)
	for k, v := range all {
		if copiedEnv.MatchString(k) {
			env[k] = v
		}
	}
	if len(env) > 0 {
		out["env"] = env
	}
	markets := map[string]any{}
	known, _ := in["extraKnownMarketplaces"].(map[string]any)
	for name, v := range known {
		m, _ := v.(map[string]any)
		src, _ := m["source"].(map[string]any)
		clean := map[string]any{}
		for _, k := range []string{"source", "repo", "url", "ref", "path"} {
			if s, ok := src[k].(string); ok {
				clean[k] = s
			}
		}
		if raw, ok := clean["url"].(string); ok {
			if u, err := url.Parse(raw); err != nil || u.User != nil || u.RawQuery != "" {
				continue // may carry a token
			}
		}
		if len(clean) > 0 {
			markets[name] = map[string]any{"source": clean}
		}
	}
	if len(markets) > 0 {
		out["extraKnownMarketplaces"] = markets
	}
	return json.MarshalIndent(out, "", "  ")
}

var copiedCodexSetting = regexp.MustCompile(`^(model|model_reasoning_effort|model_reasoning_summary|model_verbosity|personality)\s*=\s*"[A-Za-z0-9._-]*"\s*$`)

// filterCodexConfig keeps plain preferences from the top of ~/.codex/config.toml.
func filterCodexConfig(data []byte) []byte {
	var out strings.Builder
	for line := range strings.Lines(string(data)) {
		if strings.HasPrefix(strings.TrimSpace(line), "[") {
			break // tables hold providers, MCP servers and paths
		}
		if copiedCodexSetting.MatchString(strings.TrimSpace(line)) {
			out.WriteString(strings.TrimSpace(line) + "\n")
		}
	}
	return []byte(out.String())
}

// filterGeminiSettings keeps the theme, the model and the editing mode.
func filterGeminiSettings(data []byte) []byte {
	type settings struct {
		General struct {
			VimMode bool `json:"vimMode,omitempty"`
		} `json:"general,omitzero"`
		UI struct {
			Theme string `json:"theme,omitempty"`
		} `json:"ui,omitzero"`
		Model struct {
			Name string `json:"name,omitempty"`
		} `json:"model,omitzero"`
	}
	var s settings
	_ = json.Unmarshal(data, &s) // comments are allowed there; then nothing is copied
	out, _ := json.Marshal(s)
	return out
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

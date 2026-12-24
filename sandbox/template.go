package sandbox

import "github.com/lunguini/gocker/config"

type AgentTemplate struct {
	Name        string
	Image       string // without the channel, see config.ImageChannel
	EntryCmd    []string
	EnvVars     []string // Required env var names (e.g., "ANTHROPIC_API_KEY")
	DefaultArgs []string
	// AllowedHosts is what the agent itself needs with a deny policy.
	AllowedHosts []string
}

var builtinTemplates = map[string]*AgentTemplate{
	"claude": {
		Name:        "claude",
		Image:       "docker.io/adyjay/gocker:claude-",
		EntryCmd:    []string{"claude", "--dangerously-skip-permissions"},
		EnvVars:     []string{"ANTHROPIC_API_KEY"},
		DefaultArgs: []string{},

		AllowedHosts: []string{"anthropic"},
	},
	"codex": {
		Name:         "codex",
		Image:        "docker.io/adyjay/gocker:codex-",
		EntryCmd:     []string{"codex", "--dangerously-bypass-approvals-and-sandbox"},
		EnvVars:      []string{"OPENAI_API_KEY"},
		AllowedHosts: []string{"openai"},
	},
	"gemini": {
		Name:         "gemini",
		Image:        "docker.io/adyjay/gocker:gemini-",
		EntryCmd:     []string{"gemini", "--approval-mode=yolo"},
		EnvVars:      []string{"GEMINI_API_KEY"},
		AllowedHosts: []string{"gemini"},
	},
}

func GetTemplate(agent string) *AgentTemplate {
	t, ok := builtinTemplates[agent]
	if !ok {
		return nil
	}
	withChannel := *t
	withChannel.Image += config.ImageChannel()
	return &withChannel
}

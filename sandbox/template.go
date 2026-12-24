package sandbox

type AgentTemplate struct {
	Name        string
	Image       string
	EntryCmd    []string
	EnvVars     []string // Required env var names (e.g., "ANTHROPIC_API_KEY")
	DefaultArgs []string
	// AllowedHosts is what the agent itself needs with a deny policy.
	AllowedHosts []string
}

var builtinTemplates = map[string]*AgentTemplate{
	"claude": {
		Name:        "claude",
		Image:       "docker.io/adyjay/gocker:claude-latest",
		EntryCmd:    []string{"claude", "--dangerously-skip-permissions"},
		EnvVars:     []string{"ANTHROPIC_API_KEY"},
		DefaultArgs: []string{},

		AllowedHosts: []string{"anthropic"},
	},
}

func GetTemplate(agent string) *AgentTemplate {
	if t, ok := builtinTemplates[agent]; ok {
		return t
	}
	return nil
}

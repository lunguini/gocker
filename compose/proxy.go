package compose

import (
	"context"
	"os"
	"path/filepath"
	"regexp"
	"strings"

	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/sharedvm"
)

// Proxy forwards compose commands to nerdctl compose inside a VM.
type Proxy struct {
	apple   engine.Runtime
	manager *sharedvm.Manager
}

// NewProxy creates a compose proxy that executes nerdctl compose inside the
// VM managed by mgr.
func NewProxy(apple engine.Runtime, mgr *sharedvm.Manager) *Proxy {
	return &Proxy{apple: apple, manager: mgr}
}

// composeValueFlags are the compose *global* flags (before the subcommand)
// that consume a following value. Used to skip past a flag's value when
// locating the subcommand token.
var composeValueFlags = map[string]bool{
	"-f": true, "--file": true,
	"-p": true, "--project-name": true,
	"--project-directory": true,
	"--profile":           true,
	"--env-file":          true,
	"--ansi":              true,
	"--progress":          true,
	"--parallel":          true,
}

// SubcommandIndex returns the index of the compose subcommand token
// (up, down, exec, ...) in args, or -1 if none is present. It skips global
// flags and their values so an argument that happens to equal a subcommand
// name (e.g. a service named "down") is not mistaken for the subcommand.
func SubcommandIndex(args []string) int {
	for i := 0; i < len(args); i++ {
		a := args[i]
		if strings.HasPrefix(a, "-") {
			// `--flag=value` carries its own value; a bare value flag consumes
			// the next token.
			if !strings.Contains(a, "=") && composeValueFlags[a] {
				i++
			}
			continue
		}
		return i
	}
	return -1
}

// readOnlySubcommands are compose subcommands that only query state and
// must never create or boot a VM. `config` is deliberately absent: it
// renders the compose file, which is meaningful even with no VM, so it
// still proxies (and may boot) to produce real output.
var readOnlySubcommands = map[string]bool{
	"ps":      true,
	"logs":    true,
	"top":     true,
	"images":  true,
	"port":    true,
	"events":  true,
	"version": true,
	"ls":      true,
}

// isReadOnly reports whether args invoke a query-only compose subcommand.
func isReadOnly(args []string) bool {
	idx := SubcommandIndex(args)
	return idx >= 0 && readOnlySubcommands[args[idx]]
}

// Exec runs `nerdctl compose <args>` inside the VM.
// Args should be the raw compose arguments (e.g., ["-f", "file.yaml", "build"]).
// Host paths in -f and --project-directory are translated to VM-internal paths.
func (p *Proxy) Exec(ctx context.Context, args []string, interactive bool) error {
	// Read-only queries never create a VM: if the project VM doesn't exist
	// there is nothing to query, and the docker-compatible answer is empty
	// output with exit 0 — not a fresh VM booted just to hear "nothing".
	// (Notably, `compose ps` after `down` in full isolation used to recreate
	// and leak the per-project VM.) An existing-but-stopped VM is still
	// started: it may hold stopped services whose state the query is about.
	if isReadOnly(args) {
		running, err := p.manager.EnsureRunningIfExists(ctx)
		if err != nil {
			return err
		}
		if !running {
			return nil
		}
	} else if err := p.manager.EnsureRunning(ctx); err != nil {
		return err
	}

	// Ensure the host CWD is reachable inside the VM. Without this, nerdctl
	// compose either fails with "no configuration file provided" (no -f flag)
	// or hits "file not found" translating a relative -f path. Same behavior
	// as ContainerRun/ImageBuild for -v bind mounts.
	cwd := resolvedCwd()
	if cwd != "" {
		if _, ok := sharedvm.TranslatePath(cwd, p.manager.Mounts()); !ok {
			if parent, perr := sharedvm.ResolveMountParent(cwd); perr == nil {
				if err := p.manager.ExpandMounts(ctx, []string{parent}); err != nil {
					return err
				}
			}
		}
	}

	translated := p.translateArgs(args)

	// If no explicit file or project-directory flag, inject --project-directory
	// so nerdctl finds compose files in the translated host CWD.
	mounts := p.manager.Mounts()
	if !hasFileFlag(translated) && cwd != "" {
		if vmCwd, ok := sharedvm.TranslatePath(cwd, mounts); ok {
			translated = append([]string{"--project-directory", vmCwd}, translated...)
		}
	}

	// Build: container exec -i <vm> nerdctl compose <args>
	// Use -i only (not -t) for the outer exec. Apple's container exec with -t
	// conflicts with nerdctl's -T flag and causes "Operation not supported by
	// device" errors for non-interactive compose commands.
	execArgs := []string{"exec", "-i"}

	// Forward only environment variables the compose file(s) actually
	// reference (plus COMPOSE_*/DOCKER_* controls), instead of dumping the
	// whole host environment onto argv. This keeps unrelated secrets
	// (AWS_SECRET_ACCESS_KEY, GITHUB_TOKEN, ...) out of the VM's ps-visible
	// process table. Host paths in forwarded values are still translated.
	allow := referencedEnvVars(args, cwd)
	for _, env := range os.Environ() {
		key, val, _ := strings.Cut(env, "=")
		if shouldForwardEnv(key, allow) {
			// Only rewrite values that are host paths. Everything else must
			// arrive byte for byte: path cleaning turned "postgres://h"
			// into "postgres:/h" and "" into ".".
			if filepath.IsAbs(val) {
				if vm, ok := sharedvm.TranslatePath(val, mounts); ok {
					val = vm
				}
			}
			execArgs = append(execArgs, "-e", key+"="+val)
		}
	}

	execArgs = append(execArgs, p.manager.Name(), "nerdctl", "compose")
	execArgs = append(execArgs, translated...)

	return p.apple.ExecInteractive(ctx, execArgs...)
}

// translateArgs rewrites host paths in flags and positional args
// to VM-internal paths.
func (p *Proxy) translateArgs(args []string) []string {
	mounts := p.manager.Mounts()
	cwd := resolvedCwd()
	// toVM makes a path flag's value absolute (the VM has a different working
	// directory) and translates it.
	toVM := func(path string) string {
		if path == "-" || path == "" {
			return path
		}
		if !filepath.IsAbs(path) && cwd != "" {
			path = filepath.Join(cwd, path)
		}
		vm, _ := sharedvm.TranslatePath(path, mounts)
		return vm
	}

	result := make([]string, len(args))
	copy(result, args)

	globals := globalArgs(args)
	for i := range result {
		if i < len(globals) {
			if i > 0 && composePathFlags[result[i-1]] {
				result[i] = toVM(result[i])
				continue
			}
			if name, val, ok := strings.Cut(result[i], "="); ok && composePathFlags[name] {
				result[i] = name + "=" + toVM(val)
				continue
			}
		}
		// Translate positional args that look like absolute host paths,
		// keeping compose cp's "dir/." form. Skip container:path specs.
		if strings.HasPrefix(result[i], "/") && !strings.Contains(result[i], ":") {
			base, isDirCopy := strings.CutSuffix(result[i], "/.")
			vm, ok := sharedvm.TranslatePath(base, mounts)
			if !ok {
				continue
			}
			if isDirCopy {
				vm += "/."
			}
			result[i] = vm
		}
	}
	return result
}

// composePathFlags are the global compose flags whose value is a host path.
var composePathFlags = map[string]bool{
	"-f": true, "--file": true,
	"--project-directory": true,
	"--env-file":          true,
}

// globalArgs returns the args before the subcommand. After it the same letters
// mean other things: `logs -f` follows, `rm -f` forces.
func globalArgs(args []string) []string {
	if idx := SubcommandIndex(args); idx >= 0 {
		return args[:idx]
	}
	return args
}

// resolvedCwd returns the current working directory with symlinks resolved
// (e.g. /tmp -> /private/tmp on macOS). VM mounts are always stored as
// symlink-resolved paths, so TranslatePath needs the same form to match.
func resolvedCwd() string {
	cwd, err := os.Getwd()
	if err != nil {
		return ""
	}
	if resolved, err := filepath.EvalSymlinks(cwd); err == nil {
		return resolved
	}
	return cwd
}

// hasFileFlag returns true if args contain -f, --file, or --project-directory.
func hasFileFlag(args []string) bool {
	for _, a := range globalArgs(args) {
		switch a {
		case "-f", "--file", "--project-directory":
			return true
		}
		if strings.HasPrefix(a, "-f=") || strings.HasPrefix(a, "--file=") || strings.HasPrefix(a, "--project-directory=") {
			return true
		}
	}
	return false
}

// shouldForwardEnv returns true for environment variables that should be
// forwarded into the VM for compose file variable substitution. It is an
// allowlist: a var is forwarded only if the compose file(s) reference it, or
// it is a COMPOSE_*/DOCKER_* control variable that compose itself consumes.
func shouldForwardEnv(key string, referenced map[string]bool) bool {
	if referenced[key] {
		return true
	}
	return strings.HasPrefix(key, "COMPOSE_") || strings.HasPrefix(key, "DOCKER_")
}

// envVarRef matches ${VAR}, ${VAR:-default} and $VAR references in a compose
// file. The capture group is the bare variable name.
var envVarRef = regexp.MustCompile(`\$\{?([A-Za-z_][A-Za-z0-9_]*)`)

// referencedEnvVars scans the compose file(s) that will be used and returns
// the set of environment variable names referenced via ${VAR}/$VAR. When no
// -f/--file flag is given, it falls back to the default compose file names in
// cwd. Files that can't be read are skipped — over-scanning is harmless, the
// allowlist just won't gain entries it can't find.
func referencedEnvVars(args []string, cwd string) map[string]bool {
	set := map[string]bool{}
	for _, f := range composeFilesToScan(args, cwd) {
		if !filepath.IsAbs(f) && cwd != "" {
			f = filepath.Join(cwd, f)
		}
		data, err := os.ReadFile(f)
		if err != nil {
			continue
		}
		for _, m := range envVarRef.FindAllSubmatch(data, -1) {
			set[string(m[1])] = true
		}
	}
	return set
}

// composeFilesToScan resolves which compose files to scan for env references:
// explicit -f/--file values when present, otherwise the standard candidate
// names in cwd.
func composeFilesToScan(args []string, cwd string) []string {
	var files []string
	args = globalArgs(args)
	for i, a := range args {
		switch {
		case a == "-f" || a == "--file":
			if i+1 < len(args) {
				files = append(files, args[i+1])
			}
		case strings.HasPrefix(a, "-f="):
			files = append(files, strings.TrimPrefix(a, "-f="))
		case strings.HasPrefix(a, "--file="):
			files = append(files, strings.TrimPrefix(a, "--file="))
		}
	}
	if len(files) == 0 {
		files = []string{"compose.yaml", "compose.yml", "docker-compose.yml", "docker-compose.yaml"}
	}
	return files
}

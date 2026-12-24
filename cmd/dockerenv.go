package cmd

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
)

var word = regexp.MustCompile(`[A-Za-z_][A-Za-z0-9_]*`)

// forwardedEnv returns the names of the variables that the docker CLI in the
// VM needs. Everything in the VM can be read by privileged containers, so only
// those are passed that the arguments or the project's files mention, such as
// `-e NAME`, `--build-arg NAME` or ${NAME} in a compose file.
func forwardedEnv(args []string, cwd string, environ []string) (names []string) {
	mentioned := map[string]bool{}
	scan := func(s string) {
		for _, w := range word.FindAllString(s, -1) {
			mentioned[w] = true
		}
	}
	for _, a := range args {
		scan(a)
	}
	for _, f := range projectFiles(args, cwd) {
		if st, err := os.Stat(f); err == nil && st.Mode().IsRegular() && st.Size() < 1<<20 {
			data, _ := os.ReadFile(f)
			scan(string(data))
		}
	}
	for _, e := range environ {
		name, _, _ := strings.Cut(e, "=")
		switch name {
		case "", "PATH", "HOME", "PWD", "OLDPWD", "SHELL", "TMPDIR", "USER", "LOGNAME", "SHLVL", "_":
			continue // describe the Mac
		}
		// The CLI in the VM has its own DOCKER_HOST and the like.
		if strings.HasPrefix(name, "DOCKER_") && name != "DOCKER_DEFAULT_PLATFORM" && name != "DOCKER_BUILDKIT" {
			continue
		}
		if mentioned[name] || name == "TERM" || name == "NO_COLOR" || strings.HasPrefix(name, "DOCKER_") ||
			strings.HasPrefix(name, "COMPOSE_") || strings.HasPrefix(name, "BUILDKIT_") || strings.HasPrefix(name, "BUILDX_") {
			names = append(names, name)
		}
	}
	return names
}

// projectFiles returns the files in which a command may find variable names:
// those given by a flag, and for compose and bake everything that could be
// part of the project, since files can include others.
func projectFiles(args []string, cwd string) (files []string) {
	abs := func(p string) string {
		if filepath.IsAbs(p) {
			return p
		}
		return filepath.Join(cwd, p)
	}
	project := len(args) > 0 && (args[0] == "compose" || args[0] == "buildx" || args[0] == "stack")
	dirs := map[string]bool{}
	for i, a := range args {
		name, val, ok := strings.Cut(a, "=")
		if !ok && i+1 < len(args) {
			val = args[i+1]
		}
		switch name {
		case "-f", "--file", "--env-file":
			files = append(files, abs(val))
			dirs[filepath.Dir(abs(val))] = true
		case "--project-directory":
			dirs[abs(val)] = true
		}
	}
	if !project {
		return files
	}
	for _, f := range filepath.SplitList(os.Getenv("COMPOSE_FILE")) {
		files = append(files, abs(f))
		dirs[filepath.Dir(abs(f))] = true
	}
	// Compose looks for its file in the parent folders too.
	for d := cwd; ; d = filepath.Dir(d) {
		dirs[d] = true
		if found, _ := filepath.Glob(filepath.Join(d, "*compose*.y*ml")); len(found) > 0 || d == filepath.Dir(d) {
			break
		}
	}
	for d := range dirs {
		for _, pattern := range []string{"*.yml", "*.yaml", "*.hcl", "docker-bake*.json", ".env*"} {
			found, _ := filepath.Glob(filepath.Join(d, pattern))
			files = append(files, found...)
		}
	}
	return files
}

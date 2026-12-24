package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"regexp"
	"runtime"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/enginevm"
	"github.com/lunguini/gocker/internal/fsutil"
	"github.com/urfave/cli/v3"
)

type checkStatus int

const (
	statusOK checkStatus = iota
	statusWarn
	statusFail
)

type diagCheck struct {
	name   string
	detail string
	status checkStatus
}

// renderDiagnostics formats checks as an aligned pass/warn/fail list and
// reports overall health. Only failures mark the report unhealthy; warnings
// are advisory (e.g. the daemon not running is fine for CLI-only use).
func renderDiagnostics(checks []diagCheck) (out string, healthy bool) {
	healthy = true
	var b strings.Builder
	for _, c := range checks {
		var marker string
		switch c.status {
		case statusOK:
			marker = "✓"
		case statusWarn:
			marker = "!"
		case statusFail:
			marker = "✗"
			healthy = false
		}
		fmt.Fprintf(&b, "%s %-20s %s\n", marker, c.name, c.detail)
	}
	return b.String(), healthy
}

func newDoctorCmd() *cli.Command {
	return &cli.Command{
		Name:  "doctor",
		Usage: "Diagnose gocker configuration and environment",
		Action: func(ctx context.Context, cmd *cli.Command) error {
			checks := gatherDiagnostics(ctx)
			out, healthy := renderDiagnostics(checks)
			fmt.Print(out)
			if !healthy {
				fmt.Fprintln(os.Stderr, "\nSome checks failed — see the ✗ lines above.")
				return cli.Exit("", 1)
			}
			return nil
		},
	}
}

// recommendedCLIVersion is the oldest Apple container release without known
// security advisories at the time of writing (2026-12).
var recommendedCLIVersion = [3]int{1, 8, 0}

var cliVersionRE = regexp.MustCompile(`(\d+)\.(\d+)\.(\d+)`)

// checkCLIVersion warns about Apple container releases with known
// vulnerabilities. Advisory only: gocker itself still works with them.
func checkCLIVersion(versionOutput string) diagCheck {
	got, ok := parseCLIVersion(versionOutput)
	if !ok {
		return diagCheck{"Container version", "could not be determined", statusWarn}
	}
	if slices.Compare(got[:], recommendedCLIVersion[:]) < 0 {
		return diagCheck{"Container version", fmt.Sprintf("%s has known security issues; run 'gocker setup --update'", formatCLIVersion(got)), statusWarn}
	}
	return diagCheck{"Container version", formatCLIVersion(got), statusOK}
}

// imageListErrors returns what listing the images prints besides the list.
func imageListErrors(ctx context.Context, binary string) string {
	ctx, cancel := context.WithTimeout(ctx, 10*time.Second)
	defer cancel()
	var stderr strings.Builder
	cmd := exec.CommandContext(ctx, binary, "image", "list")
	cmd.Stderr = &stderr
	_ = cmd.Run()
	return stderr.String()
}

var unreadableImageRE = regexp.MustCompile(`(?m)^skipping unreadable image:.*"image": ([^\]\s]+)\]`)

// damagedImages finds the images that Apple's CLI skips because a part of them
// is missing. They cannot be run, and make deleting other images fail to free
// their space.
func damagedImages(listErrors string) (names []string) {
	for _, m := range unreadableImageRE.FindAllStringSubmatch(listErrors, -1) {
		names = append(names, m[1])
	}
	return names
}

// parseCLIVersion finds the first X.Y.Z in s.
func parseCLIVersion(s string) (v [3]int, ok bool) {
	m := cliVersionRE.FindStringSubmatch(s)
	if m == nil {
		return v, false
	}
	for i := range v {
		v[i], _ = strconv.Atoi(m[i+1])
	}
	return v, true
}

func formatCLIVersion(v [3]int) string {
	return fmt.Sprintf("%d.%d.%d", v[0], v[1], v[2])
}

func gatherDiagnostics(ctx context.Context) []diagCheck {
	var checks []diagCheck

	// Platform.
	checks = append(checks, diagCheck{"Platform", runtime.GOOS + "/" + runtime.GOARCH, statusOK})

	// Config: report path and whether it parses.
	cfgPath := config.Path()
	cfg, cfgErr := config.LoadFrom(cfgPath)
	if cfgErr != nil {
		checks = append(checks, diagCheck{"Config", fmt.Sprintf("%s (%v — using defaults)", cfgPath, cfgErr), statusFail})
	} else if _, err := os.Stat(cfgPath); err != nil {
		checks = append(checks, diagCheck{"Config", "no config file (using defaults)", statusWarn})
	} else {
		checks = append(checks, diagCheck{"Config", cfgPath, statusOK})
	}

	// Effective isolation mode.
	checks = append(checks, diagCheck{"Isolation mode", cfg.IsolationFor("", ""), statusOK})

	// Container binary resolution (macOS-oriented; nerdctl on Linux).
	if runtime.GOOS == "darwin" {
		path, source := engine.ResolveBinaryInfo(cfg.RuntimeBinary())
		if _, err := os.Stat(path); err == nil {
			checks = append(checks, diagCheck{"Container binary", fmt.Sprintf("%s (via %s)", path, source), statusOK})
			checks = append(checks, checkCLIVersion(cliVersionOutput(ctx, path)))
			if damaged := damagedImages(imageListErrors(ctx, path)); len(damaged) > 0 {
				checks = append(checks, diagCheck{"Images", "damaged: " + strings.Join(damaged, ", ") + "; pull them again or remove them with 'container image delete'", statusWarn})
			}
		} else {
			checks = append(checks, diagCheck{"Container binary", fmt.Sprintf("%s not found (via %s) — run 'gocker setup' or set runtimeBinary in config", path, source), statusFail})
		}
	}

	if cfg.UsesDockerEngine(cfg.Isolation) {
		return append(checks, engineDiagnostics(ctx, cfg)...)
	}

	// Daemon socket/pid health. fsutil.HomeDir os.Exit(1)s if $HOME can't be
	// resolved — acceptable here since doctor is only useful with a real home dir.
	dir := filepath.Join(fsutil.HomeDir(), ".gocker")
	sock := filepath.Join(dir, "gocker.sock")
	if _, err := os.Stat(sock); err == nil {
		checks = append(checks, diagCheck{"Daemon socket", sock + " (present)", statusOK})
	} else {
		checks = append(checks, diagCheck{"Daemon socket", "not running (start with 'gocker daemon start')", statusWarn})
	}

	return checks
}

// engineDiagnostics checks Docker Engine mode without starting anything.
func engineDiagnostics(ctx context.Context, cfg *config.Config) (checks []diagCheck) {
	add := func(name, detail string, status checkStatus) {
		checks = append(checks, diagCheck{name, detail, status})
	}
	st, err := enginevm.QueryStatus(ctx, socketPath())
	switch {
	case err != nil:
		add("Docker Engine", "not running (starts with the first command)", statusWarn)
	case st.Phase == enginevm.PhaseFailed:
		add("Docker Engine", "failed: "+st.Detail, statusFail)
	default:
		add("Docker Engine", st.Phase, statusOK)
	}
	if rt, err := engine.DetectRuntime(cfg.RuntimeBinary()); err == nil {
		vm := newEngineVM(cfg, rt)
		if state, _, err := vm.Inspect(ctx); err != nil {
			add("VM", err.Error(), statusFail)
		} else if vm.Outdated(ctx) {
			add("VM", "running with old settings; apply the new ones with 'gocker daemon restart --vm'", statusWarn)
		} else {
			add("VM", string(state), statusOK)
		}
	}
	for _, dir := range cfg.SharedVM.WorkspaceDirs {
		if _, err := os.Stat(dir); err != nil {
			add("Shared folder", dir+" does not exist", statusWarn)
		}
	}
	if cli := hostDockerCLI(); cli != "" {
		add("docker CLI", cli, statusOK)
	} else {
		add("docker CLI", "none on this Mac; 'gocker <command>' uses the one in the VM", statusOK)
	}
	switch host := os.Getenv("DOCKER_HOST"); host {
	case "", "unix://" + socketPath():
	default:
		add("DOCKER_HOST", host+" is not gocker, so plain 'docker' commands go elsewhere", statusWarn)
	}
	return checks
}

package cmd

import (
	"bufio"
	"context"
	"errors"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lunguini/gocker/engine"
)

// updateContainer updates Apple Container with whatever installed it:
// Homebrew, or Apple's signed package (which needs an administrator password).
// Everything that can fail early does so before the service is stopped.
func updateContainer(ctx context.Context, eng engine.Runtime, assumeYes bool) error {
	binary := eng.BinaryPath()
	current, ok := parseCLIVersion(cliVersionOutput(ctx, binary))
	if !ok {
		return fmt.Errorf("could not read the version of %s; run 'gocker setup' to install Apple Container", binary)
	}
	release, err := latestContainerRelease(ctx)
	if err != nil {
		return err
	}
	latest, ok := parseCLIVersion(release.TagName)
	if !ok {
		return fmt.Errorf("unexpected release version %q", release.TagName)
	}
	if slices.Compare(current[:], latest[:]) >= 0 {
		fmt.Printf("Apple Container %s is up to date.\n", formatCLIVersion(current))
		return nil
	}
	fmt.Printf("Updating Apple Container %s to %s (%s)\n", formatCLIVersion(current), formatCLIVersion(latest), binary)

	install := func() error { return runAttached(ctx, "brew", "upgrade", "container") }
	if !installedByHomebrew(binary) {
		pkg, err := downloadInstaller(ctx, release)
		if err != nil {
			return err
		}
		defer func() { _ = os.Remove(pkg) }()
		install = func() error { return runInstaller(ctx, pkg) }
	}

	_, _, statusErr := eng.Exec(ctx, "system", "status")
	wasRunning := statusErr == nil
	if wasRunning {
		if err := confirmStop(ctx, eng, assumeYes); err != nil {
			return err
		}
		if err := eng.ExecInteractive(ctx, "system", "stop"); err != nil {
			return fmt.Errorf("stopping Apple Container: %w", err)
		}
	}

	installErr := install()
	// Bring the service back even if the update failed.
	if wasRunning {
		if err := eng.ExecInteractive(ctx, "system", "start"); err != nil {
			return errors.Join(installErr, fmt.Errorf("starting Apple Container again: %w", err))
		}
	}
	if installErr != nil {
		return fmt.Errorf("update failed: %w", installErr)
	}

	// An update keeps the Linux kernel of the first install; fetch the one this
	// release was made for. That needs the service, so only do it if it was up.
	if wasRunning {
		if err := eng.ExecInteractive(ctx, "system", "kernel", "set", "--recommended"); err != nil {
			fmt.Fprintf(os.Stderr, "Warning: could not install the recommended kernel: %v\n", err)
		}
	} else {
		fmt.Println("To also update the Linux kernel, start the service and run: container system kernel set --recommended")
	}

	now, _ := parseCLIVersion(cliVersionOutput(ctx, binary))
	if slices.Compare(now[:], latest[:]) < 0 {
		return fmt.Errorf("%s still reports %s after the update", binary, formatCLIVersion(now))
	}
	fmt.Printf("Apple Container is now %s.\n", formatCLIVersion(now))
	return nil
}

// installedByHomebrew reports whether binary is a link into Homebrew's Cellar.
func installedByHomebrew(binary string) bool {
	resolved, err := filepath.EvalSymlinks(binary)
	return err == nil && strings.Contains(resolved, "/Cellar/container/")
}

// confirmStop asks before an update stops running containers.
func confirmStop(ctx context.Context, eng engine.Runtime, assumeYes bool) error {
	if assumeYes {
		return nil
	}
	// The host runtime is asked directly, so this includes gocker's VMs.
	running, err := eng.ContainerList(ctx, false)
	if err != nil {
		return fmt.Errorf("listing running containers: %w", err)
	}
	if len(running) == 0 {
		return nil
	}
	names := make([]string, 0, len(running))
	for _, c := range running {
		names = append(names, c.Name)
	}
	fmt.Fprintf(os.Stderr, "This stops %d running container(s): %s\nContinue? [y/N] ", len(names), strings.Join(names, ", "))
	line, _ := bufio.NewReader(os.Stdin).ReadString('\n')
	switch strings.ToLower(strings.TrimSpace(line)) {
	case "y", "yes":
		return nil
	}
	return errors.New("update cancelled (use --yes to skip this question)")
}

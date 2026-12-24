package main

import (
	"errors"
	"fmt"
	"io/fs"
	"log"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strings"
	"syscall"
	"time"

	"golang.org/x/sys/unix"
)

// runInit prepares the VM, then keeps Docker Engine running until the VM is
// told to stop.
func runInit(engineArgs []string) error {
	log.SetFlags(log.LstdFlags | log.LUTC)
	log.SetPrefix("vmagent: ")
	if err := clearRuntimeState(); err != nil {
		log.Printf("containers may not come back after a crash: %v", err)
	}
	aliasMacPaths()
	tuneKernel()
	go watchNetworkCard()

	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	return superviseEngine(engineArgs, stop)
}

// engineConfig is the user's ~/.gocker/daemon.json.
const engineConfig = "/gocker/daemon.json"

// superviseEngine restarts dockerd when it dies. It must not take the VM with
// it: the link, and with it every client, would go down as well.
func superviseEngine(args []string, stop <-chan os.Signal) error {
	if _, err := os.Stat(engineConfig); err == nil {
		args = append(args, "--config-file="+engineConfig)
	}
	backoff := time.Second
	for {
		started := time.Now()
		cmd := exec.Command("dockerd-entrypoint.sh", append([]string{"dockerd"}, args...)...)
		cmd.Env = append(os.Environ(), "DOCKER_TLS_CERTDIR=")
		cmd.Stdout, cmd.Stderr = os.Stdout, os.Stderr
		if err := cmd.Start(); err != nil {
			return fmt.Errorf("starting dockerd: %w", err)
		}
		exited := make(chan error, 1)
		ended := make(chan struct{})
		go func() { exited <- cmd.Wait(); close(ended) }()
		go watchEngine(ended)

		select {
		case <-stop:
			log.Print("stopping Docker Engine")
			_ = cmd.Process.Signal(syscall.SIGTERM)
			select {
			case <-exited: //nolint:errcheck // how it ended no longer matters
			case <-time.After(40 * time.Second): // Apple kills the VM later anyway
				log.Print("Docker Engine did not stop in time")
			}
			unix.Sync()
			return nil
		case err := <-exited:
			if time.Since(started) > time.Minute {
				backoff = time.Second
			}
			log.Printf("Docker Engine exited (%v), restarting in %s", err, backoff)
			select {
			case <-stop:
				return nil
			case <-time.After(backoff):
			}
			backoff = min(2*backoff, 30*time.Second)
		}
	}
}

// watchEngine ends a dockerd that has stopped answering, so that it is started
// again. A mere ping without an answer for minutes is a deadlock.
func watchEngine(ended <-chan struct{}) {
	const limit = 3 * time.Minute
	var last time.Time // of the last answer; starting up may take any time
	for {
		select {
		case <-ended:
			return
		case <-time.After(10 * time.Second):
		}
		switch {
		case pingEngine(30 * time.Second):
			last = time.Now()
		case !last.IsZero() && time.Since(last) > limit:
			log.Printf("Docker Engine has not answered for %s, restarting it", limit)
			_ = exec.Command("pkill", "-9", "-x", "dockerd").Run()
			return
		}
	}
}

// clearRuntimeState puts /run in memory, as on any Linux machine. The VM's
// root disk keeps it across restarts, and after a crash the engine then takes
// the old state of a container for a running one and cannot start it.
func clearRuntimeState() error {
	if err := unix.Mount("tmpfs", "/run", "tmpfs", unix.MS_NOSUID|unix.MS_NODEV, "mode=755"); err != nil {
		return fmt.Errorf("mounting /run: %w", err)
	}
	return nil
}

// aliasMacPaths makes macOS's symlinked directories work inside the VM. The
// host mounts the real ones (/private/...), but clients also send /tmp/x.
func aliasMacPaths() {
	for _, dir := range []string{"/tmp", "/var/folders"} {
		real := "/private" + dir
		if _, err := os.Stat(real); err != nil {
			continue
		}
		if err := os.MkdirAll(dir, 0o755); err != nil {
			log.Printf("creating %s: %v", dir, err)
			continue
		}
		if err := unix.Mount(real, dir, "", unix.MS_BIND|unix.MS_REC, ""); err != nil {
			log.Printf("mounting %s on %s: %v", real, dir, err)
		}
	}
}

// tuneKernel raises limits that common images run into.
func tuneKernel() {
	for key, val := range map[string]string{
		// Below macOS's own ephemeral range (49152+), so that a port Docker
		// picks is free on the Mac too.
		"net/ipv4/ip_local_port_range":  "32768 49151",
		"fs/inotify/max_user_watches":   "1048576", // file watchers
		"fs/inotify/max_user_instances": "8192",
		"vm/max_map_count":              "262144", // Elasticsearch, OpenSearch
	} {
		if err := os.WriteFile("/proc/sys/"+key, []byte(val), 0o644); err != nil {
			log.Printf("setting %s: %v", key, err)
		}
	}
}

// watchNetworkCard repairs a fault in Apple's virtual network: under heavy
// parallel traffic the transmit queue of the VM's card stalls for good, and
// the VM is unreachable until the link is reset. The kernel counts it.
func watchNetworkCard() {
	const dev = "eth0"
	var last string
	for ; ; time.Sleep(2 * time.Second) {
		n, err := txTimeouts(dev)
		if err != nil {
			if !errors.Is(err, fs.ErrNotExist) {
				log.Printf("reading %s state: %v", dev, err)
			}
			continue
		}
		if last != "" && n != last {
			log.Printf("%s stalled, resetting the link", dev)
			if err := resetLink(dev); err != nil {
				log.Printf("resetting %s: %v", dev, err)
			}
		}
		last = n
	}
}

func txTimeouts(dev string) (string, error) {
	files, _ := filepath.Glob("/sys/class/net/" + dev + "/queues/tx-*/tx_timeout")
	if len(files) == 0 {
		return "", fs.ErrNotExist
	}
	var all []string
	for _, f := range files {
		b, err := os.ReadFile(f)
		if err != nil {
			return "", err
		}
		all = append(all, strings.TrimSpace(string(b)))
	}
	return strings.Join(all, ","), nil
}

// resetLink takes dev down and up, and restores the routes that drops.
func resetLink(dev string) error {
	out, err := exec.Command("ip", "route", "show", "dev", dev).Output()
	if err != nil {
		return fmt.Errorf("saving routes: %w", err)
	}
	for _, state := range []string{"down", "up"} {
		if err := exec.Command("ip", "link", "set", dev, state).Run(); err != nil {
			return fmt.Errorf("link %s: %w", state, err)
		}
	}
	// Directly connected routes first, the default route needs them.
	var viaGateway [][]string
	for line := range strings.Lines(string(out)) {
		r := append(strings.Fields(line), "dev", dev)
		if strings.Contains(line, " via ") {
			viaGateway = append(viaGateway, r)
			continue
		}
		_ = exec.Command("ip", append([]string{"route", "replace"}, r...)...).Run() // usually restored by the kernel
	}
	for _, r := range viaGateway {
		if out, err := exec.Command("ip", append([]string{"route", "replace"}, r...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("restoring route %v: %s", r, strings.TrimSpace(string(out)))
		}
	}
	return nil
}

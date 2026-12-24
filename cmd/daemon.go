package cmd

import (
	"context"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strconv"
	"strings"
	"syscall"
	"time"

	"github.com/lunguini/gocker/api"
	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/internal/fsutil"
	"github.com/lunguini/gocker/sharedvm"
	"github.com/urfave/cli/v3"
)

func gockerDir() string {
	// fsutil.HomeDir os.Exit(1)s if $HOME can't be resolved — acceptable
	// here since every daemon/CLI path needs ~/.gocker to do anything useful.
	return filepath.Join(fsutil.HomeDir(), ".gocker")
}

func daemonPIDPath() string { return filepath.Join(gockerDir(), "daemon.pid") }
func daemonLogPath() string { return filepath.Join(gockerDir(), "daemon.log") }

// readDaemonPID reads and parses the daemon pidfile, returning ok=false if
// the file is missing or unparsable.
func readDaemonPID(pidPath string) (pid int, ok bool) {
	data, err := os.ReadFile(pidPath)
	if err != nil {
		return 0, false
	}
	pid, err = strconv.Atoi(strings.TrimSpace(string(data)))
	if err != nil {
		return 0, false
	}
	return pid, true
}

// daemonProcessAlive reports whether pid refers to a live process, using a
// signal-0 probe (same check `daemon status` already relies on).
func daemonProcessAlive(pid int) bool {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return false
	}
	return proc.Signal(syscall.Signal(0)) == nil
}

// daemonProcessLooksLikeGocker is a best-effort identity check to avoid
// signaling an unrelated process that has reused the pid (e.g. after a
// reboot). It is not foolproof, but it's a cheap guard with no extra deps.
func daemonProcessLooksLikeGocker(pid int) bool {
	out, err := exec.Command("ps", "-p", strconv.Itoa(pid), "-o", "comm=").Output()
	if err != nil {
		return false
	}
	name := strings.ToLower(strings.TrimSpace(string(out)))
	return strings.Contains(name, "gocker")
}

// spawnDaemon runs this binary as a background daemon. Its output goes to the
// log, or a crash would leave no trace.
func spawnDaemon(socket string) error {
	exe, err := os.Executable()
	if err != nil {
		return fmt.Errorf("finding executable: %w", err)
	}
	if err := os.MkdirAll(gockerDir(), 0o755); err != nil {
		return err
	}
	if st, err := os.Stat(daemonLogPath()); err == nil && st.Size() > 10<<20 {
		_ = os.Rename(daemonLogPath(), daemonLogPath()+".1")
	}
	logFile, err := os.OpenFile(daemonLogPath(), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	defer func() { _ = logFile.Close() }()
	args := []string{exe, "daemon", "start", "--foreground"}
	if socket != socketPath() {
		args = append(args, "--socket", socket)
	}
	proc, err := os.StartProcess(exe, args, &os.ProcAttr{
		Dir:   "/",
		Env:   os.Environ(),
		Files: []*os.File{nil, logFile, logFile},
		Sys:   &syscall.SysProcAttr{Setsid: true},
	})
	if err != nil {
		return fmt.Errorf("starting daemon: %w", err)
	}
	return proc.Release()
}

// stopDaemonProcess ends the daemon and waits until it is gone.
func stopDaemonProcess(pid int) error {
	proc, err := os.FindProcess(pid)
	if err != nil {
		return fmt.Errorf("finding process: %w", err)
	}
	if err := proc.Signal(syscall.SIGTERM); err != nil {
		return fmt.Errorf("stopping daemon: %w", err)
	}
	for range 100 {
		if !daemonProcessAlive(pid) {
			return nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return proc.Kill()
}

// newDaemonCmd takes both runtimes: the API serves eng (which may proxy into
// the shared VM), while the VM itself can only be managed through hostRT.
// Managing the VM through eng sent the commands into the VM they were about,
// and `vm rm` / `vm update` deadlocked on the VM's own lifecycle lock.
func newDaemonCmd(eng, hostRT engine.Runtime) *cli.Command {
	if cfg := config.Load(); cfg.UsesDockerEngine(cfg.Isolation) {
		return newEngineDaemonCmd(cfg, hostRT)
	}
	return &cli.Command{
		Name:  "daemon",
		Usage: "Manage the gocker API daemon",
		Commands: []*cli.Command{
			{
				Name:  "start",
				Usage: "Start the API daemon",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "foreground", Usage: "Run in foreground"},
					&cli.StringFlag{Name: "socket", Aliases: []string{"s"}, Usage: "Socket path (default: ~/.gocker/gocker.sock)"},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					dir := gockerDir()
					_ = os.MkdirAll(dir, 0755)

					pidPath := daemonPIDPath()
					socketPath := cmd.String("socket")
					if socketPath == "" {
						socketPath = filepath.Join(dir, "gocker.sock")
					}

					if existingPID, ok := readDaemonPID(pidPath); ok && daemonProcessAlive(existingPID) {
						return fmt.Errorf("daemon already running (pid %d); run 'gocker daemon stop' first", existingPID)
					}

					if cmd.Bool("foreground") {
						pid := os.Getpid()
						if err := fsutil.WriteFileAtomic(pidPath, []byte(strconv.Itoa(pid)), 0644); err != nil {
							return fmt.Errorf("writing pid file: %w", err)
						}
						defer func() { _ = os.Remove(pidPath) }()
						defer func() { _ = os.Remove(socketPath) }()

						logPath := filepath.Join(dir, "daemon.log")
						logger, err := api.NewLogger(5, logPath)
						if err != nil {
							return fmt.Errorf("setting up logger: %w", err)
						}
						defer logger.Close()

						fmt.Fprintf(os.Stderr, "Starting gocker daemon (pid %d)\n", pid)
						fmt.Fprintf(os.Stderr, "Listening on %s\n", socketPath)
						fmt.Fprintf(os.Stderr, "Logging to %s\n", logPath)
						// Print blank lines to reserve space for the rolling display
						for range 5 {
							fmt.Fprintln(os.Stderr)
						}

						srv := api.NewServer(eng, socketPath, cmd.Root().Version)
						srv.SetLogger(logger)
						return srv.ListenAndServe(ctx)
					}

					if err := spawnDaemon(socketPath); err != nil {
						return err
					}
					fmt.Printf("Daemon started\nSocket: %s\n", socketPath)
					return nil
				},
			},
			{
				Name:  "stop",
				Usage: "Stop the API daemon",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					pidPath := filepath.Join(gockerDir(), "daemon.pid")
					pid, ok := readDaemonPID(pidPath)
					if !ok {
						return fmt.Errorf("daemon not running (no pid file)")
					}
					if !daemonProcessAlive(pid) {
						_ = os.Remove(pidPath)
						return fmt.Errorf("daemon not running (stale pid file removed)")
					}
					// Guard against PID reuse (e.g. after a reboot): refuse to
					// signal a process that no longer looks like gocker.
					if !daemonProcessLooksLikeGocker(pid) {
						return fmt.Errorf("pid %d in %s does not look like a gocker process (possible pid reuse); refusing to signal it — remove the pid file manually if you're sure the daemon isn't running", pid, pidPath)
					}
					if err := stopDaemonProcess(pid); err != nil {
						return err
					}
					_ = os.Remove(pidPath)
					fmt.Println("Daemon stopped")
					return nil
				},
			},
			{
				Name:  "status",
				Usage: "Show daemon status",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					pidPath := filepath.Join(gockerDir(), "daemon.pid")
					pid, ok := readDaemonPID(pidPath)
					if !ok {
						fmt.Println("Daemon is not running")
						return nil
					}
					if !daemonProcessAlive(pid) {
						fmt.Println("Daemon is not running (stale pid file)")
						return nil
					}
					socketPath := filepath.Join(gockerDir(), "gocker.sock")
					fmt.Printf("Daemon is running (pid %d)\n", pid)
					fmt.Printf("Socket: %s\n", socketPath)

					// Show shared VM status if configured
					cfg := config.Load()
					if cfg.Isolation == "hybrid" || cfg.Isolation == "shared" {
						vmMgr := sharedvm.NewManager(hostRT, cfg.SharedVM)
						vmStatus := vmMgr.Status(ctx)
						if vmStatus == "" {
							vmStatus = "not created"
						}
						fmt.Printf("Shared VM: %s\n", vmStatus)
					}
					return nil
				},
			},
			{
				Name:  "vm",
				Usage: "Manage the shared VM",
				Commands: []*cli.Command{
					{
						Name:  "status",
						Usage: "Show shared VM status",
						Action: func(ctx context.Context, cmd *cli.Command) error {
							cfg := config.Load()
							vmMgr := sharedvm.NewManager(hostRT, cfg.SharedVM)
							status := vmMgr.Status(ctx)
							if status == "" {
								fmt.Println("Shared VM is not created")
							} else {
								fmt.Printf("Shared VM is %s\n", status)
							}
							fmt.Printf("Isolation mode: %s\n", cfg.Isolation)
							return nil
						},
					},
					{
						Name:  "stop",
						Usage: "Stop the shared VM",
						Action: func(ctx context.Context, cmd *cli.Command) error {
							cfg := config.Load()
							vmMgr := sharedvm.NewManager(hostRT, cfg.SharedVM)
							return vmMgr.Stop(ctx)
						},
					},
					{
						Name:  "rm",
						Usage: "Remove the shared VM",
						Action: func(ctx context.Context, cmd *cli.Command) error {
							cfg := config.Load()
							vmMgr := sharedvm.NewManager(hostRT, cfg.SharedVM)
							if err := vmMgr.ConfirmDiscard(ctx, "removing the shared VM"); err != nil {
								return err
							}
							return vmMgr.Remove(ctx)
						},
					},
					{
						Name:  "update",
						Usage: "Pull the latest base image and recreate the shared VM",
						Action: func(ctx context.Context, cmd *cli.Command) error {
							cfg := config.Load()
							vmMgr := sharedvm.NewManager(hostRT, cfg.SharedVM)

							if err := vmMgr.ConfirmDiscard(ctx, "updating the shared VM"); err != nil {
								return err
							}

							// Pull first: if this fails, the current VM stays.
							image := cfg.SharedVM.Image
							if image == "" {
								image = config.Defaults().SharedVM.Image
							}
							fmt.Printf("Pulling %s...\n", image)
							if err := hostRT.ImagePull(ctx, image, engine.ImagePullOpts{}); err != nil {
								return fmt.Errorf("pulling base image: %w", err)
							}

							if err := vmMgr.Remove(ctx); err != nil {
								return err
							}

							// Recreate VM
							fmt.Println("Recreating shared VM...")
							return vmMgr.EnsureRunning(ctx)
						},
					},
				},
			},
		},
	}
}

package cmd

import (
	"context"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"syscall"

	"github.com/urfave/cli/v3"
	"golang.org/x/term"

	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/enginevm"
	"github.com/lunguini/gocker/internal/fsutil"
)

// newEngineDaemonCmd is `gocker daemon` when Docker Engine runs in the VM.
func newEngineDaemonCmd(cfg *config.Config, rt engine.Runtime) *cli.Command {
	vm := newEngineVM(cfg, rt)
	return &cli.Command{
		Name:  "daemon",
		Usage: "Manage Docker Engine and its VM",
		Commands: []*cli.Command{
			{
				Name:  "start",
				Usage: "Start the daemon and the VM",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "foreground", Usage: "Run in foreground"},
					&cli.BoolFlag{Name: "at-login", Hidden: true}, // set by autostart
					&cli.StringFlag{Name: "socket", Aliases: []string{"s"}, Usage: "Socket path (default: ~/.gocker/gocker.sock)"},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					if cmd.Bool("foreground") {
						err := runEngineDaemon(ctx, cfg, vm, cmd.Root().Version, cmd.String("socket"))
						if errors.Is(err, errDaemonRunning) && cmd.Bool("at-login") {
							return nil // launchd would try again and again
						}
						return err
					}
					if s := cmd.String("socket"); s != "" && s != socketPath() {
						return errors.New("--socket needs --foreground")
					}
					if err := ensureDocker(ctx, cmd.Root().Version); err != nil {
						return err
					}
					fmt.Printf("Docker Engine is running\nSocket: %s\n", socketPath())
					return nil
				},
			},
			{
				Name:  "stop",
				Usage: "Stop the containers, the VM and the daemon",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					if err := stopEngineDaemon(); err != nil {
						return err
					}
					if err := vm.Stop(ctx); err != nil {
						return err
					}
					fmt.Println("Stopped")
					return nil
				},
			},
			{
				Name:  "restart",
				Usage: "Restart the daemon; containers keep running",
				Flags: []cli.Flag{&cli.BoolFlag{Name: "vm", Usage: "Restart the VM too, which applies changed settings"}},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					if err := stopEngineDaemon(); err != nil {
						return err
					}
					if cmd.Bool("vm") {
						if err := vm.Stop(ctx); err != nil {
							return err
						}
					}
					if err := ensureDocker(ctx, cmd.Root().Version); err != nil {
						return err
					}
					fmt.Println("Docker Engine is running")
					return nil
				},
			},
			{
				Name:   "status",
				Usage:  "Show the state of the daemon and the VM",
				Action: func(ctx context.Context, _ *cli.Command) error { return printEngineStatus(ctx, vm) },
			},
			newAutostartCmd(),
			{
				Name:   "watch-files",
				Hidden: true, // child process of the daemon
				Action: func(_ context.Context, cmd *cli.Command) error {
					return enginevm.WatchFiles(cmd.Args().Slice(), os.Stdin, os.Stdout)
				},
			},
			{
				Name:  "vm",
				Usage: "Manage the VM",
				Commands: []*cli.Command{
					{
						Name:   "status",
						Usage:  "Show the state of the daemon and the VM",
						Action: func(ctx context.Context, _ *cli.Command) error { return printEngineStatus(ctx, vm) },
					},
					{
						Name:  "logs",
						Usage: "Show the last messages of Docker Engine",
						Flags: []cli.Flag{&cli.IntFlag{Name: "tail", Aliases: []string{"n"}, Value: 100}},
						Action: func(ctx context.Context, cmd *cli.Command) error {
							fmt.Println(vm.Logs(ctx, cmd.Int("tail")))
							return nil
						},
					},
					{
						Name:  "shell",
						Usage: "Open a shell in the VM",
						Action: func(context.Context, *cli.Command) error {
							args := []string{"container", "exec", "-i"}
							if term.IsTerminal(int(os.Stdin.Fd())) {
								args = append(args, "-t")
							}
							return syscall.Exec(rt.BinaryPath(), append(args, vm.Spec.Name(), "sh"), os.Environ())
						},
					},
					{
						Name:  "rm",
						Usage: "Delete the VM with all images, containers and volumes",
						Flags: []cli.Flag{&cli.BoolFlag{Name: "keep-data", Usage: "Delete only the VM; the next start recreates it with everything in place"}},
						Action: func(ctx context.Context, cmd *cli.Command) error {
							data := !cmd.Bool("keep-data")
							if data {
								if err := confirm("This deletes all Docker images, containers and volumes."); err != nil {
									return err
								}
							}
							if err := stopEngineDaemon(); err != nil {
								return err
							}
							if err := vm.Delete(ctx, data); err != nil {
								return err
							}
							fmt.Println("VM deleted")
							return nil
						},
					},
				},
			},
		},
	}
}

func runEngineDaemon(ctx context.Context, cfg *config.Config, vm *enginevm.VM, version, socket string) error {
	if socket == "" {
		socket = socketPath()
	}
	if err := os.MkdirAll(gockerDir(), 0o755); err != nil {
		return err
	}
	// Held for the daemon's lifetime: two daemons would fight over the ports.
	unlock, err := tryLock(filepath.Join(gockerDir(), "daemon.lock"))
	if err != nil {
		return err
	}
	defer unlock()
	if err := fsutil.WriteFileAtomic(daemonPIDPath(), []byte(strconv.Itoa(os.Getpid())), 0o644); err != nil {
		return fmt.Errorf("writing pid file: %w", err)
	}
	defer func() { _ = os.Remove(daemonPIDPath()) }()

	l, err := enginevm.Listen(socket)
	if err != nil {
		return err
	}
	ctx, cancel := signal.NotifyContext(ctx, syscall.SIGTERM, syscall.SIGINT)
	defer cancel()
	// Containers get the VM's socket when they mount any of these names.
	sockets := []string{socket, "/var/run/docker.sock", filepath.Join(fsutil.HomeDir(), ".docker", "run", "docker.sock")}
	d := enginevm.NewDaemon(vm, version, sockets)
	if cfg.SharedVM.FileEvents == nil || *cfg.SharedVM.FileEvents {
		exe, err := os.Executable()
		if err != nil {
			return err
		}
		d.WatchFiles(func(dirs []string) *exec.Cmd {
			return exec.Command(exe, append([]string{"daemon", "watch-files", "--"}, dirs...)...)
		})
	}
	return d.Serve(ctx, l)
}

var errDaemonRunning = errors.New("the gocker daemon is already running")

func tryLock(path string) (unlock func(), err error) {
	f, err := os.OpenFile(path, os.O_CREATE|os.O_RDWR, 0o600)
	if err != nil {
		return nil, err
	}
	if err := syscall.Flock(int(f.Fd()), syscall.LOCK_EX|syscall.LOCK_NB); err != nil {
		_ = f.Close()
		return nil, errDaemonRunning
	}
	return func() { _ = f.Close() }, nil
}

// stopEngineDaemon stops the daemon if it runs.
func stopEngineDaemon() error {
	pid, ok := readDaemonPID(daemonPIDPath())
	if !ok || !daemonProcessAlive(pid) || !daemonProcessLooksLikeGocker(pid) {
		return nil
	}
	return stopDaemonProcess(pid)
}

func printEngineStatus(ctx context.Context, vm *enginevm.VM) error {
	st, err := enginevm.QueryStatus(ctx, socketPath())
	switch {
	case err != nil:
		fmt.Println("Daemon:  not running")
	case st.Detail != "":
		fmt.Printf("Daemon:  running, %s (%s)\n", st.Phase, st.Detail)
	default:
		fmt.Printf("Daemon:  running, %s\n", st.Phase)
	}
	state, _, err := vm.Inspect(ctx)
	if err != nil {
		return err
	}
	fmt.Printf("VM:      %s\n", state)
	fmt.Printf("Socket:  %s\n", socketPath())
	if vm.Outdated(ctx) {
		fmt.Println("Settings have changed. Apply them with: gocker daemon restart --vm")
	}
	return nil
}

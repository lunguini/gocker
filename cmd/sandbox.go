package cmd

import (
	"context"
	"fmt"
	"os"
	"path/filepath"
	"slices"
	"strings"

	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/format"
	"github.com/lunguini/gocker/sandbox"
	"github.com/lunguini/gocker/sandbox/guard"
	"github.com/urfave/cli/v3"
)

func newSandboxCmd(eng engine.Runtime) *cli.Command {
	mgr := sandbox.NewManager(eng)

	return &cli.Command{
		Name:  "sandbox",
		Usage: "AI agent sandboxing with hardware-level isolation",
		Commands: []*cli.Command{
			{
				Name:      "run",
				Usage:     "Create and run an agent sandbox",
				ArgsUsage: "AGENT [WORKSPACE]",
				Flags: []cli.Flag{
					&cli.StringFlag{Name: "name", Usage: "Custom sandbox name"},
					&cli.StringFlag{Name: "network-policy", Value: "allow", Usage: "allow: unrestricted internet; deny: only --allow-host, enforced outside the VM"},
					&cli.StringSliceFlag{Name: "allow-host", Usage: "Host to allow with --network-policy deny: example.com, *.example.com, example.com:8443, or a preset (" + strings.Join(guard.Presets(), ", ") + ")"},
					&cli.StringSliceFlag{Name: "env", Aliases: []string{"e"}, Usage: "Additional environment variables"},
					&cli.StringFlag{Name: "image", Usage: "Override template image"},
					&cli.StringFlag{Name: "entrypoint", Usage: "Override entry command"},
					&cli.BoolFlag{Name: "detach", Aliases: []string{"d"}, Usage: "Leave the sandbox running in the background; with --entrypoint, run that command there"},
					&cli.BoolFlag{Name: "sync-config", Value: true, Usage: "Copy the agent's settings into the sandbox, without secrets"},
					&cli.BoolFlag{Name: "sync-state", Value: true, Usage: "Copy preferences from ~/.claude.json into the sandbox"},
					&cli.StringFlag{Name: "memory", Aliases: []string{"m"}, Value: "4G", Usage: "Memory of the sandbox"},
					&cli.IntFlag{Name: "cpus", Aliases: []string{"c"}, Usage: "CPUs of the sandbox"},
					&cli.BoolFlag{Name: "no-managed-settings", Usage: "Skip mounting enterprise managed settings"},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					agent := cmd.Args().First()
					if agent == "" {
						return cli.Exit("requires an agent: claude, codex, gemini or custom", 1)
					}

					workspace := cmd.Args().Get(1)
					if workspace == "" {
						var err error
						workspace, err = os.Getwd()
						if err != nil {
							return err
						}
					}
					workspace, _ = filepath.Abs(workspace)
					// An agent with access to the parent folder may have put the
					// link there.
					if st, err := os.Lstat(workspace); err == nil && st.Mode()&os.ModeSymlink != 0 {
						target, err := filepath.EvalSymlinks(workspace)
						if err != nil {
							return err
						}
						if err := confirm(fmt.Sprintf("%s is a link. The sandbox will get full access to %s.", workspace, target)); err != nil {
							return err
						}
					}
					if real, err := filepath.EvalSymlinks(workspace); err == nil {
						workspace = real
					} else {
						return err
					}

					networkPolicy := cmd.String("network-policy")
					if networkPolicy != "allow" && networkPolicy != "deny" {
						return cli.Exit(fmt.Sprintf("invalid --network-policy %q: must be \"allow\" or \"deny\"", networkPolicy), 1)
					}
					if networkPolicy == "allow" && len(cmd.StringSlice("allow-host")) > 0 {
						return cli.Exit("--allow-host needs --network-policy deny", 1)
					}

					name := cmd.String("name")
					if name == "" {
						name = sandbox.DefaultName(agent, workspace)
					}

					cfg := config.Load()
					opts := sandbox.RunOptions{
						Name:            name,
						Agent:           agent,
						Workspace:       workspace,
						NetworkPolicy:   cmd.String("network-policy"),
						AllowedHosts:    cmd.StringSlice("allow-host"),
						ExtraEnv:        cmd.StringSlice("env"),
						ImageOverride:   cmd.String("image"),
						EntryOverride:   cmd.String("entrypoint"),
						Detach:          cmd.Bool("detach"),
						SyncConfig:      cmd.Bool("sync-config"),
						SyncState:       cmd.Bool("sync-state"),
						SyncSession:     agent == "claude" && cfg.SyncClaudeSession(),
						ManagedSettings: !cmd.Bool("no-managed-settings"),
						Memory:          cmd.String("memory"),
						CPUs:            cmd.Int("cpus"),
						PolicySet:       cmd.IsSet("network-policy"),
					}

					return mgr.Run(ctx, opts)
				},
			},
			{
				Name:    "ls",
				Aliases: []string{"list"},
				Usage:   "List sandboxes",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					if cmd.Args().Len() > 0 {
						return cli.Exit("unexpected arguments: "+strings.Join(cmd.Args().Slice(), " "), 2)
					}
					// Verify live status via a cheap inspect per sandbox rather
					// than trusting last-known state, which goes stale if a
					// sandbox exits/crashes outside gocker's control.
					sandboxes, err := mgr.ListLive(ctx)
					if err != nil && len(sandboxes) == 0 {
						return err
					}
					if err != nil {
						fmt.Fprintf(os.Stderr, "Warning: %v\n", err)
					}
					if cmd.Root().String("format") == "json" {
						return format.JSON(os.Stdout, sandboxes)
					}
					headers := []string{"NAME", "AGENT", "STATUS", "WORKSPACE", "CONTAINER"}
					var rows [][]string
					for _, s := range sandboxes {
						rows = append(rows, []string{
							s.Name,
							s.Agent,
							s.Status,
							s.Workspace,
							format.TruncateID(s.ContainerID),
						})
					}
					format.Table(os.Stdout, headers, rows)
					return nil
				},
			},
			{
				Name:      "stop",
				Usage:     "Stop a sandbox",
				ArgsUsage: "NAME",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					name := cmd.Args().First()
					if name == "" {
						return cli.Exit("requires sandbox name", 1)
					}
					if err := mgr.Stop(ctx, name); err != nil {
						return err
					}
					fmt.Println(name)
					return nil
				},
			},
			{
				Name:      "rm",
				Aliases:   []string{"remove"},
				Usage:     "Remove a sandbox",
				ArgsUsage: "NAME",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "force", Aliases: []string{"f"}, Hidden: true}, // habit from docker rm
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					name := cmd.Args().First()
					if name == "" {
						return cli.Exit("requires sandbox name", 1)
					}
					if err := mgr.Remove(ctx, name); err != nil {
						return err
					}
					fmt.Println(name)
					return nil
				},
			},
			{
				Name:      "attach",
				Usage:     "Attach to a running sandbox",
				ArgsUsage: "NAME",
				Action: func(ctx context.Context, cmd *cli.Command) error {
					name := cmd.Args().First()
					if name == "" {
						return cli.Exit("requires sandbox name", 1)
					}
					return mgr.Attach(ctx, name)
				},
			},
			{
				Name:            "exec",
				Usage:           "Run a command in a sandbox",
				ArgsUsage:       "[-it] [-u USER] [-w DIR] [-e NAME=VALUE] NAME COMMAND [ARG...]",
				SkipFlagParsing: true,
				Action: func(ctx context.Context, cmd *cli.Command) error {
					opts, rest, err := parseExecArgs(cmd.Args().Slice())
					if err != nil {
						return err
					}
					if len(rest) < 2 {
						return cli.Exit("requires a sandbox name and a command", 1)
					}
					if slices.Contains(opts.Flags, "-d") { // the VM stops with the last session
						return cli.Exit("sandbox exec cannot detach; run the command in the background of 'gocker sandbox attach', or use 'gocker sandbox run --detach --entrypoint'", 1)
					}
					return mgr.Exec(ctx, rest[0], opts, rest[1:])
				},
			},
			{
				Name:      "allow",
				Usage:     "Allow a sandbox to reach more hosts",
				ArgsUsage: "NAME HOST...",
				Action: func(_ context.Context, cmd *cli.Command) error {
					if cmd.Args().Len() < 2 {
						return cli.Exit("requires a sandbox name and at least one host", 1)
					}
					return mgr.Allow(cmd.Args().First(), cmd.Args().Tail())
				},
			},
			{
				Name:      "network",
				Usage:     "Show the connections a sandbox made or was denied",
				ArgsUsage: "NAME",
				Action: func(_ context.Context, cmd *cli.Command) error {
					log, err := mgr.NetworkLog(cmd.Args().First())
					fmt.Print(log)
					return err
				},
			},
			{
				Name:   "guard",
				Hidden: true, // started by gocker for each sandbox that needs it
				Action: func(ctx context.Context, cmd *cli.Command) error {
					return mgr.Guard(ctx, cmd.Args().First())
				},
			},
			{
				Name:      "logs",
				Usage:     "Fetch sandbox logs",
				ArgsUsage: "NAME",
				Flags: []cli.Flag{
					&cli.BoolFlag{Name: "follow", Aliases: []string{"f"}, Usage: "Follow log output"},
				},
				Action: func(ctx context.Context, cmd *cli.Command) error {
					name := cmd.Args().First()
					if name == "" {
						return cli.Exit("requires sandbox name", 1)
					}
					return mgr.Logs(ctx, name, cmd.Bool("follow"))
				},
			},
		},
	}
}

package cmd

import (
	"context"
	"fmt"
	"os"
	"strings"

	"github.com/lunguini/gocker/engine"
	"github.com/urfave/cli/v3"
)

func newExecCmd(eng engine.Runtime) *cli.Command {
	return &cli.Command{
		Name:            "exec",
		Usage:           "Execute a command in a running container",
		ArgsUsage:       "CONTAINER COMMAND [ARG...]",
		SkipFlagParsing: true,
		Action: func(ctx context.Context, cmd *cli.Command) error {
			opts, rest, err := parseExecArgs(cmd.Args().Slice())
			if err != nil {
				return err
			}
			if len(rest) < 2 {
				return cli.Exit("requires at least 2 arguments: CONTAINER COMMAND", 1)
			}
			return eng.ContainerExec(ctx, rest[0], opts, rest[1:])
		},
	}
}

// execValueFlags are the exec flags that take a value, by every spelling, with
// the one both backends accept.
var execValueFlags = map[string]string{
	"-w": "-w", "--workdir": "-w",
	"-e": "-e", "--env": "-e",
	"-u": "-u", "--user": "-u",
	"--env-file": "--env-file",
}

// parseExecArgs splits `gocker exec` arguments into options and the remaining
// CONTAINER COMMAND [ARG...]. Parsing stops at the container name.
func parseExecArgs(args []string) (engine.ExecOptions, []string, error) {
	var opts engine.ExecOptions
	for len(args) > 0 && strings.HasPrefix(args[0], "-") {
		arg := args[0]
		args = args[1:]
		if arg == "--" {
			break
		}

		var name, val string
		var hasVal bool
		if strings.HasPrefix(arg, "--") {
			name, val, hasVal = strings.Cut(arg, "=")
		} else {
			// Leading boolean shorts may be combined: -it, -itu root, -uroot.
			shorts := arg[1:]
			for shorts != "" && strings.ContainsRune("itd", rune(shorts[0])) {
				switch shorts[0] {
				case 'i':
					opts.Interactive = true
				case 't':
					opts.TTY = true
				case 'd':
					opts.Flags = append(opts.Flags, "-d")
				}
				shorts = shorts[1:]
			}
			if shorts == "" {
				continue
			}
			name, val, hasVal = "-"+shorts[:1], shorts[1:], len(shorts) > 1
			val = strings.TrimPrefix(val, "=")
		}

		if flag, ok := execValueFlags[name]; ok {
			if !hasVal {
				if len(args) == 0 {
					return opts, nil, fmt.Errorf("%s requires a value", name)
				}
				val, args = args[0], args[1:]
			}
			opts.Flags = append(opts.Flags, flag, val)
			continue
		}
		switch name {
		case "--interactive":
			opts.Interactive = !hasVal || val == "true"
		case "--tty":
			opts.TTY = !hasVal || val == "true"
		case "--detach":
			if !hasVal || val == "true" {
				opts.Flags = append(opts.Flags, "-d")
			}
		case "--detach-keys":
			if !hasVal && len(args) > 0 {
				args = args[1:]
			}
		default:
			fmt.Fprintf(os.Stderr, "Warning: exec flag %s is not supported by gocker (ignored)\n", name)
		}
	}
	return opts, args, nil
}

package engine

import (
	"context"
	"strings"
	"sync"
)

var runHelp sync.Map // Runtime -> `run --help` output

// SupportsRunFlag reports whether the backend's `run` accepts a flag. Apple's
// CLI rejects flags it does not know, and gains new ones between releases.
func SupportsRunFlag(ctx context.Context, rt Runtime, flag string) bool {
	help, ok := runHelp.Load(rt)
	if !ok {
		out, _, err := rt.Exec(ctx, "run", "--help")
		if err != nil {
			return false
		}
		help = string(out)
		runHelp.Store(rt, help)
	}
	return strings.Contains(help.(string), flag+" ") || strings.Contains(help.(string), flag+"\n")
}

// NestingArgs returns the `run` flags a VM needs to run containers itself:
//   - 1.1.0 dropped to Docker's default capabilities; containerd needs all of
//     them for overlayfs and bind mounts.
//   - 1.2 made /proc/sys and others read-only and masked parts of /proc; the
//     network setup of nested containers has to enable IP forwarding there.
//
// The VM itself remains the hardware isolation boundary.
func NestingArgs(ctx context.Context, rt Runtime) (args []string) {
	for _, f := range [][2]string{
		{"--cap-add", "ALL"},
		{"--read-only-path", "NONE"},
		{"--masked-path", "NONE"},
	} {
		if SupportsRunFlag(ctx, rt, f[0]) {
			args = append(args, f[0], f[1])
		}
	}
	return args
}

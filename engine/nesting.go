package engine

import (
	"context"
	"fmt"
	"strings"
)

// RunFlags knows which flags the backend's `run` accepts. Apple's CLI rejects
// flags it does not know and gains new ones between releases. It is read anew
// each time, as the CLI may be updated under a running daemon.
type RunFlags struct{ help string }

// ReadRunFlags asks the backend for its flags.
func ReadRunFlags(ctx context.Context, rt Runtime) (RunFlags, error) {
	out, _, err := rt.Exec(ctx, "run", "--help")
	if err != nil {
		return RunFlags{}, fmt.Errorf("reading the options of 'container run': %w", err)
	}
	return RunFlags{string(out)}, nil
}

// Has reports whether a flag is supported.
func (f RunFlags) Has(flag string) bool {
	return strings.Contains(f.help, flag+" ") || strings.Contains(f.help, flag+"\n")
}

// Nesting returns the flags a VM needs to run containers itself:
//   - 1.1.0 dropped to Docker's default capabilities; containerd needs all of
//     them for overlayfs and bind mounts.
//   - 1.2 made /proc/sys and others read-only and masked parts of /proc; the
//     network setup of nested containers has to enable IP forwarding there.
//
// The VM itself remains the hardware isolation boundary.
func (f RunFlags) Nesting() (args []string) {
	for _, o := range [][2]string{
		{"--cap-add", "ALL"},
		{"--read-only-path", "NONE"},
		{"--masked-path", "NONE"},
	} {
		if f.Has(o[0]) {
			args = append(args, o[0], o[1])
		}
	}
	return args
}

package enginevm

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"embed"
	"encoding/hex"
	"errors"
	"fmt"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"runtime/debug"

	"github.com/lunguini/gocker/internal/fsutil"
)

//go:embed all:agent
var agentFS embed.FS

const agentFile = "vmagent"

// InstallAgent writes the in-VM helper to dir, which the VM mounts read-only,
// and returns its hash. Host and helper come from one binary, so they always
// speak the same protocol.
func InstallAgent(ctx context.Context, dir string) (hash string, err error) {
	bin, err := embeddedAgent()
	if errors.Is(err, os.ErrNotExist) {
		bin, err = buildAgent(ctx, dir)
	}
	if err != nil {
		return "", err
	}
	sum := sha256.Sum256(bin)
	hash = hex.EncodeToString(sum[:8])
	path := filepath.Join(dir, agentFile)
	if old, err := os.ReadFile(path); err == nil && bytes.Equal(old, bin) {
		return hash, nil
	}
	if err := os.MkdirAll(dir, 0o755); err != nil {
		return "", err
	}
	// Renamed into place: a running VM keeps executing the old file.
	return hash, fsutil.WriteFileAtomic(path, bin, 0o755)
}

func embeddedAgent() ([]byte, error) {
	f, err := agentFS.Open("agent/vmagent-arm64.gz")
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	zr, err := gzip.NewReader(f)
	if err != nil {
		return nil, fmt.Errorf("embedded VM agent: %w", err)
	}
	return io.ReadAll(zr)
}

// buildAgent covers `go install`, which cannot embed a generated file. Those
// users have a Go toolchain, so it compiles the helper from the same module
// version as this binary.
func buildAgent(ctx context.Context, dir string) ([]byte, error) {
	const pkg = "github.com/lunguini/gocker/vmagent"
	hint := errors.New("this gocker was built without its VM helper: install a release, or build with 'make build'")
	info, ok := debug.ReadBuildInfo()
	if !ok || info.Main.Version == "" || info.Main.Version == "(devel)" {
		return nil, hint
	}
	goBin, err := exec.LookPath("go")
	if err != nil {
		return nil, hint
	}
	cache := filepath.Join(dir, "build-"+info.Main.Version)
	out := filepath.Join(cache, "bin", "linux_arm64", agentFile)
	if bin, err := os.ReadFile(out); err == nil {
		return bin, nil
	}
	cmd := exec.CommandContext(ctx, goBin, "install", "-trimpath", "-ldflags=-s -w", pkg+"@"+info.Main.Version)
	cmd.Env = append(os.Environ(), "GOOS=linux", "GOARCH=arm64", "CGO_ENABLED=0", "GOBIN=", "GOPATH="+cache, "GOFLAGS=-modcacherw")
	if msg, err := cmd.CombinedOutput(); err != nil {
		return nil, fmt.Errorf("%w (building it failed: %s)", hint, bytes.TrimSpace(msg))
	}
	return os.ReadFile(out)
}

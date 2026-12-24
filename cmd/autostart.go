package cmd

import (
	"bytes"
	"context"
	"encoding/xml"
	"errors"
	"fmt"
	"os"
	"os/exec"
	"path/filepath"
	"strings"

	"github.com/urfave/cli/v3"

	"github.com/lunguini/gocker/internal/fsutil"
)

const launchLabel = "com.lunguini.gocker"

func launchAgentPath() string {
	return filepath.Join(fsutil.HomeDir(), "Library", "LaunchAgents", launchLabel+".plist")
}

// launchAgent describes the daemon to launchd. It is restarted after a crash
// but not after `gocker daemon stop`.
func launchAgent(exe, logPath string) []byte {
	esc := func(s string) string {
		var b bytes.Buffer
		_ = xml.EscapeText(&b, []byte(s))
		return b.String()
	}
	return fmt.Appendf(nil, `<?xml version="1.0" encoding="UTF-8"?>
<!DOCTYPE plist PUBLIC "-//Apple//DTD PLIST 1.0//EN" "http://www.apple.com/DTDs/PropertyList-1.0.dtd">
<plist version="1.0">
<dict>
	<key>Label</key><string>%s</string>
	<key>ProgramArguments</key>
	<array><string>%s</string><string>daemon</string><string>start</string><string>--foreground</string><string>--at-login</string></array>
	<key>EnvironmentVariables</key>
	<dict><key>PATH</key><string>/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin:/usr/sbin:/sbin</string></dict>
	<key>RunAtLoad</key><true/>
	<key>KeepAlive</key><dict><key>SuccessfulExit</key><false/></dict>
	<key>StandardOutPath</key><string>%s</string>
	<key>StandardErrorPath</key><string>%[3]s</string>
</dict>
</plist>
`, launchLabel, esc(exe), esc(logPath))
}

// enableAutostart takes effect at the next login. Loading the job right away
// would compete with the daemon that may be running already.
func enableAutostart() error {
	exe, err := stableExecutable()
	if err != nil {
		return err
	}
	if err := os.MkdirAll(filepath.Dir(launchAgentPath()), 0o755); err != nil {
		return err
	}
	return fsutil.WriteFileAtomic(launchAgentPath(), launchAgent(exe, daemonLogPath()), 0o644)
}

// stableExecutable prefers the name on PATH: Homebrew's real path contains
// the version and disappears with an upgrade.
func stableExecutable() (string, error) {
	exe, err := os.Executable()
	if err != nil {
		return "", err
	}
	if onPath, err := exec.LookPath("gocker"); err == nil {
		a, errA := os.Stat(exe)
		b, errB := os.Stat(onPath)
		if errA == nil && errB == nil && os.SameFile(a, b) {
			return filepath.Abs(onPath)
		}
	}
	return exe, nil
}

// disableAutostart leaves a running daemon alone.
func disableAutostart() error {
	if err := os.Remove(launchAgentPath()); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	return nil
}

func autostartEnabled() bool {
	_, err := os.Stat(launchAgentPath())
	return err == nil
}

func newAutostartCmd() *cli.Command {
	return &cli.Command{
		Name:      "autostart",
		Usage:     "Start Docker Engine at login: on, off, or show the setting",
		ArgsUsage: "[on|off]",
		Action: func(_ context.Context, cmd *cli.Command) error {
			switch strings.ToLower(cmd.Args().First()) {
			case "":
				if autostartEnabled() {
					fmt.Println("on")
				} else {
					fmt.Println("off")
				}
				return nil
			case "on":
				return enableAutostart()
			case "off":
				return disableAutostart()
			}
			return cli.Exit("use 'on' or 'off'", 2)
		},
	}
}

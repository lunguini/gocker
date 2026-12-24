package cmd

import (
	"encoding/xml"
	"io"
	"os"
	"os/exec"
	"path/filepath"
	"strings"
	"testing"
)

func TestLaunchAgentIsValid(t *testing.T) {
	data := launchAgent("/Users/a&b/gocker", "/Users/a&b/daemon.log")
	dec := xml.NewDecoder(strings.NewReader(string(data)))
	for {
		if _, err := dec.Token(); err == io.EOF {
			break
		} else if err != nil {
			t.Fatal(err)
		}
	}
	plutil, err := exec.LookPath("plutil")
	if err != nil {
		return // not a Mac
	}
	path := filepath.Join(t.TempDir(), "x.plist")
	if err := os.WriteFile(path, data, 0o600); err != nil {
		t.Fatal(err)
	}
	out, err := exec.Command(plutil, "-extract", "ProgramArguments.0", "raw", path).CombinedOutput()
	if err != nil || strings.TrimSpace(string(out)) != "/Users/a&b/gocker" {
		t.Errorf("plutil: %s %v", out, err)
	}
}

func TestSplitGlobalFlags(t *testing.T) {
	for in, want := range map[string]string{
		"run --isolation x img":         "run --isolation x img|",
		"--isolation full run -it img":  "run -it img|full",
		"--debug --isolation=shared ps": "ps|shared",
		"":                              "|",
	} {
		args, iso := splitGlobalFlags(strings.Fields(in))
		if got := strings.Join(args, " ") + "|" + iso; got != want {
			t.Errorf("%q: got %q, want %q", in, got, want)
		}
	}
}

// With docker aliased or linked to gocker, running "docker" must not end up
// in gocker again.
func TestHostDockerCLISkipsGocker(t *testing.T) {
	dir1, dir2 := t.TempDir(), t.TempDir()
	self, err := os.Executable()
	if err != nil {
		t.Fatal(err)
	}
	if err := os.Symlink(self, filepath.Join(dir1, "docker")); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir1)
	if got := hostDockerCLI(); got != "" {
		t.Errorf("found itself: %s", got)
	}
	real := filepath.Join(dir2, "docker")
	if err := os.WriteFile(real, []byte("#!/bin/sh\n"), 0o755); err != nil {
		t.Fatal(err)
	}
	t.Setenv("PATH", dir1+":"+dir2)
	if got := hostDockerCLI(); got != real {
		t.Errorf("got %q, want %q", got, real)
	}
}

func TestSharedDirs(t *testing.T) {
	home := t.TempDir()
	sub := filepath.Join(home, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	got := strings.Join(sharedDirs([]string{sub, "/nonexistent-dir", "/usr/share", "/usr/share/man", "/tmp"}), " ")
	if strings.Contains(got, "nonexistent") || strings.Contains(got, "/usr/share/man") || strings.Count(got, "/private/tmp") > 1 {
		t.Errorf("got %s", got)
	}
	if !strings.Contains(got, "/usr/share") {
		t.Errorf("lost an entry: %s", got)
	}
}

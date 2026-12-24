package cmd

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/lunguini/gocker/engine"
)

func TestInstalledByHomebrew(t *testing.T) {
	dir := t.TempDir()
	cellar := filepath.Join(dir, "Cellar", "container", "1.8.0", "bin")
	if err := os.MkdirAll(cellar, 0o755); err != nil {
		t.Fatal(err)
	}
	real, link, pkg := filepath.Join(cellar, "container"), filepath.Join(dir, "link"), filepath.Join(dir, "container")
	for _, f := range []string{real, pkg} {
		if err := os.WriteFile(f, nil, 0o755); err != nil {
			t.Fatal(err)
		}
	}
	if err := os.Symlink(real, link); err != nil {
		t.Fatal(err)
	}
	if !installedByHomebrew(link) || installedByHomebrew(pkg) {
		t.Errorf("link=%v pkg=%v, want true false", installedByHomebrew(link), installedByHomebrew(pkg))
	}
}

func TestConfirmStop(t *testing.T) {
	devNull, err := os.Open(os.DevNull)
	if err != nil {
		t.Fatal(err)
	}
	orig := os.Stdin
	os.Stdin = devNull
	defer func() { os.Stdin = orig; _ = devNull.Close() }()

	var running []engine.ContainerInfo
	rt := &engine.MockRuntime{ContainerListFunc: func(context.Context, bool) ([]engine.ContainerInfo, error) { return running, nil }}
	if err := confirmStop(context.Background(), rt, false); err != nil {
		t.Errorf("nothing running: %v", err)
	}
	running = []engine.ContainerInfo{{Name: "db"}}
	if err := confirmStop(context.Background(), rt, false); err == nil {
		t.Error("running containers must not be stopped without an answer")
	}
	if err := confirmStop(context.Background(), rt, true); err != nil {
		t.Errorf("--yes: %v", err)
	}
}

package compose

import (
	"context"
	"path/filepath"
	"strings"
	"testing"

	"github.com/lunguini/gocker/config"
	"github.com/lunguini/gocker/engine"
	"github.com/lunguini/gocker/sharedvm"
)

func TestExec_PathsAndEnvArriveIntact(t *testing.T) {
	t.Setenv("HOME", t.TempDir())
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	t.Chdir(dir)
	t.Setenv("COMPOSE_TEST_URL", "postgres://u@h//db")
	t.Setenv("COMPOSE_TEST_EMPTY", "")
	t.Setenv("COMPOSE_TEST_DIR", dir+"/x")

	run := func(args ...string) string {
		var got []string
		rt := &engine.MockRuntime{
			ContainerInspectFunc: func(context.Context, string) ([]byte, error) { return []byte(`[{"status":"running"}]`), nil },
			ExecInteractiveFunc:  func(_ context.Context, a ...string) error { got = a; return nil },
		}
		mgr := sharedvm.NewManager(rt, config.SharedVM{WorkspaceDirs: []string{dir}})
		if err := NewProxy(rt, mgr).Exec(context.Background(), args, false); err != nil {
			t.Fatal(err)
		}
		return strings.Join(got, " ")
	}

	vm := "/host" + dir
	for _, tt := range []struct {
		args string
		want string
	}{
		{"-f dev.yml up", "compose -f " + vm + "/dev.yml up"},
		{"--file=dev.yml --env-file ../e up", "--file=" + vm + "/dev.yml --env-file "},
		// After the subcommand -f means follow/force, not file.
		{"logs -f web", "compose --project-directory " + vm + " logs -f web"},
	} {
		if got := run(strings.Fields(tt.args)...); !strings.Contains(got, tt.want) {
			t.Errorf("%q:\n got %s\nwant %s", tt.args, got, tt.want)
		}
	}

	got := run("up")
	for _, want := range []string{"-e COMPOSE_TEST_URL=postgres://u@h//db ", "-e COMPOSE_TEST_EMPTY= ", "-e COMPOSE_TEST_DIR=" + vm + "/x "} {
		if !strings.Contains(got, want) {
			t.Errorf("missing %q in %s", want, got)
		}
	}
}

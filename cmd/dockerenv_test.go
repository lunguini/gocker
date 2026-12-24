package cmd

import (
	"os"
	"path/filepath"
	"slices"
	"testing"
)

func TestForwardedEnv(t *testing.T) {
	dir := t.TempDir()
	sub := filepath.Join(dir, "sub")
	if err := os.Mkdir(sub, 0o755); err != nil {
		t.Fatal(err)
	}
	if err := os.WriteFile(filepath.Join(dir, "compose.yaml"), []byte("services: {a: {image: \"x:${TAG:-1}\", environment: [BARE]}}"), 0o600); err != nil {
		t.Fatal(err)
	}
	t.Setenv("COMPOSE_FILE", "")
	environ := []string{"TAG=1", "BARE=2", "AWS_SECRET_ACCESS_KEY=s", "GITHUB_TOKEN=t", "HOME=/x", "PATH=/y", "TERM=xterm", "COMPOSE_PROFILES=p", "DOCKER_HOST=z", "DOCKER_DEFAULT_PLATFORM=q"}
	always := []string{"TERM", "COMPOSE_PROFILES", "DOCKER_DEFAULT_PLATFORM"}
	for _, tc := range []struct {
		args []string
		cwd  string
		want []string
	}{
		{[]string{"ps"}, dir, always},
		{[]string{"run", "-e", "GITHUB_TOKEN", "alpine"}, dir, append([]string{"GITHUB_TOKEN"}, always...)},
		{[]string{"compose", "up"}, dir, append([]string{"TAG", "BARE"}, always...)},
		{[]string{"compose", "up"}, sub, append([]string{"TAG", "BARE"}, always...)},
		{[]string{"compose", "-f", "../compose.yaml", "up"}, sub, append([]string{"TAG", "BARE"}, always...)},
	} {
		got := forwardedEnv(tc.args, tc.cwd, environ)
		slices.Sort(got)
		slices.Sort(tc.want)
		if !slices.Equal(got, tc.want) {
			t.Errorf("%v in %s: got %v, want %v", tc.args, tc.cwd, got, tc.want)
		}
	}
}

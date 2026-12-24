package engine

import (
	"context"
	"strings"
	"testing"
)

// Unknown flags are fatal to Apple's CLI, missing ones break nested containers.
func TestNestingArgs_FollowCLISupport(t *testing.T) {
	for help, want := range map[string]string{
		"  --name <name>": "",
		"  --cap-add <cap>\n  --read-only   Mount the root filesystem as read-only": "--cap-add ALL",
		"  --cap-add <cap>\n  --masked-path <path>\n  --read-only-path <path>":      "--cap-add ALL --read-only-path NONE --masked-path NONE",
	} {
		rt := &MockRuntime{ExecFunc: func(context.Context, ...string) ([]byte, []byte, error) {
			return []byte(help), nil, nil
		}}
		flags, err := ReadRunFlags(context.Background(), rt)
		if err != nil {
			t.Fatal(err)
		}
		if got := strings.Join(flags.Nesting(), " "); got != want {
			t.Errorf("help %q: got %q, want %q", help, got, want)
		}
	}
}

package engine

import (
	"context"
	"errors"
	"testing"
)

// The delete error is what CLI 1.8.0 prints while another image is damaged.
func TestImageRemove(t *testing.T) {
	const cleanup = "Error: content with digest sha256:d4e01698"
	for name, tc := range map[string]struct {
		exists, deletes bool
		stderr          string // of the delete; empty means success
		want            error
		fails           bool
	}{
		"removed":                          {exists: true, deletes: true},
		"removed, but the cleanup failed":  {exists: true, deletes: true, stderr: cleanup},
		"missing":                          {stderr: cleanup, want: ErrNotFound, fails: true},
		"not removed, e.g. because in use": {exists: true, stderr: "Error: image is in use", fails: true},
	} {
		t.Run(name, func(t *testing.T) {
			exists := tc.exists
			err := imageRemove(context.Background(), func(_ context.Context, args ...string) ([]byte, []byte, error) {
				if args[1] == "inspect" {
					if exists {
						return []byte("[{}]"), nil, nil
					}
					return nil, []byte("Error: image not found: x"), errors.New("exit status 1")
				}
				if tc.deletes {
					exists = false
				}
				if tc.stderr != "" {
					return nil, []byte(tc.stderr), errors.New("exit status 1")
				}
				return nil, nil, nil
			}, "x")
			if (err != nil) != tc.fails || (tc.want != nil && !errors.Is(err, tc.want)) {
				t.Errorf("got %v", err)
			}
		})
	}
}

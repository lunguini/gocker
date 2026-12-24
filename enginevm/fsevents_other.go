//go:build !darwin

package enginevm

import (
	"errors"
	"io"
)

// WatchFiles needs macOS.
func WatchFiles([]string, io.Reader, io.Writer) error {
	return errors.New("only available on macOS")
}

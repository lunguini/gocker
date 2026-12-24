//go:build !darwin

package enginevm

import (
	"errors"
	"io"
)

var errNoFSEvents = errors.New("only available on macOS")

// WatchFiles needs macOS.
func WatchFiles([]string, io.Reader, io.Writer) error {
	return errNoFSEvents
}

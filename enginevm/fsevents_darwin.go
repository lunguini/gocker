package enginevm

import (
	"bufio"
	"errors"
	"fmt"
	"io"
	"os"
	"sync"
	"unsafe"

	"github.com/ebitengine/purego"
)

var errNoFSEvents = errors.New("FSEvents did not start")

// WatchFiles is the main function of the file watcher, a process of its own:
// it calls Apple's FSEvents without cgo, and a crash there must not take the
// daemon down. It writes the path of each changed file below dirs to out,
// ending in a zero byte, until in is closed.
func WatchFiles(dirs []string, in io.Reader, out io.Writer) error {
	if len(dirs) == 0 {
		return errors.New("nothing to watch")
	}
	core, err := purego.Dlopen("/System/Library/Frameworks/CoreServices.framework/CoreServices", purego.RTLD_NOW|purego.RTLD_GLOBAL)
	if err != nil {
		return err
	}
	var (
		stringCreate func(alloc uintptr, s string, encoding uint32) uintptr
		arrayCreate  func(alloc uintptr, values unsafe.Pointer, n int, callbacks uintptr) uintptr
		queueCreate  func(label string, attr uintptr) uintptr
		create       func(alloc, callback, context, paths uintptr, since uint64, latency float64, flags uint32) uintptr
		setQueue     func(stream, queue uintptr)
		start        func(stream uintptr) bool
	)
	purego.RegisterLibFunc(&stringCreate, core, "CFStringCreateWithCString")
	purego.RegisterLibFunc(&arrayCreate, core, "CFArrayCreate")
	purego.RegisterLibFunc(&queueCreate, purego.RTLD_DEFAULT, "dispatch_queue_create")
	purego.RegisterLibFunc(&create, core, "FSEventStreamCreate")
	purego.RegisterLibFunc(&setQueue, core, "FSEventStreamSetDispatchQueue")
	purego.RegisterLibFunc(&start, core, "FSEventStreamStart")
	arrayCallbacks, err := purego.Dlsym(core, "kCFTypeArrayCallBacks")
	if err != nil {
		return err
	}

	const (
		utf8       = 0x08000100
		sinceNow   = ^uint64(0)
		noDefer    = 0x02
		fileEvents = 0x10
		// Created, removed, renamed, modified. Changes of metadata alone are
		// left out.
		wanted = 0x100 | 0x200 | 0x800 | 0x1000
	)
	refs := make([]uintptr, len(dirs))
	for i, d := range dirs {
		if refs[i] = stringCreate(0, d, utf8); refs[i] == 0 {
			return fmt.Errorf("invalid path %q", d)
		}
	}
	w := bufio.NewWriter(out)
	var mu sync.Mutex
	callback := purego.NewCallback(func(_, _ uintptr, n uintptr, paths **byte, flags *uint32, _ uintptr) {
		mu.Lock()
		defer mu.Unlock()
		names, bits := unsafe.Slice(paths, n), unsafe.Slice(flags, n)
		for i := range names {
			if bits[i]&wanted != 0 {
				_, _ = w.WriteString(cString(names[i]))
				_ = w.WriteByte(0)
			}
		}
		if w.Flush() != nil {
			os.Exit(0) // the daemon is gone
		}
	})
	stream := create(0, callback, 0, arrayCreate(0, unsafe.Pointer(&refs[0]), len(refs), arrayCallbacks), sinceNow, 0.05, noDefer|fileEvents)
	if stream == 0 {
		return errors.New("FSEvents refused the folders")
	}
	setQueue(stream, queueCreate("gocker.files", 0))
	if !start(stream) {
		return errNoFSEvents
	}
	_, err = io.Copy(io.Discard, in)
	return err
}

func cString(p *byte) string {
	n := 0
	for *(*byte)(unsafe.Add(unsafe.Pointer(p), n)) != 0 {
		n++
	}
	return string(unsafe.Slice(p, n))
}

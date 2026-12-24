package enginevm

import (
	"bufio"
	"encoding/json"
	"io"
	"os"
	"os/exec"
	"slices"
	"strings"
	"sync"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// fileEvents tells containers about files changed on the Mac. The VM's kernel
// does not see such changes, so tools that reload on change would miss them.
// A watcher process reports the changes, and the helper in the VM raises an
// event for each without altering the file.
type fileEvents struct {
	command func(dirs []string) *exec.Cmd
	open    func() (mux.Stream, error)
	logf    func(string, ...any)

	mu   sync.Mutex
	dirs []string
	stop func()
}

// watch makes the watched folders match those that containers have mounted.
func (f *fileEvents) watch(dirs []string) {
	slices.Sort(dirs)
	dirs = slices.Compact(dirs)
	f.mu.Lock()
	defer f.mu.Unlock()
	if slices.Equal(dirs, f.dirs) {
		return
	}
	if f.stop != nil {
		f.stop()
		f.stop = nil
	}
	f.dirs = dirs
	if len(dirs) == 0 {
		return
	}
	done := make(chan struct{})
	f.stop = sync.OnceFunc(func() { close(done) })
	go f.run(dirs, done)
}

func (f *fileEvents) run(dirs []string, done <-chan struct{}) {
	for {
		began := time.Now()
		err := f.once(dirs, done)
		select {
		case <-done:
			return
		default:
		}
		f.logf("watching files ended (%v), trying again", err)
		if time.Since(began) < time.Minute {
			select {
			case <-done:
				return
			case <-time.After(30 * time.Second):
			}
		}
	}
}

func (f *fileEvents) once(dirs []string, done <-chan struct{}) error {
	cmd := f.command(dirs)
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return err
	}
	if err := cmd.Start(); err != nil {
		return err
	}
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		select {
		case <-done:
		case <-ended:
		}
		_ = stdin.Close()
		time.AfterFunc(2*time.Second, func() { _ = cmd.Process.Kill() })
	}()
	perr := f.forward(stdout)
	_ = cmd.Process.Kill()
	if err := cmd.Wait(); perr == nil {
		perr = err
	}
	return perr
}

// maxEvents limits how many files are reported per interval. A dependency
// install changes tens of thousands, and no tool needs to hear of each.
const (
	maxEvents     = 2000
	eventInterval = 100 * time.Millisecond
)

// forward passes on the zero-terminated paths from r in batches, each path
// once per batch.
func (f *fileEvents) forward(r io.Reader) error {
	paths := make(chan string, 1024)
	readErr := make(chan error, 1)
	go func() {
		defer close(paths)
		br := bufio.NewReader(r)
		for {
			p, err := br.ReadString(0)
			if err != nil {
				readErr <- err
				return
			}
			paths <- strings.TrimSuffix(p, "\x00")
		}
	}()
	var st mux.Stream
	defer func() {
		if st != nil {
			_ = st.Close()
		}
	}()
	for {
		p, ok := <-paths
		if !ok {
			return <-readErr
		}
		batch := map[string]bool{p: true}
		timer := time.After(eventInterval)
	collect:
		for {
			select {
			case p, ok := <-paths:
				if !ok {
					break collect
				}
				if len(batch) < maxEvents {
					batch[p] = true
				}
			case <-timer:
				break collect
			}
		}
		var b strings.Builder
		enc := json.NewEncoder(&b)
		for p := range batch {
			c := mux.FileChange{Path: []byte(p)}
			if st, err := os.Lstat(p); err == nil {
				c.Size, c.Mtime = st.Size(), st.ModTime().UnixNano()
			} else {
				c.Gone = true
			}
			_ = enc.Encode(c)
		}
		for range 2 { // the link may have been replaced since the last batch
			if st == nil {
				var err error
				if st, err = f.open(); err != nil {
					st = nil
					break // the VM is down, and so are the containers
				}
			}
			if _, err := io.WriteString(st, b.String()); err == nil {
				break
			}
			_ = st.Close()
			st = nil
		}
	}
}

// watchedDirs returns the paths to watch for the given bind mount sources:
// those on the Mac, without ones inside others. A single mounted file is
// watched as such, since its folder may be the whole home folder.
func watchedDirs(sources, shares []string) (dirs []string) {
	for _, src := range sources {
		src = resolve(src)
		if !under(src, shares...) {
			continue
		}
		if _, err := os.Stat(src); err == nil {
			dirs = append(dirs, src)
		}
	}
	return Outermost(dirs)
}

// Outermost sorts dirs and drops those inside others.
func Outermost(dirs []string) (out []string) {
	dirs = slices.Clone(dirs)
	slices.Sort(dirs) // a folder comes before what is in it, if not directly
	for _, d := range dirs {
		if !under(d, out...) {
			out = append(out, d)
		}
	}
	return out
}

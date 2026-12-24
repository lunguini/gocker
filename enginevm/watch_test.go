package enginevm

import (
	"encoding/json"
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"slices"
	"strings"
	"testing"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

func TestWatchedDirs(t *testing.T) {
	root, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	for _, d := range []string{"a/b", "a-b", "c"} {
		if err := os.MkdirAll(filepath.Join(root, d), 0o755); err != nil {
			t.Fatal(err)
		}
	}
	file := filepath.Join(root, "c", "f")
	if err := os.WriteFile(file, nil, 0o600); err != nil {
		t.Fatal(err)
	}
	got := watchedDirs([]string{root + "/a/b", root + "/a", root + "/a-b", file, "/etc/hosts", root + "/gone"}, []string{root})
	if want := []string{root + "/a", root + "/a-b", root + "/c"}; !slices.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

// recorder is a stream that keeps what is written to it.
type recorder struct {
	mux.Stream
	got chan string
}

func (r recorder) Write(p []byte) (int, error) { r.got <- string(p); return len(p), nil }
func (r recorder) Close() error                { return nil }

func TestForwardBatchesAndDeduplicates(t *testing.T) {
	rec := recorder{got: make(chan string, 10)}
	f := &fileEvents{logf: t.Logf, open: func() (mux.Stream, error) { return rec, nil }}
	in := strings.Repeat("/a\x00", 500) + "/b with space\x00"
	_ = f.forward(strings.NewReader(in))
	var got []string
	for dec := json.NewDecoder(strings.NewReader(<-rec.got)); dec.More(); {
		var c mux.FileChange
		if err := dec.Decode(&c); err != nil || !c.Gone {
			t.Fatalf("%+v, %v", c, err)
		}
		got = append(got, string(c.Path))
	}
	slices.Sort(got)
	if !slices.Equal(got, []string{"/a", "/b with space"}) || len(rec.got) > 0 {
		t.Errorf("got %q", got)
	}
}

func TestWatchFilesReportsChanges(t *testing.T) {
	if runtime.GOOS != "darwin" {
		t.Skip("macOS only")
	}
	dir, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	stdin, closeIn, _ := os.Pipe()
	stdout, out, _ := os.Pipe()
	ended := make(chan error, 1)
	go func() { ended <- WatchFiles([]string{dir}, stdin, out) }()
	time.Sleep(500 * time.Millisecond)
	want := filepath.Join(dir, "ünïcode name")
	if err := os.WriteFile(want, []byte("x"), 0o600); err != nil {
		t.Fatal(err)
	}
	found := make(chan bool, 1)
	go func() {
		buf, all := make([]byte, 4096), ""
		for !strings.Contains(all, "code name\x00") {
			n, err := stdout.Read(buf)
			if err != nil {
				return
			}
			all += string(buf[:n])
		}
		found <- strings.Contains(all, dir)
	}()
	select {
	case <-found:
	case err := <-ended:
		if errors.Is(err, errNoFSEvents) {
			t.Skip("FSEvents is blocked here, e.g. by a sandbox")
		}
		t.Fatalf("watcher ended: %v", err)
	case <-time.After(10 * time.Second):
		t.Fatal("no event")
	}
	_ = closeIn.Close()
	select {
	case <-ended: //nolint:errcheck // that it ended is what counts
	case <-time.After(5 * time.Second):
		t.Error("watcher outlives the daemon")
	}
}

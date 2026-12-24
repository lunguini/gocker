package guard

import (
	"fmt"
	"os"
	"sync"
	"time"
)

// Log is a sandbox's network log. A hostile sandbox decides how much there is
// to log, so both rate and size are limited.
type Log struct {
	path string

	mu      sync.Mutex
	f       *os.File
	size    int64
	second  int64
	lines   int
	dropped int
}

const (
	logLinesPerSecond = 100
	logMaxSize        = 5 << 20 // and one older file of the same size
)

// OpenLog appends to the file at path.
func OpenLog(path string) (*Log, error) {
	l := &Log{path: path}
	return l, l.open()
}

func (l *Log) open() error {
	f, err := os.OpenFile(l.path, os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0o600)
	if err != nil {
		return err
	}
	st, err := f.Stat()
	if err != nil {
		_ = f.Close()
		return err
	}
	l.f, l.size = f, st.Size()
	return nil
}

// Printf writes one line. The caller cleans untrusted arguments.
func (l *Log) Printf(format string, args ...any) {
	l.mu.Lock()
	defer l.mu.Unlock()
	now := time.Now()
	if now.Unix() != l.second {
		if l.dropped > 0 {
			l.write(now, fmt.Sprintf("(%d more lines dropped)", l.dropped))
		}
		l.second, l.lines, l.dropped = now.Unix(), 0, 0
	}
	if l.lines++; l.lines > logLinesPerSecond {
		l.dropped++
		return
	}
	l.write(now, fmt.Sprintf(format, args...))
}

func (l *Log) write(now time.Time, line string) {
	if l.size > logMaxSize {
		_ = l.f.Close()
		_ = os.Rename(l.path, l.path+".1")
		if l.open() != nil {
			l.f, _ = os.Open(os.DevNull)
		}
	}
	n, _ := fmt.Fprintf(l.f, "%s %s\n", now.Format("2006-01-02 15:04:05"), line)
	l.size += int64(n)
}

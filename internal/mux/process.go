package mux

import (
	"bufio"
	"context"
	"errors"
	"io"
	"os/exec"
	"sync"
)

// Start runs cmd and opens a session over its stdin and stdout. What cmd
// writes to stderr goes to logf or, if it does not connect, into the error.
// Ending the session kills cmd.
func Start(ctx context.Context, cmd *exec.Cmd, h Handler, logf func(string, ...any)) (*Session, error) {
	stdin, err := cmd.StdinPipe()
	if err != nil {
		return nil, err
	}
	stdout, err := cmd.StdoutPipe()
	if err != nil {
		return nil, err
	}
	stderr, err := cmd.StderrPipe()
	if err != nil {
		return nil, err
	}
	if err := cmd.Start(); err != nil {
		return nil, err
	}
	var last lastLine
	logDone := make(chan struct{})
	go func() {
		defer close(logDone)
		sc := bufio.NewScanner(stderr)
		for sc.Scan() {
			if !last.set(sc.Text()) {
				logf("%s", sc.Text())
			}
		}
	}()
	p := &procPipe{Reader: stdout, Writer: stdin, cmd: cmd, logDone: logDone}

	type result struct {
		s   *Session
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := Client(p, h)
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		if r.err == nil {
			if msg := last.release(); msg != "" {
				logf("%s", msg)
			}
			return r.s, nil
		}
		_ = p.Close()
		<-logDone
		if msg := last.get(); msg != "" {
			return nil, errors.New(msg)
		}
		return nil, r.err
	case <-ctx.Done():
		_ = p.Close()
		return nil, ctx.Err()
	}
}

// lastLine keeps the reason why a connection failed, for the caller to
// report. Once connected, lines are left for the log.
type lastLine struct {
	mu        sync.Mutex
	s         string
	connected bool
}

func (l *lastLine) set(s string) (kept bool) {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.s = s
	return !l.connected
}

func (l *lastLine) get() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	return l.s
}

func (l *lastLine) release() string {
	l.mu.Lock()
	defer l.mu.Unlock()
	l.connected = true
	return l.s
}

type procPipe struct {
	io.Reader
	io.Writer
	cmd     *exec.Cmd
	logDone chan struct{}
	once    sync.Once
}

func (p *procPipe) Close() error {
	p.once.Do(func() {
		_ = p.Writer.(io.Closer).Close()
		_ = p.cmd.Process.Kill()
		go func() {
			<-p.logDone
			_ = p.cmd.Wait()
		}()
	})
	return nil
}

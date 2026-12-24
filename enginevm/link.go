package enginevm

import (
	"bufio"
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"os"
	"os/exec"
	"strconv"
	"sync"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// dialLink starts the agent inside the VM and connects to it over the stdio
// of a `container exec` process. Neither the network card of the VM (which
// stalls under load) nor Apple's published sockets (which lose data) are used.
func (v *VM) dialLink(ctx context.Context, h mux.Handler) (*mux.Session, error) {
	cmd := exec.Command(v.rt.BinaryPath(), "exec", "-i", v.Spec.Name(), agentMount+"/"+agentFile, "link")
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
			last.set(sc.Text())
			v.logf("%s", sc.Text())
		}
	}()
	p := &procPipe{Reader: stdout, Writer: stdin, cmd: cmd, logDone: logDone}

	type result struct {
		s   *mux.Session
		err error
	}
	done := make(chan result, 1)
	go func() {
		s, err := mux.Client(p, h)
		done <- result{s, err}
	}()
	select {
	case r := <-done:
		if r.err != nil {
			_ = p.Close()
			<-logDone
			if msg := last.get(); msg != "" {
				return nil, errors.New(msg)
			}
		}
		return r.s, r.err
	case <-ctx.Done():
		_ = p.Close()
		return nil, ctx.Err()
	}
}

type lastLine struct {
	mu sync.Mutex
	s  string
}

func (l *lastLine) set(s string) { l.mu.Lock(); l.s = s; l.mu.Unlock() }
func (l *lastLine) get() string  { l.mu.Lock(); defer l.mu.Unlock(); return l.s }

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

// serveVM handles streams that containers open towards the Mac.
func (v *VM) serveVM(kind string, t mux.Target, accept func() (mux.Stream, error)) error {
	var c net.Conn
	var err error
	switch kind {
	case mux.KindHost:
		port, perr := strconv.ParseUint(t.Addr, 10, 16)
		if perr != nil || port == 0 {
			return fmt.Errorf("invalid port %q", t.Addr)
		}
		// Services on the Mac may listen on either loopback address.
		if c, err = net.DialTimeout("tcp", net.JoinHostPort("127.0.0.1", t.Addr), 5*time.Second); err != nil {
			c, err = net.DialTimeout("tcp", net.JoinHostPort("::1", t.Addr), 5*time.Second)
		}
	case mux.KindSSH:
		sock := os.Getenv("SSH_AUTH_SOCK")
		if sock == "" {
			return errors.New("no SSH agent is running on the Mac")
		}
		c, err = net.DialTimeout("unix", sock, 5*time.Second)
	default:
		return fmt.Errorf("unsupported stream %q", kind)
	}
	if err != nil {
		return err
	}
	s, err := accept()
	if err != nil {
		_ = c.Close()
		return err
	}
	mux.Relay(c.(mux.Stream), s)
	return nil
}

// probe is a control stream: it checks that the engine answers and keeps the
// VM's clock right.
type probe struct {
	s   mux.Stream
	enc io.Writer
	dec *json.Decoder
}

func newProbe(sess *mux.Session) (*probe, error) {
	s, err := sess.Open(mux.KindControl, mux.Target{})
	if err != nil {
		return nil, err
	}
	return &probe{s: s, enc: s, dec: json.NewDecoder(s)}, nil
}

// check asks for the engine's state. It fails if there is no answer in time,
// after which the probe is unusable.
func (p *probe) check(timeout time.Duration) (engineReady bool, err error) {
	timer := time.AfterFunc(timeout, func() { _ = p.s.Close() })
	defer timer.Stop()
	if _, err := fmt.Fprintf(p.enc, "%d\n", time.Now().UnixNano()); err != nil {
		return false, err
	}
	var reply struct {
		EngineReady bool `json:"engineReady"`
	}
	if err := p.dec.Decode(&reply); err != nil {
		return false, err
	}
	return reply.EngineReady, nil
}

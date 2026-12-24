package enginevm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"sync"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// Status is what the daemon reports about the engine.
type Status struct {
	Phase   string `json:"phase"` // idle, starting, ready, failed
	Detail  string `json:"detail,omitempty"`
	Version string `json:"version,omitempty"` // of the daemon
}

const (
	PhaseIdle     = "idle"
	PhaseStarting = "starting"
	PhaseReady    = "ready"
	PhaseFailed   = "failed"
)

// Supervisor keeps an engine VM reachable. The VM is started by the first
// request that needs it; later failures are repaired in the background.
type Supervisor struct {
	vm      *VM
	onReady func(*mux.Session) // called for each new link, before requests

	mu      sync.Mutex
	sess    *mux.Session
	attempt *attempt
	status  Status
	stopped bool
}

type attempt struct {
	done chan struct{}
	err  error
}

func newSupervisor(vm *VM, onReady func(*mux.Session)) *Supervisor {
	return &Supervisor{vm: vm, onReady: onReady, status: Status{Phase: PhaseIdle}}
}

// Status returns the current state without starting anything.
func (s *Supervisor) Status() Status {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.status
}

func (s *Supervisor) set(phase, detail string) {
	s.mu.Lock()
	s.status.Phase, s.status.Detail = phase, detail
	s.mu.Unlock()
	if detail != "" {
		s.vm.logf("%s: %s", phase, detail)
	}
}

// Session returns a working link, starting the VM if needed. Concurrent
// callers share one attempt, which goes on even if a caller gives up.
func (s *Supervisor) Session(ctx context.Context) (*mux.Session, error) {
	s.mu.Lock()
	if s.stopped {
		s.mu.Unlock()
		return nil, errors.New("gocker is shutting down")
	}
	if s.sess != nil && s.sess.Alive() {
		defer s.mu.Unlock()
		return s.sess, nil
	}
	a := s.attempt
	if a == nil {
		a = &attempt{done: make(chan struct{})}
		s.attempt = a
		go s.connect(a)
	}
	s.mu.Unlock()

	select {
	case <-ctx.Done():
		return nil, ctx.Err()
	case <-a.done:
	}
	if a.err != nil {
		return nil, a.err
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.sess == nil {
		return nil, errors.New("the connection to the Docker VM was lost, try again")
	}
	return s.sess, nil
}

func (s *Supervisor) connect(a *attempt) {
	ctx, cancel := context.WithTimeout(context.Background(), 15*time.Minute) // includes a first download
	defer cancel()
	sess, err := s.bringUp(ctx)

	s.mu.Lock()
	s.attempt = nil
	if err == nil && s.stopped {
		err = errors.New("gocker is shutting down")
		_ = sess.Close()
	}
	if err == nil {
		s.sess = sess
		s.status.Phase, s.status.Detail = PhaseReady, ""
	} else {
		s.status.Phase, s.status.Detail = PhaseFailed, err.Error()
		s.vm.logf("failed: %v", err)
	}
	s.mu.Unlock()
	a.err = err
	if err == nil {
		go s.watch(sess)
	}
	close(a.done)
}

// bringUp starts the VM and waits for the engine. A VM that runs but cannot
// be reached is hung; it is restarted once.
func (s *Supervisor) bringUp(ctx context.Context) (*mux.Session, error) {
	progress := func(msg string) { s.set(PhaseStarting, msg) }
	var sess *mux.Session
	var err error
	for range 3 {
		if err := s.vm.Start(ctx, progress); err != nil {
			return nil, err
		}
		// The VM may have been reported as running while it was going down.
		if sess, err = s.link(ctx, 20*time.Second); !errors.Is(err, errNotRunning) {
			break
		}
	}
	if err != nil {
		s.vm.logf("no link to the running VM: %v", err)
		if err := s.vm.Recover(ctx, progress); err != nil {
			return nil, err
		}
		if sess, err = s.link(ctx, 40*time.Second); err != nil {
			return nil, fmt.Errorf("cannot reach the Docker VM: %w", err)
		}
	}
	progress("Waiting for Docker Engine")
	if err := s.waitEngine(ctx, sess); err != nil {
		_ = sess.Close()
		return nil, err
	}
	s.onReady(sess)
	return sess, nil
}

var errNotRunning = errors.New("the Docker VM is not running")

func (s *Supervisor) link(ctx context.Context, limit time.Duration) (*mux.Session, error) {
	ctx, cancel := context.WithTimeout(ctx, limit)
	defer cancel()
	for {
		one, cancelOne := context.WithTimeout(ctx, 10*time.Second)
		sess, err := s.vm.dialLink(one, s.vm.serveVM)
		cancelOne()
		if err == nil {
			return sess, nil
		}
		if state, _, ierr := s.vm.Inspect(ctx); ierr == nil && state != Running {
			return nil, errNotRunning
		}
		select {
		case <-ctx.Done():
			return nil, err
		case <-time.After(300 * time.Millisecond):
		}
	}
}

func (s *Supervisor) waitEngine(ctx context.Context, sess *mux.Session) error {
	p, err := newProbe(sess, s.vm.logf)
	if err != nil {
		return err
	}
	defer func() { _ = p.s.Close() }()
	deadline := time.Now().Add(90 * time.Second)
	for time.Now().Before(deadline) {
		ready, err := p.check()
		if err != nil {
			return fmt.Errorf("the Docker VM stopped while starting: %w", err)
		}
		if ready {
			return nil
		}
		select {
		case <-ctx.Done():
			return ctx.Err()
		case <-time.After(150 * time.Millisecond):
		}
	}
	return fmt.Errorf("Docker Engine did not start. Its last messages:\n%s", s.vm.Logs(ctx, 15)) //nolint:staticcheck // product name
}

const (
	probeInterval = 5 * time.Second
	probeTimeout  = 30 * time.Second // a busy VM or a Mac that just woke up is slow
)

// watch checks a link until it fails, then restores the engine so that ports
// and restart policies work without waiting for the next docker command.
func (s *Supervisor) watch(sess *mux.Session) {
	p, err := newProbe(sess, s.vm.logf)
	for err == nil {
		select {
		case <-sess.Done():
		case <-time.After(probeInterval):
		}
		_, err = p.check()
	}
	_ = sess.Close()

	s.mu.Lock()
	if s.sess == sess {
		s.sess = nil
	}
	quit := s.stopped
	if !quit {
		s.status.Phase, s.status.Detail = PhaseIdle, ""
	}
	s.mu.Unlock()
	if quit {
		return
	}
	s.vm.logf("lost the link to the VM: %v", err)

	// If somebody stopped the VM on purpose, leave it stopped until needed.
	// Its state takes a moment to change.
	time.Sleep(2 * time.Second)
	ctx, cancel := context.WithTimeout(context.Background(), time.Minute)
	defer cancel()
	if state, _, err := s.vm.Inspect(ctx); err == nil && state == Running {
		_, _ = s.Session(context.Background())
	}
}

// Dial connects to an address as seen from inside the VM.
func (s *Supervisor) Dial(ctx context.Context, network, addr string) (mux.Stream, error) {
	for try := 0; ; try++ {
		sess, err := s.Session(ctx)
		if err != nil {
			return nil, err
		}
		st, err := sess.Open(mux.KindDial, mux.Target{Net: network, Addr: addr})
		var refused *mux.OpenError
		if err == nil || errors.As(err, &refused) || try > 0 {
			return st, err
		}
		_ = sess.Close() // dead link, reconnect once
	}
}

// dialEngine connects to Docker Engine, waiting out a restart of dockerd.
func (s *Supervisor) dialEngine(ctx context.Context) (net.Conn, error) {
	deadline := time.Now().Add(30 * time.Second)
	for {
		st, err := s.Dial(ctx, "unix", engineSocket)
		if err == nil {
			return mux.NetConn(st), nil
		}
		var refused *mux.OpenError
		if !errors.As(err, &refused) || time.Now().After(deadline) {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(200 * time.Millisecond):
		}
	}
}

const engineSocket = "/var/run/docker.sock"

// Close drops the link and refuses new work. The VM keeps running.
func (s *Supervisor) Close() {
	s.mu.Lock()
	s.stopped = true
	sess := s.sess
	s.mu.Unlock()
	if sess != nil {
		_ = sess.Close()
	}
}

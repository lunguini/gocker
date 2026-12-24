package enginevm

import (
	"context"
	"errors"
	"fmt"
	"net"
	"os/exec"
	"runtime"
	"strconv"
	"strings"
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
	onReady func(*mux.Session) error // called for each new link, before requests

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

func newSupervisor(vm *VM, onReady func(*mux.Session) error) *Supervisor {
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

// Kick starts the VM if it is not running or being started, and returns the
// status. A later "failed" is the outcome of that attempt, not an old one.
func (s *Supervisor) Kick() Status {
	ctx, cancel := context.WithCancel(context.Background())
	cancel() // do not wait
	_, _ = s.Session(ctx)
	return s.Status()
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
		s.status.Phase, s.status.Detail = PhaseStarting, "Starting Docker Engine"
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

// bringUp starts the VM and waits for the engine.
func (s *Supervisor) bringUp(ctx context.Context) (*mux.Session, error) {
	progress := func(msg string) { s.set(PhaseStarting, msg) }
	var sess *mux.Session
	var err error
	recovered := false
	for range 4 {
		if err := s.vm.Start(ctx, progress); err != nil {
			return nil, err
		}
		sess, err = s.link(ctx)
		switch {
		case errors.Is(err, errNotRunning):
			continue // it was reported as running while it was going down
		case errors.Is(err, errHung) && !recovered:
			recovered = true
			if err := s.vm.Recover(ctx, progress); err != nil {
				return nil, err
			}
			continue
		}
		break
	}
	if err != nil {
		return nil, fmt.Errorf("cannot reach the Docker VM: %w", err)
	}
	progress("Waiting for Docker Engine")
	if err := s.waitEngine(ctx, sess); err != nil {
		_ = sess.Close()
		return nil, err
	}
	if err := s.onReady(sess); err != nil {
		_ = sess.Close()
		return nil, err
	}
	return sess, nil
}

var (
	errNotRunning = errors.New("the Docker VM is not running")
	errHung       = errors.New("the Docker VM does not respond")
)

// hungAfter is how long a running VM may leave every connection attempt
// unanswered before it counts as hung and is restarted by force. That cuts
// the power of all containers, so slowness must not be enough.
const hungAfter = 90 * time.Second

// link connects to the running VM. errHung means that attempts timed out for
// a long time; errors on the Mac's side are never taken for a hung VM.
func (s *Supervisor) link(ctx context.Context) (*mux.Session, error) {
	limit := hungAfter * time.Duration(loadFactor())
	began := time.Now()
	timeouts, failures := 0, 0
	for {
		one, cancelOne := context.WithTimeout(ctx, limit/2)
		sess, err := s.vm.dialLink(one, s.vm.serveVM)
		timedOut := one.Err() != nil && ctx.Err() == nil
		cancelOne()
		if err == nil {
			return sess, nil
		}
		if ctx.Err() != nil {
			return nil, ctx.Err()
		}
		state, _, ierr := s.vm.Inspect(ctx)
		if ierr == nil && state != Running {
			return nil, errNotRunning
		}
		if timedOut && ierr == nil { // else Apple's service may be what hangs
			timeouts++
		} else {
			failures++
		}
		if timeouts >= 2 && time.Since(began) >= limit {
			return nil, errHung
		}
		if failures > 0 && time.Since(began) >= limit/2 {
			return nil, err
		}
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case <-time.After(300 * time.Millisecond):
		}
	}
}

// loadFactor stretches time limits on a Mac with far more work than CPUs.
func loadFactor() int {
	out, err := exec.Command("sysctl", "-n", "vm.loadavg").Output()
	if err != nil {
		return 1
	}
	return parseLoadFactor(string(out), runtime.NumCPU())
}

func parseLoadFactor(loadavg string, cpus int) int {
	f := strings.Fields(strings.Trim(strings.TrimSpace(loadavg), "{}"))
	if len(f) == 0 {
		return 1
	}
	load, err := strconv.ParseFloat(strings.Replace(f[0], ",", ".", 1), 64)
	if err != nil {
		return 1
	}
	return min(max(int(load)/(2*cpus), 1), 4)
}

func (s *Supervisor) waitEngine(ctx context.Context, sess *mux.Session) error {
	p, err := newProbe(sess, s.vm.logf)
	if err != nil {
		return err
	}
	defer func() { _ = p.s.Close() }()
	patience := 90 * time.Second * time.Duration(loadFactor())
	for next := time.Now().Add(patience); ; {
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
		if time.Now().After(next) {
			// With many containers to restore, starting takes long. Ending
			// again and again is something else.
			if logs := s.vm.Logs(ctx, 40); strings.Count(logs, "Docker Engine exited") > 1 {
				return fmt.Errorf("Docker Engine does not start. Its last messages:\n%s", logs) //nolint:staticcheck // product name
			}
			s.set(PhaseStarting, "Docker Engine is still starting")
			next = time.Now().Add(patience)
		}
	}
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

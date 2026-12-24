package enginevm

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"os"
	"os/exec"
	"strconv"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// dialLink starts the agent inside the VM and connects to it over the stdio
// of a `container exec` process. Neither the network card of the VM (which
// stalls under load) nor Apple's published sockets (which lose data) are used.
func (v *VM) dialLink(ctx context.Context, h mux.Handler) (*mux.Session, error) {
	cmd := exec.Command(v.rt.BinaryPath(), "exec", "-i", v.Spec.Name(), agentMount+"/"+agentFile, "link")
	return mux.Start(ctx, cmd, h, v.logf)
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
	case mux.KindDocker:
		c, err = net.DialTimeout("unix", v.daemonSocket, 5*time.Second)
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
//
// Without an answer in probeTimeout it ends the whole session. Closing only
// its own stream would again wait for the VM.
type probe struct {
	sess   *mux.Session
	s      mux.Stream
	dec    *json.Decoder
	adjust time.Duration
	logf   func(string, ...any)
}

func newProbe(sess *mux.Session, logf func(string, ...any)) (*probe, error) {
	timer := time.AfterFunc(probeTimeout, func() { _ = sess.Close() })
	defer timer.Stop()
	s, err := sess.Open(mux.KindControl, mux.Target{})
	if err != nil {
		return nil, err
	}
	return &probe{sess: sess, s: s, dec: json.NewDecoder(s), logf: logf}, nil
}

// check asks for the engine's state.
func (p *probe) check() (engineReady bool, err error) {
	timer := time.AfterFunc(probeTimeout, func() { _ = p.sess.Close() })
	defer timer.Stop()
	sent := time.Now()
	if err := json.NewEncoder(p.s).Encode(mux.ProbeRequest{AdjustClock: p.adjust}); err != nil {
		return false, err
	}
	var reply mux.ProbeReply
	if err := p.dec.Decode(&reply); err != nil {
		return false, err
	}
	p.adjust = mux.ClockCorrection(sent, time.Now(), time.Unix(0, reply.Now))
	if p.adjust != 0 {
		p.logf("the VM's clock is off by %s, correcting it", -p.adjust.Round(time.Millisecond))
	}
	return reply.EngineReady, nil
}

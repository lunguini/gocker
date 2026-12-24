// Package mux carries many independent connections over one byte stream, which
// is how the host talks to the engine VM: a single `container exec -i` process
// whose stdio is that stream.
//
// It uses the connection layer of golang.org/x/crypto/ssh, because the Docker
// API needs what simpler multiplexers lack: half-close (`docker run -i` ends
// stdin while output continues) and abort (Ctrl-C on `docker logs -f` must end
// the other side). Both ends can open streams. The encryption is incidental:
// the stream is private to the two processes, so keys are throwaway and the
// peers do not authenticate each other.
package mux

import (
	"crypto/ed25519"
	"crypto/rand"
	"encoding/binary"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"net"
	"sync"
	"time"

	"golang.org/x/crypto/ssh"
)

// Stream kinds. The payload of an open request is a Target.
const (
	KindDial    = "dial"     // host -> VM: connect to Net/Addr
	KindUDP     = "udp"      // host -> VM: exchange datagrams with Addr, see WritePacket
	KindFiles   = "files"    // host -> VM: changed files, one JSON FileChange per line
	KindPorts   = "ports"    // VM's answer: a JSON list of ListenPort whenever it changes
	KindControl = "control"  // host -> VM: JSON requests, one per line
	KindHost    = "host"     // VM -> host: connect to a port on the host's loopback
	KindSSH     = "ssh-auth" // VM -> host: the user's SSH agent
	KindDocker  = "docker"   // VM -> host: gocker's own Docker socket
	KindEgress  = "egress"   // VM -> host: filtered outbound proxy (sandboxes)
)

// Target says what a stream should be connected to.
type Target struct {
	Net  string `json:"net,omitempty"`
	Addr string `json:"addr,omitempty"`
}

// Stream is one connection. CloseWrite ends this side's output only; Close
// aborts both directions.
type Stream interface {
	io.ReadWriteCloser
	CloseWrite() error
}

// Handler connects an incoming stream. It either returns an error, which the
// opener receives from Open, or calls accept once and then serves the stream.
type Handler func(kind string, t Target, accept func() (Stream, error)) error

// Session is one multiplexed link.
type Session struct {
	conn ssh.Conn
	done chan struct{}
}

// Client starts a session on the side that initiates it. Handler serves
// streams opened by the peer.
func Client(rw io.ReadWriteCloser, h Handler) (*Session, error) {
	conn, chans, reqs, err := ssh.NewClientConn(pipeConn{rw}, "vm", &ssh.ClientConfig{
		HostKeyCallback: ssh.InsecureIgnoreHostKey(), //nolint:gosec // private pipe, see package comment
	})
	if err != nil {
		return nil, fmt.Errorf("mux handshake: %w", err)
	}
	return start(conn, chans, reqs, h), nil
}

// Server starts a session on the accepting side.
func Server(rw io.ReadWriteCloser, h Handler) (*Session, error) {
	_, key, err := ed25519.GenerateKey(rand.Reader)
	if err != nil {
		return nil, err
	}
	signer, err := ssh.NewSignerFromKey(key)
	if err != nil {
		return nil, err
	}
	cfg := &ssh.ServerConfig{NoClientAuth: true}
	cfg.AddHostKey(signer)
	conn, chans, reqs, err := ssh.NewServerConn(pipeConn{rw}, cfg)
	if err != nil {
		return nil, fmt.Errorf("mux handshake: %w", err)
	}
	return start(conn, chans, reqs, h), nil
}

func start(conn ssh.Conn, chans <-chan ssh.NewChannel, reqs <-chan *ssh.Request, h Handler) *Session {
	s := &Session{conn: conn, done: make(chan struct{})}
	go ssh.DiscardRequests(reqs)
	go func() {
		for nc := range chans {
			go serve(nc, h)
		}
	}()
	go func() {
		_ = conn.Wait()
		close(s.done)
	}()
	return s
}

func serve(nc ssh.NewChannel, h Handler) {
	var t Target
	err := json.Unmarshal(nc.ExtraData(), &t)
	accepted := false
	if err == nil && h == nil {
		err = errors.New("not supported by this side")
	}
	if err == nil {
		err = h(nc.ChannelType(), t, func() (Stream, error) {
			accepted = true
			ch, reqs, err := nc.Accept()
			if err != nil {
				return nil, err
			}
			go ssh.DiscardRequests(reqs)
			return ch, nil
		})
	}
	if !accepted {
		if err == nil {
			err = errors.New("stream was not accepted")
		}
		_ = nc.Reject(ssh.ConnectionFailed, err.Error())
	}
}

// Open opens a stream. An error returned by the peer's handler arrives as an
// *OpenError; any other error means the session is unusable.
func (s *Session) Open(kind string, t Target) (Stream, error) {
	payload, err := json.Marshal(t)
	if err != nil {
		return nil, err
	}
	ch, reqs, err := s.conn.OpenChannel(kind, payload)
	if err != nil {
		var oe *ssh.OpenChannelError
		if errors.As(err, &oe) {
			return nil, &OpenError{Message: oe.Message}
		}
		return nil, err
	}
	go ssh.DiscardRequests(reqs)
	return ch, nil
}

// OpenError is the peer's reason for refusing a stream.
type OpenError struct{ Message string }

func (e *OpenError) Error() string { return e.Message }

// Close ends the session and every stream in it.
func (s *Session) Close() error { return s.conn.Close() }

// Done is closed when the session ends.
func (s *Session) Done() <-chan struct{} { return s.done }

// Alive reports whether the session is still usable.
func (s *Session) Alive() bool {
	select {
	case <-s.done:
		return false
	default:
		return true
	}
}

// Relay copies between a and b until both directions have ended. The end of
// one direction is passed on as a half-close. A failed write aborts both: the
// receiver is gone, so letting the sender continue would leak it.
func Relay(a, b Stream) {
	var wg sync.WaitGroup
	var once sync.Once
	abort := func() {
		once.Do(func() {
			_ = a.Close()
			_ = b.Close()
		})
	}
	oneWay := func(dst, src Stream) {
		defer wg.Done()
		if _, err := io.Copy(dst, src); err != nil {
			abort()
			return
		}
		_ = dst.CloseWrite()
	}
	wg.Add(2)
	go oneWay(a, b)
	go oneWay(b, a)
	wg.Wait()
	abort()
}

// MaxPacket is the largest datagram WritePacket accepts.
const MaxPacket = 65535

// WritePacket sends one datagram over a stream as a length-prefixed frame.
func WritePacket(w io.Writer, p []byte) error {
	if len(p) > MaxPacket {
		return fmt.Errorf("datagram of %d bytes is too large", len(p))
	}
	frame := make([]byte, 2+len(p))
	binary.BigEndian.PutUint16(frame, uint16(len(p)))
	copy(frame[2:], p)
	_, err := w.Write(frame)
	return err
}

// ReadPacket reads one frame into buf, which must hold MaxPacket bytes.
func ReadPacket(r io.Reader, buf []byte) ([]byte, error) {
	var n [2]byte
	if _, err := io.ReadFull(r, n[:]); err != nil {
		return nil, err
	}
	p := buf[:binary.BigEndian.Uint16(n[:])]
	_, err := io.ReadFull(r, p)
	return p, err
}

// NetConn adapts a Stream for APIs that want a net.Conn, such as
// http.Transport. Deadlines are accepted and ignored. The result still has
// CloseWrite.
func NetConn(s Stream) net.Conn { return streamConn{pipeConn{s}, s} }

type streamConn struct {
	pipeConn
	s Stream
}

func (c streamConn) CloseWrite() error { return c.s.CloseWrite() }

type pipeConn struct{ io.ReadWriteCloser }

type pipeAddr struct{}

func (pipeAddr) Network() string { return "mux" }
func (pipeAddr) String() string  { return "mux" }

func (pipeConn) LocalAddr() net.Addr              { return pipeAddr{} }
func (pipeConn) RemoteAddr() net.Addr             { return pipeAddr{} }
func (pipeConn) SetDeadline(time.Time) error      { return nil }
func (pipeConn) SetReadDeadline(time.Time) error  { return nil }
func (pipeConn) SetWriteDeadline(time.Time) error { return nil }

// FileChange tells the VM about a file that changed on the Mac. The VM caches
// what it knows of a file for a second, so it is told what to wait for.
type FileChange struct {
	Path  []byte `json:"path"` // any bytes, not only UTF-8
	Gone  bool   `json:"gone,omitempty"`
	Size  int64  `json:"size,omitempty"`
	Mtime int64  `json:"mtime,omitempty"` // Unix nanoseconds
}

// ListenPort is a port that a container with --network host listens on.
type ListenPort struct {
	Proto string `json:"proto"` // tcp or udp
	Port  int    `json:"port"`
}

// ProbeRequest asks the VM for its state, over a KindControl stream.
type ProbeRequest struct {
	// AdjustClock is added to the VM's clock, which stops while the Mac
	// sleeps. It is relative so that a delayed request does no harm.
	AdjustClock time.Duration `json:"adjustClock,omitempty"`
}

// ProbeReply is the answer to a ProbeRequest.
type ProbeReply struct {
	EngineReady bool  `json:"engineReady"`
	Now         int64 `json:"now"` // the VM's clock, Unix nanoseconds
}

// ClockCorrection returns what to add to a clock that showed remote at some
// moment between sent and received. It is zero unless the clock is clearly
// wrong and the reading is precise enough to fix it.
func ClockCorrection(sent, received, remote time.Time) time.Duration {
	const tolerance, maxTrip = time.Second, 500 * time.Millisecond
	trip := received.Sub(sent)
	if trip > maxTrip {
		return 0
	}
	off := sent.Add(trip / 2).Sub(remote)
	if off.Abs() < tolerance {
		return 0
	}
	return off
}

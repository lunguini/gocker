package main

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"strconv"
	"strings"
	"time"

	"golang.org/x/sys/unix"

	"github.com/lunguini/gocker/internal/mux"
)

const engineSocket = "/var/run/docker.sock"

// Containers reach the Mac through this address, which host.docker.internal
// resolves to. It exists only inside the VM.
const (
	hostAliasIP   = "192.168.127.254"
	hostAliasPort = 1 // connections to any port are redirected here
	sshAuthSocket = "/run/host-services/ssh-auth.sock"
)

type stdio struct{}

func (stdio) Read(p []byte) (int, error)  { return os.Stdin.Read(p) }
func (stdio) Write(p []byte) (int, error) { return os.Stdout.Write(p) }
func (stdio) Close() error                { return errors.Join(os.Stdin.Close(), os.Stdout.Close()) }

// runLink serves the host over stdio until the host goes away. Diagnostics go
// to stderr, which the host logs.
func runLink() error {
	log.SetFlags(0)
	log.SetPrefix("vmagent link: ")
	s, err := mux.Server(stdio{}, serveHost)
	if err != nil {
		return err
	}
	if err := listenHostAlias(s); err != nil {
		log.Printf("host.docker.internal is unavailable: %v", err)
	}
	if err := listenSSHAgent(s); err != nil {
		log.Printf("SSH agent forwarding is unavailable: %v", err)
	}
	<-s.Done()
	return nil
}

func serveHost(kind string, t mux.Target, accept func() (mux.Stream, error)) error {
	switch kind {
	case mux.KindDial:
		c, err := net.DialTimeout(t.Net, t.Addr, 10*time.Second)
		if err != nil {
			return err
		}
		s, err := accept()
		if err != nil {
			_ = c.Close()
			return err
		}
		mux.Relay(c.(mux.Stream), s) // *net.TCPConn or *net.UnixConn
		return nil
	case mux.KindUDP:
		c, err := net.Dial("udp", t.Addr)
		if err != nil {
			return err
		}
		s, err := accept()
		if err != nil {
			_ = c.Close()
			return err
		}
		relayUDP(c, s)
		return nil
	case mux.KindControl:
		s, err := accept()
		if err != nil {
			return err
		}
		serveControl(s)
		return nil
	}
	return fmt.Errorf("unknown stream kind %q", kind)
}

func relayUDP(c net.Conn, s mux.Stream) {
	go func() {
		defer func() { _ = c.Close() }()
		buf := make([]byte, mux.MaxPacket)
		for {
			p, err := mux.ReadPacket(s, buf)
			if err != nil {
				return
			}
			_, _ = c.Write(p) // refused datagrams are lost, as on any network
		}
	}()
	defer func() { _ = s.Close() }()
	buf := make([]byte, mux.MaxPacket)
	for {
		n, err := c.Read(buf)
		if errors.Is(err, unix.ECONNREFUSED) {
			continue
		}
		if err != nil || mux.WritePacket(s, buf[:n]) != nil {
			return
		}
	}
}

// controlReply answers one health probe.
type controlReply struct {
	EngineReady bool `json:"engineReady"`
}

// serveControl answers probes, each a line with the host's time in
// nanoseconds. A VM's clock stops while the Mac sleeps; certificates and
// tokens fail with a clock that is behind.
func serveControl(s mux.Stream) {
	defer func() { _ = s.Close() }()
	enc := json.NewEncoder(s)
	in := bufio.NewScanner(s)
	for in.Scan() {
		if ns, err := strconv.ParseInt(in.Text(), 10, 64); err == nil {
			syncClock(time.Unix(0, ns))
		}
		c, err := net.DialTimeout("unix", engineSocket, time.Second)
		if err == nil {
			_ = c.Close()
		}
		if enc.Encode(controlReply{EngineReady: err == nil}) != nil {
			return
		}
	}
}

func syncClock(host time.Time) {
	drift := time.Since(host)
	if drift.Abs() < 2*time.Second {
		return
	}
	tv := unix.NsecToTimeval(host.UnixNano())
	if err := unix.Settimeofday(&tv); err != nil {
		log.Printf("clock is off by %s and could not be set: %v", drift, err)
		return
	}
	log.Printf("clock was off by %s, corrected", drift.Round(time.Millisecond))
}

// listenHostAlias forwards connections to hostAliasIP to the Mac's loopback,
// so containers reach services there even if they only listen on localhost.
func listenHostAlias(s *mux.Session) error {
	add := []string{"addr", "replace", hostAliasIP + "/32", "dev", "lo"}
	if out, err := exec.Command("ip", add...).CombinedOutput(); err != nil {
		return fmt.Errorf("adding %s: %s", hostAliasIP, strings.TrimSpace(string(out)))
	}
	to := net.JoinHostPort(hostAliasIP, strconv.Itoa(hostAliasPort))
	for _, rule := range [][]string{
		// Any port on the alias goes to our listener, from containers and
		// from host-network containers alike.
		{"-t", "nat", "-I", "PREROUTING", "-d", hostAliasIP, "-p", "tcp", "-j", "DNAT", "--to-destination", to},
		{"-t", "nat", "-I", "OUTPUT", "-d", hostAliasIP, "-p", "tcp", "-j", "DNAT", "--to-destination", to},
		// Other VMs share eth0's network and must not reach the Mac this way.
		{"-t", "filter", "-I", "INPUT", "-i", "eth0", "-d", hostAliasIP, "-j", "DROP"},
	} {
		check := append([]string{"-w"}, rule...)
		check[3] = "-C"
		if exec.Command("iptables", check...).Run() == nil {
			continue
		}
		if out, err := exec.Command("iptables", append([]string{"-w"}, rule...)...).CombinedOutput(); err != nil {
			return fmt.Errorf("iptables: %s", strings.TrimSpace(string(out)))
		}
	}

	l, err := listenRetry("tcp4", to)
	if err != nil {
		return err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				tc := c.(*net.TCPConn)
				port, err := originalPort(tc)
				if err != nil {
					_ = c.Close()
					return
				}
				up, err := s.Open(mux.KindHost, mux.Target{Addr: strconv.Itoa(port)})
				if err != nil {
					_ = tc.SetLinger(0) // reset, the closest to "refused"
					_ = c.Close()
					return
				}
				mux.Relay(tc, up)
			}()
		}
	}()
	return nil
}

// originalPort returns the port a redirected connection was meant for.
func originalPort(c *net.TCPConn) (port int, err error) {
	raw, err := c.SyscallConn()
	if err != nil {
		return 0, err
	}
	ctlErr := raw.Control(func(fd uintptr) {
		const soOriginalDst = 80
		// struct sockaddr_in: family, port (network order), address. The
		// kernel fills it into any 16-byte buffer.
		var mreq *unix.IPv6Mreq
		mreq, err = unix.GetsockoptIPv6Mreq(int(fd), unix.IPPROTO_IP, soOriginalDst)
		if err == nil {
			port = int(mreq.Multiaddr[2])<<8 | int(mreq.Multiaddr[3])
		}
	})
	return port, errors.Join(ctlErr, err)
}

// listenSSHAgent offers the user's SSH agent at the path Docker Desktop uses.
// Containers only get it by mounting the socket explicitly.
func listenSSHAgent(s *mux.Session) error {
	if err := os.MkdirAll("/run/host-services", 0o755); err != nil {
		return err
	}
	_ = os.Remove(sshAuthSocket)
	l, err := net.Listen("unix", sshAuthSocket)
	if err != nil {
		return err
	}
	if err := os.Chmod(sshAuthSocket, 0o666); err != nil { // non-root containers
		return err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := s.Open(mux.KindSSH, mux.Target{})
				if err != nil {
					_ = c.Close()
					return
				}
				mux.Relay(c.(*net.UnixConn), up)
			}()
		}
	}()
	return nil
}

// listenRetry waits for a previous link process to release the address.
func listenRetry(network, addr string) (l net.Listener, err error) {
	for range 50 {
		if l, err = net.Listen(network, addr); err == nil {
			return l, nil
		}
		time.Sleep(100 * time.Millisecond)
	}
	return nil, err
}

var _ io.ReadWriteCloser = stdio{}

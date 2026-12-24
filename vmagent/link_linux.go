package main

import (
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"log"
	"net"
	"os"
	"os/exec"
	"path/filepath"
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
	// Offered at the path Docker Desktop uses. Containers only get the user's
	// SSH agent by mounting the socket explicitly.
	if err := listenSocket(s, "/run/host-services/ssh-auth.sock", 0o666, mux.KindSSH); err != nil {
		log.Printf("SSH agent forwarding is unavailable: %v", err)
	}
	// For the docker CLI in the VM, which then behaves like one on the Mac.
	if err := listenSocket(s, "/run/gocker/docker.sock", 0o600, mux.KindDocker); err != nil {
		log.Printf("the docker CLI in the VM is unavailable: %v", err)
	}
	<-s.Done()
	return nil
}

// pingEngine reports whether dockerd answers requests, not only connections.
func pingEngine(timeout time.Duration) bool {
	c, err := net.DialTimeout("unix", engineSocket, time.Second)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	_ = c.SetDeadline(time.Now().Add(timeout))
	if _, err := io.WriteString(c, "GET /_ping HTTP/1.0\r\nHost: docker\r\n\r\n"); err != nil {
		return false
	}
	buf := make([]byte, 12)
	_, err = io.ReadFull(c, buf)
	return err == nil && strings.HasSuffix(string(buf), " 200")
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
	case mux.KindFiles:
		s, err := accept()
		if err != nil {
			return err
		}
		raiseFileEvents(s)
		return nil
	case mux.KindPorts:
		s, err := accept()
		if err != nil {
			return err
		}
		reportHostPorts(s)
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

// raiseFileEvents makes the kernel report changes that the Mac made in shared
// folders.
func raiseFileEvents(s mux.Stream) {
	defer func() { _ = s.Close() }()
	changes := make(chan mux.FileChange, 4096)
	go func() {
		defer close(changes)
		dec := json.NewDecoder(s)
		for {
			var c mux.FileChange
			if dec.Decode(&c) != nil {
				return
			}
			changes <- c
		}
	}()
	type pending struct {
		mux.FileChange
		since time.Time
	}
	// Programs react to an event by reading the file, so it must not come
	// before the VM sees the new version. The latest change of a path counts.
	waiting := map[string]pending{}
	tick := time.NewTicker(30 * time.Millisecond)
	defer tick.Stop()
	for {
		select {
		case c, ok := <-changes:
			if !ok {
				return
			}
			if visible(c) {
				delete(waiting, string(c.Path))
				raiseFileEvent(string(c.Path))
			} else {
				waiting[string(c.Path)] = pending{c, time.Now()}
			}
		case <-tick.C:
			for path, p := range waiting {
				if visible(p.FileChange) || time.Since(p.since) > 1500*time.Millisecond {
					delete(waiting, path)
					raiseFileEvent(path)
				}
			}
		}
	}
}

// visible reports whether the VM sees a file as it is on the Mac.
func visible(c mux.FileChange) bool {
	var st unix.Stat_t
	if err := unix.Lstat(string(c.Path), &st); err != nil {
		return c.Gone
	}
	return !c.Gone && st.Size == c.Size && st.Mtim.Nano() == c.Mtime
}

// raiseFileEvent sets a file's owner to what it already is. Everybody watching
// the file gets an event, and the file on the Mac stays untouched, down to its
// timestamps. For a file that is gone, the event is for its folder.
func raiseFileEvent(path string) {
	var st unix.Stat_t
	if unix.Lstat(path, &st) != nil {
		path = filepath.Dir(path)
		if unix.Lstat(path, &st) != nil {
			return
		}
	}
	if st.Mode&(unix.S_ISUID|unix.S_ISGID) != 0 && st.Mode&unix.S_IFMT == unix.S_IFREG {
		return // changing the owner would clear these
	}
	_ = unix.Lchown(path, int(st.Uid), int(st.Gid))
}

// serveControl answers the host's health probes, see mux.ProbeRequest.
func serveControl(s mux.Stream) {
	defer func() { _ = s.Close() }()
	in, out := json.NewDecoder(s), json.NewEncoder(s)
	measured := time.Now()
	for {
		var req mux.ProbeRequest
		if in.Decode(&req) != nil {
			return
		}
		// Apple's runtime also sets the clock now and then. If it has since the
		// measurement, the correction is out of date.
		now := time.Now()
		changed := now.Round(0).Sub(measured.Round(0)) - now.Sub(measured)
		if req.AdjustClock != 0 && changed.Abs() < 200*time.Millisecond {
			tv := unix.NsecToTimeval(time.Now().Add(req.AdjustClock).UnixNano())
			if err := unix.Settimeofday(&tv); err != nil {
				log.Printf("clock is off by %s and could not be set: %v", -req.AdjustClock, err)
			}
		}
		ready := pingEngine(5 * time.Second)
		measured = time.Now()
		if out.Encode(mux.ProbeReply{EngineReady: ready, Now: measured.UnixNano()}) != nil {
			return
		}
	}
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

// listenSocket passes connections to a socket in the VM on to the host.
func listenSocket(s *mux.Session, path string, mode os.FileMode, kind string) error {
	if err := os.MkdirAll(filepath.Dir(path), 0o755); err != nil {
		return err
	}
	_ = os.Remove(path)
	l, err := net.Listen("unix", path)
	if err != nil {
		return err
	}
	if err := os.Chmod(path, mode); err != nil {
		return err
	}
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				up, err := s.Open(kind, mux.Target{})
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

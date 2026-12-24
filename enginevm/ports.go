package enginevm

import (
	"context"
	"errors"
	"fmt"
	"io"
	"net"
	"net/netip"
	"strconv"
	"sync"
	"syscall"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// Port is one published port on the Mac. Inside the VM, Docker Engine listens
// on the same port of the loopback address.
type Port struct {
	Proto  string // tcp or udp
	HostIP string
	Port   int
}

func (p Port) String() string {
	return net.JoinHostPort(p.HostIP, strconv.Itoa(p.Port)) + "/" + p.Proto
}

func (p Port) target() string { return net.JoinHostPort("127.0.0.1", strconv.Itoa(p.Port)) }

// forwarder publishes container ports on the Mac.
type forwarder struct {
	open func(ctx context.Context, kind string, t mux.Target) (mux.Stream, error)
	logf func(string, ...any)

	mu     sync.Mutex
	active map[Port]*published
}

type published struct {
	closers []io.Closer
	pinned  int // held by a start in progress, see reserve
}

func newForwarder(open func(context.Context, string, mux.Target) (mux.Stream, error), logf func(string, ...any)) *forwarder {
	return &forwarder{open: open, logf: logf, active: map[Port]*published{}}
}

// reserve publishes ports before their container starts, so that a port in
// use on the Mac fails the start as it does with a local Docker Engine. The
// ports stay up until release is called and a later sync does not list them.
func (f *forwarder) reserve(ports []Port) (release func(), err error) {
	f.mu.Lock()
	defer f.mu.Unlock()
	var held []*published
	unpin := func() {
		for _, p := range held {
			p.pinned--
		}
		held = nil
	}
	var opened []Port
	for _, port := range ports {
		p, ok := f.active[port]
		if !ok {
			if p, err = f.publish(port); err != nil {
				unpin()
				for _, o := range opened {
					f.active[o].close()
					delete(f.active, o)
				}
				return nil, err
			}
			f.active[port] = p
			opened = append(opened, port)
		}
		p.pinned++
		held = append(held, p)
	}
	return func() {
		f.mu.Lock()
		defer f.mu.Unlock()
		unpin()
	}, nil
}

// sync makes the published ports match want.
func (f *forwarder) sync(want map[Port]bool) {
	f.mu.Lock()
	defer f.mu.Unlock()
	for port, p := range f.active {
		if !want[port] && p.pinned == 0 {
			p.close()
			delete(f.active, port)
		}
	}
	for port := range want {
		if _, ok := f.active[port]; ok {
			continue
		}
		p, err := f.publish(port)
		if err != nil {
			f.logf("port %s is not published: %v", port, err)
			continue
		}
		f.active[port] = p
	}
}

func (f *forwarder) closeAll() { f.sync(nil) }

func (p *published) close() {
	for _, c := range p.closers {
		_ = c.Close()
	}
}

// listenAddr is one address to listen on. With localOnly, a wildcard listener
// serves this Mac only: macOS lets ordinary users bind ports below 1024 on
// the wildcard address but not on 127.0.0.1.
type listenAddr struct {
	addr      string
	localOnly bool
	optional  bool
}

func listenAddrs(hostIP string, port int) ([]listenAddr, error) {
	at := func(ip string) string { return net.JoinHostPort(ip, strconv.Itoa(port)) }
	ip := netip.IPv4Unspecified()
	if hostIP != "" {
		var err error
		if ip, err = netip.ParseAddr(hostIP); err != nil {
			return nil, fmt.Errorf("invalid address %q", hostIP)
		}
	}
	switch {
	case ip.IsUnspecified():
		return []listenAddr{{addr: at("")}}, nil // both IPv4 and IPv6
	case ip.IsLoopback() && port < 1024:
		return []listenAddr{{addr: at(""), localOnly: true}}, nil
	case ip.IsLoopback() && ip.Is4():
		// "localhost" resolves to ::1 first.
		return []listenAddr{{addr: at(ip.String())}, {addr: at("::1"), optional: true}}, nil
	default:
		return []listenAddr{{addr: at(ip.String())}}, nil
	}
}

func (f *forwarder) publish(port Port) (*published, error) {
	addrs, err := listenAddrs(port.HostIP, port.Port)
	if err != nil {
		return nil, err
	}
	p := &published{}
	for _, a := range addrs {
		var c io.Closer
		if port.Proto == "udp" {
			c, err = f.listenUDP(port, a)
		} else {
			c, err = f.listenTCP(port, a)
		}
		if err != nil {
			if a.optional {
				continue
			}
			p.close()
			if errors.Is(err, syscall.EADDRINUSE) {
				return nil, fmt.Errorf("port %d is already in use on this Mac", port.Port)
			}
			return nil, err
		}
		p.closers = append(p.closers, c)
	}
	return p, nil
}

func (f *forwarder) listenTCP(port Port, a listenAddr) (io.Closer, error) {
	l, err := net.Listen("tcp", a.addr)
	if err != nil {
		return nil, err
	}
	go func() {
		for {
			c, err := l.Accept()
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil { // e.g. out of file descriptors
				time.Sleep(50 * time.Millisecond)
				continue
			}
			tc := c.(*net.TCPConn)
			if a.localOnly && !isLocal(tc) {
				_ = tc.Close()
				continue
			}
			go f.relayTCP(tc, port)
		}
	}()
	return l, nil
}

func isLocal(c *net.TCPConn) bool {
	remote, ok := c.RemoteAddr().(*net.TCPAddr)
	return ok && remote.IP.IsLoopback()
}

func (f *forwarder) relayTCP(c *net.TCPConn, port Port) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	up, err := f.open(ctx, mux.KindDial, mux.Target{Net: "tcp", Addr: port.target()})
	cancel()
	if err != nil {
		_ = c.SetLinger(0) // the client sees a reset, like a refused connection
		_ = c.Close()
		return
	}
	mux.Relay(c, up)
}

const udpIdle = 90 * time.Second

func (f *forwarder) listenUDP(port Port, a listenAddr) (io.Closer, error) {
	pc, err := net.ListenPacket("udp", a.addr)
	if err != nil {
		return nil, err
	}
	u := &udpRelay{f: f, port: port, pc: pc, flows: map[string]*udpFlow{}}
	go u.run(a.localOnly)
	return pc, nil
}

// udpRelay gives every client its own stream, so replies find their way back.
type udpRelay struct {
	f    *forwarder
	port Port
	pc   net.PacketConn

	mu    sync.Mutex
	flows map[string]*udpFlow
}

type udpFlow struct {
	out  chan []byte
	done chan struct{} // closed by end
	idle *time.Timer
}

func (fl *udpFlow) end() {
	fl.idle.Stop()
	close(fl.done)
}

func (u *udpRelay) run(localOnly bool) {
	buf := make([]byte, mux.MaxPacket)
	for {
		n, client, err := u.pc.ReadFrom(buf)
		if errors.Is(err, net.ErrClosed) {
			break
		}
		if err != nil {
			continue
		}
		if ua, ok := client.(*net.UDPAddr); localOnly && (!ok || !ua.IP.IsLoopback()) {
			continue
		}
		fl := u.flow(client)
		fl.idle.Reset(udpIdle)
		select {
		case fl.out <- append([]byte(nil), buf[:n]...):
		default: // a full queue drops, as UDP does
		}
	}
	u.mu.Lock()
	defer u.mu.Unlock()
	for key, fl := range u.flows {
		fl.end()
		delete(u.flows, key)
	}
}

func (u *udpRelay) flow(client net.Addr) *udpFlow {
	key := client.String()
	u.mu.Lock()
	defer u.mu.Unlock()
	if fl, ok := u.flows[key]; ok {
		return fl
	}
	fl := &udpFlow{out: make(chan []byte, 256), done: make(chan struct{})}
	fl.idle = time.AfterFunc(udpIdle, func() { u.drop(key, fl) })
	u.flows[key] = fl
	go u.serve(client, key, fl)
	return fl
}

func (u *udpRelay) drop(key string, fl *udpFlow) {
	u.mu.Lock()
	defer u.mu.Unlock()
	if u.flows[key] == fl {
		fl.end()
		delete(u.flows, key)
	}
}

func (u *udpRelay) serve(client net.Addr, key string, fl *udpFlow) {
	ctx, cancel := context.WithTimeout(context.Background(), 30*time.Second)
	s, err := u.f.open(ctx, mux.KindUDP, mux.Target{Addr: u.port.target()})
	cancel()
	if err != nil {
		u.drop(key, fl)
		return
	}
	go func() {
		buf := make([]byte, mux.MaxPacket)
		for {
			p, err := mux.ReadPacket(s, buf)
			if err != nil {
				u.drop(key, fl)
				return
			}
			fl.idle.Reset(udpIdle)
			_, _ = u.pc.WriteTo(p, client)
		}
	}()
	defer func() { _ = s.Close() }()
	for {
		select {
		case <-fl.done:
			return
		case p := <-fl.out:
			if mux.WritePacket(s, p) != nil {
				u.drop(key, fl)
				return
			}
		}
	}
}

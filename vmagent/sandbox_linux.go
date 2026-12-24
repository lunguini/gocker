package main

import (
	"encoding/json"
	"errors"
	"flag"
	"fmt"
	"io"
	"io/fs"
	"log"
	"net"
	"os"
	"os/exec"
	"os/signal"
	"path/filepath"
	"strconv"
	"strings"
	"sync"
	"syscall"
	"time"

	"golang.org/x/net/dns/dnsmessage"
	"golang.org/x/sys/unix"

	"github.com/lunguini/gocker/internal/mux"
)

const (
	readyAddr = "127.64.0.1:1" // see sandbox/guard
	injectIP  = "127.64.0.1"
	seedDir   = "/gocker-seed"
)

// runHold keeps a sandbox running while agents and shells come and go.
func runHold() error {
	stop := make(chan os.Signal, 1)
	signal.Notify(stop, syscall.SIGTERM, syscall.SIGINT)
	child := make(chan os.Signal, 1)
	signal.Notify(child, syscall.SIGCHLD)
	for {
		select {
		case <-stop:
			return nil
		case <-child: // orphans land here, as this is process 1
			for {
				if pid, err := unix.Wait4(-1, nil, unix.WNOHANG, nil); pid <= 0 || err != nil {
					break
				}
			}
		}
	}
}

// runEnter starts a program in the sandbox: it puts the prepared config files
// into the home directory, waits for the network, and becomes the program.
func runEnter(args []string) error {
	fl := flag.NewFlagSet("enter", flag.ContinueOnError)
	wait := fl.Bool("wait", false, "wait for the guard")
	if err := fl.Parse(args); err != nil {
		return err
	}
	argv := fl.Args()
	if len(argv) == 0 {
		return errors.New("no command")
	}
	home := os.Getenv("HOME")
	if home == "" {
		home = "/root"
	}
	if err := seed(seedDir, home); err != nil {
		fmt.Fprintln(os.Stderr, "gocker: copying agent config:", err)
	}
	if *wait && !waitReady(30*time.Second) {
		fmt.Fprintln(os.Stderr, "gocker: the sandbox's network is not available")
	}
	path, err := exec.LookPath(argv[0])
	if err != nil {
		fmt.Fprintln(os.Stderr, "gocker:", err)
		os.Exit(127) // as a shell does
	}
	return syscall.Exec(path, argv, os.Environ())
}

// seed copies files that do not exist yet. The sandbox owns its copies.
func seed(from, to string) error {
	// `sandbox exec -u root` must not leave files the agent cannot read.
	own := func(string) error { return nil }
	if st, err := os.Stat(to); err == nil && os.Geteuid() == 0 {
		sys := st.Sys().(*syscall.Stat_t)
		own = func(path string) error { return os.Lchown(path, int(sys.Uid), int(sys.Gid)) }
	}
	return filepath.WalkDir(from, func(path string, d fs.DirEntry, err error) error {
		if errors.Is(err, fs.ErrNotExist) && path == from {
			return filepath.SkipAll
		}
		if err != nil {
			return err
		}
		rel, err := filepath.Rel(from, path)
		if err != nil {
			return err
		}
		dst := filepath.Join(to, rel)
		if d.IsDir() {
			if _, err := os.Lstat(dst); err == nil {
				return nil
			}
			if err := os.MkdirAll(dst, 0o755); err != nil {
				return err
			}
			return own(dst)
		}
		if _, err := os.Lstat(dst); err == nil {
			return nil
		}
		data, err := os.ReadFile(path)
		if err != nil {
			return err
		}
		if err := os.WriteFile(dst, data, 0o600); err != nil {
			return err
		}
		return own(dst)
	})
}

func waitReady(limit time.Duration) bool {
	for deadline := time.Now().Add(limit); time.Now().Before(deadline); time.Sleep(50 * time.Millisecond) {
		if c, err := net.DialTimeout("tcp", readyAddr, time.Second); err == nil {
			_ = c.Close()
			return true
		}
	}
	return false
}

// runGuard is the sandbox's end of the link to the guard on the Mac. It only
// carries requests; every decision is made on the other side.
func runGuard(args []string) error {
	log.SetFlags(0)
	log.SetPrefix("vmagent guard: ")
	fl := flag.NewFlagSet("guard", flag.ContinueOnError)
	dns := fl.Bool("dns", false, "route all names through the guard")
	inject := fl.String("inject", "", "comma-separated port=name")
	if err := fl.Parse(args); err != nil {
		return err
	}
	s, err := mux.Server(stdio{}, serveHost)
	if err != nil {
		return err
	}
	for _, spec := range strings.Split(*inject, ",") {
		port, name, ok := strings.Cut(spec, "=")
		if !ok {
			continue
		}
		if err := forwardTo(s, net.JoinHostPort(injectIP, port), mux.Target{Net: "inject", Addr: name}); err != nil {
			return err
		}
	}
	if *dns {
		if err := (&names{s: s, byName: map[string]net.IP{}}).listen(); err != nil {
			return err
		}
	}
	ready, err := listenRetry("tcp4", readyAddr)
	if err != nil {
		return err
	}
	go func() {
		for {
			c, err := ready.Accept()
			if err != nil {
				return
			}
			_ = c.Close()
		}
	}()
	<-s.Done()
	return nil
}

// forwardTo passes connections to addr on to the guard.
func forwardTo(s *mux.Session, addr string, t mux.Target) error {
	l, err := listenRetry("tcp4", addr)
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
				up, err := s.Open(mux.KindEgress, t)
				if err != nil {
					_ = tc.SetLinger(0)
					_ = tc.Close()
					return
				}
				mux.Relay(tc, up)
			}()
		}
	}()
	return nil
}

// names is a DNS server that gives every allowed name a loopback address of
// its own and listens there on the allowed ports. Programs need no proxy
// settings, and the guard learns the name of each connection.
type names struct {
	s *mux.Session

	mu     sync.Mutex
	byName map[string]net.IP
}

func (n *names) listen() error {
	pc, err := net.ListenPacket("udp4", "127.0.0.1:53")
	for i := 0; err != nil && i < 50; i++ { // a previous guard may still hold it
		time.Sleep(100 * time.Millisecond)
		pc, err = net.ListenPacket("udp4", "127.0.0.1:53")
	}
	if err != nil {
		return err
	}
	l, err := listenRetry("tcp4", "127.0.0.1:53")
	if err != nil {
		return err
	}
	go func() {
		buf := make([]byte, 4096)
		for {
			k, from, err := pc.ReadFrom(buf)
			if errors.Is(err, net.ErrClosed) {
				return
			}
			if err != nil {
				continue
			}
			q := append([]byte(nil), buf[:k]...)
			go func() {
				if a := n.answer(q); a != nil {
					_, _ = pc.WriteTo(a, from)
				}
			}()
		}
	}()
	go func() {
		for {
			c, err := l.Accept()
			if err != nil {
				return
			}
			go func() {
				defer func() { _ = c.Close() }()
				buf := make([]byte, mux.MaxPacket)
				for { // DNS over TCP has the same two-byte length prefix
					q, err := mux.ReadPacket(c, buf)
					if err != nil {
						return
					}
					if a := n.answer(q); a == nil || mux.WritePacket(c, a) != nil {
						return
					}
				}
			}()
		}
	}()
	return nil
}

func (n *names) answer(query []byte) []byte {
	var p dnsmessage.Parser
	h, err := p.Start(query)
	if err != nil {
		return nil
	}
	q, err := p.Question()
	if err != nil {
		return nil
	}
	head := dnsmessage.Header{ID: h.ID, Response: true, RecursionDesired: h.RecursionDesired, RecursionAvailable: true}
	name := strings.ToLower(strings.TrimSuffix(q.Name.String(), "."))
	ip, err := n.lookup(name)
	if err != nil {
		head.RCode = dnsmessage.RCodeNameError
	}
	b := dnsmessage.NewBuilder(nil, head)
	b.EnableCompression()
	if b.StartQuestions() != nil || b.Question(q) != nil {
		return nil
	}
	if err == nil && q.Type == dnsmessage.TypeA && b.StartAnswers() == nil {
		var a dnsmessage.AResource
		copy(a.A[:], ip.To4())
		_ = b.AResource(dnsmessage.ResourceHeader{Name: q.Name, Class: q.Class, TTL: 30}, a)
	}
	out, err := b.Finish()
	if err != nil {
		return nil
	}
	return out
}

// lookup returns the address that stands for name, if the guard allows it.
func (n *names) lookup(name string) (net.IP, error) {
	n.mu.Lock()
	ip, known := n.byName[name]
	n.mu.Unlock()
	if known {
		return ip, nil // connecting is checked again
	}
	st, err := n.s.Open(mux.KindEgress, mux.Target{Net: "resolve", Addr: name})
	if err != nil {
		return nil, err
	}
	defer func() { _ = st.Close() }()
	var res struct {
		Ports []int `json:"ports"`
	}
	if err := json.NewDecoder(io.LimitReader(st, 64<<10)).Decode(&res); err != nil {
		return nil, err
	}

	n.mu.Lock()
	defer n.mu.Unlock()
	if ip, known := n.byName[name]; known {
		return ip, nil
	}
	k := len(n.byName) + 256 // 127.64.1.0 onwards
	if k > 1<<16 {
		return nil, errors.New("too many names")
	}
	ip = net.IPv4(127, 64, byte(k>>8), byte(k))
	for _, port := range res.Ports {
		p := strconv.Itoa(port)
		if err := forwardTo(n.s, net.JoinHostPort(ip.String(), p), mux.Target{Net: "tcp", Addr: net.JoinHostPort(name, p)}); err != nil {
			return nil, err
		}
	}
	n.byName[name] = ip
	return ip, nil
}

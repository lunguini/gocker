package guard

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"net"
	"net/http"
	"net/http/httputil"
	"net/url"
	"strconv"
	"strings"
	"sync"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// Injector lets a sandbox use an API without having its key: the agent talks
// to a local address in the VM, and the guard forwards that to the real API
// with the key added.
type Injector struct {
	Name     string
	KeyEnv   string // variable that holds the key on the Mac
	URLEnv   string // variable that redirects the agent
	Port     int    // on InjectIP in the VM
	Path     string // appended to the local address
	Upstream string
	setKey   func(h http.Header, key string)
}

const (
	// InjectIP is a loopback address in the VM on which the agent listens
	// for injected APIs, and on ReadyPort once the network is usable.
	InjectIP  = "127.64.0.1"
	ReadyPort = 1

	// Placeholder is what the sandbox sees instead of a key.
	Placeholder = "gocker-adds-the-real-key-outside-the-sandbox"
)

// Injectors lists the supported APIs.
var Injectors = []Injector{
	{
		Name: "anthropic", KeyEnv: "ANTHROPIC_API_KEY", URLEnv: "ANTHROPIC_BASE_URL", Port: 8401,
		Upstream: "https://api.anthropic.com",
		setKey: func(h http.Header, key string) {
			h.Del("Authorization")
			h.Set("X-Api-Key", key)
		},
	},
	{
		Name: "openai", KeyEnv: "OPENAI_API_KEY", URLEnv: "OPENAI_BASE_URL", Port: 8402, Path: "/v1",
		Upstream: "https://api.openai.com",
		setKey:   func(h http.Header, key string) { h.Set("Authorization", "Bearer "+key) },
	},
}

// URL is the address the sandbox uses for the API.
func (i Injector) URL() string {
	return "http://" + net.JoinHostPort(InjectIP, strconv.Itoa(i.Port)) + i.Path
}

// Guard serves one sandbox.
type Guard struct {
	// Rules returns the current allowlist. It is asked for every connection,
	// so that changes apply to a running sandbox.
	Rules func() []Rule
	// Keys holds the key for each injector by name.
	Keys map[string]string
	// Log receives one line per decision.
	Log func(format string, args ...any)

	mu      sync.Mutex
	proxies map[string]http.Handler
}

// Resolution answers a "resolve" request of the VM.
type Resolution struct {
	Ports []int `json:"ports"`
}

// Handle serves a stream from the VM; it is a mux.Handler.
func (g *Guard) Handle(kind string, t mux.Target, accept func() (mux.Stream, error)) error {
	if kind != mux.KindEgress {
		return fmt.Errorf("unsupported stream %q", kind)
	}
	switch t.Net {
	case "resolve":
		ports, _ := allowedPorts(g.Rules(), t.Addr)
		if len(ports) == 0 {
			g.Log("DENY  %s", clean(t.Addr))
			return errDenied
		}
		s, err := accept()
		if err != nil {
			return err
		}
		defer func() { _ = s.Close() }()
		return json.NewEncoder(s).Encode(Resolution{Ports: ports})
	case "tcp":
		return g.connect(t.Addr, accept)
	case "inject":
		return g.inject(t.Addr, accept)
	}
	return fmt.Errorf("unsupported request %q", t.Net)
}

func (g *Guard) connect(addr string, accept func() (mux.Stream, error)) error {
	host, p, err := net.SplitHostPort(addr)
	if err != nil {
		return err
	}
	port, err := strconv.Atoi(p)
	if err != nil {
		return err
	}
	c, err := dial(context.Background(), g.Rules(), host, port)
	if err != nil {
		verdict := "ERROR"
		if errors.Is(err, errDenied) {
			verdict = "DENY "
		}
		g.Log("%s %s (%v)", verdict, clean(addr), err)
		return err
	}
	g.Log("ALLOW %s", clean(addr))
	s, err := accept()
	if err != nil {
		_ = c.Close()
		return err
	}
	mux.Relay(c.(*net.TCPConn), s)
	return nil
}

// clean keeps names chosen by the sandbox from forging log lines.
func clean(s string) string { return strings.Trim(strconv.QuoteToASCII(s), `"`) }

func (g *Guard) inject(name string, accept func() (mux.Stream, error)) error {
	h, err := g.injector(name)
	if err != nil {
		return err
	}
	s, err := accept()
	if err != nil {
		return err
	}
	l := &oneConn{conn: mux.NetConn(s), done: make(chan struct{})}
	srv := &http.Server{Handler: h, ReadHeaderTimeout: time.Minute}
	srv.ConnState = func(_ net.Conn, st http.ConnState) {
		if st == http.StateClosed || st == http.StateHijacked {
			l.finish()
		}
	}
	_ = srv.Serve(l)
	return nil
}

func (g *Guard) injector(name string) (http.Handler, error) {
	g.mu.Lock()
	defer g.mu.Unlock()
	if h, ok := g.proxies[name]; ok {
		return h, nil
	}
	for _, in := range Injectors {
		key := g.Keys[in.Name]
		if in.Name != name || key == "" {
			continue
		}
		up, err := url.Parse(in.Upstream)
		if err != nil {
			return nil, err
		}
		h := &httputil.ReverseProxy{
			FlushInterval: -1, // streamed answers
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(up)
				in.setKey(r.Out.Header, key)
				g.Log("ALLOW %s API %s %s", in.Name, r.In.Method, clean(r.In.URL.Path))
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				g.Log("ERROR %s API (%v)", in.Name, err)
				w.WriteHeader(http.StatusBadGateway)
			},
		}
		if g.proxies == nil {
			g.proxies = map[string]http.Handler{}
		}
		g.proxies[name] = h
		return h, nil
	}
	return nil, fmt.Errorf("no key for %q", name)
}

// oneConn is a net.Listener for a single connection.
type oneConn struct {
	mu   sync.Mutex
	conn net.Conn
	done chan struct{}
	once sync.Once
}

func (l *oneConn) Accept() (net.Conn, error) {
	l.mu.Lock()
	c := l.conn
	l.conn = nil
	l.mu.Unlock()
	if c != nil {
		return c, nil
	}
	<-l.done
	return nil, net.ErrClosed
}

func (l *oneConn) finish()      { l.once.Do(func() { close(l.done) }) }
func (l *oneConn) Close() error { l.finish(); return nil }
func (l *oneConn) Addr() net.Addr {
	return &net.UnixAddr{Name: "sandbox", Net: "unix"}
}

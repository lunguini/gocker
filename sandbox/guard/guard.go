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
	"regexp"
	"slices"
	"strconv"
	"sync"
	"sync/atomic"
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
	// Paths limits what the key can be used for. Without it a sandbox could,
	// for one, delete files or read batch results of the key's workspace.
	Paths  []string
	models *regexp.Regexp // more paths
	setKey func(h http.Header, key string)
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
		Paths:    []string{"/v1/messages", "/v1/messages/count_tokens", "/v1/models"},
		models:   v1Models,
		setKey: func(h http.Header, key string) {
			h.Del("Authorization")
			h.Set("X-Api-Key", key)
		},
	},
	{
		Name: "openai", KeyEnv: "OPENAI_API_KEY", URLEnv: "OPENAI_BASE_URL", Port: 8402, Path: "/v1",
		Upstream: "https://api.openai.com",
		Paths:    []string{"/v1/responses", "/v1/chat/completions", "/v1/models"},
		models:   v1Models,
		setKey:   func(h http.Header, key string) { h.Set("Authorization", "Bearer "+key) },
	},
	{
		Name: "gemini", KeyEnv: "GEMINI_API_KEY", URLEnv: "GOOGLE_GEMINI_BASE_URL", Port: 8403,
		Upstream: "https://generativelanguage.googleapis.com",
		Paths:    []string{"/v1beta/models"},
		models:   regexp.MustCompile(`^/v1beta/models/[A-Za-z0-9_-][A-Za-z0-9._-]*(:(generateContent|streamGenerateContent|countTokens|embedContent|batchEmbedContents))?$`),
		setKey: func(h http.Header, key string) {
			h.Del("Authorization")
			h.Set("X-Goog-Api-Key", key)
		},
	},
}

var v1Models = regexp.MustCompile(`^/v1/models/[^/.][^/]*$`)

// URL is the address the sandbox uses for the API.
func (i Injector) URL() string {
	return "http://" + net.JoinHostPort(InjectIP, strconv.Itoa(i.Port)) + i.Path
}

func (i Injector) allows(u *url.URL) bool {
	if u.RawPath != "" { // unusual encoding, which the API may read differently
		return false
	}
	return slices.Contains(i.Paths, u.Path) || i.models.MatchString(u.Path)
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
	active  atomic.Int32
}

// maxStreams bounds what a hostile sandbox can make the Mac spend: each
// stream may hold a connection and a few megabytes of buffers.
const maxStreams = 256

// Resolution answers a "resolve" request of the VM.
type Resolution struct {
	Ports []int `json:"ports"`
}

// Handle serves a stream from the VM; it is a mux.Handler.
func (g *Guard) Handle(kind string, t mux.Target, accept func() (mux.Stream, error)) error {
	if kind != mux.KindEgress {
		return errors.New("unsupported stream")
	}
	defer g.active.Add(-1)
	if g.active.Add(1) > maxStreams {
		return errors.New("too many connections")
	}
	switch t.Net {
	case "resolve":
		ports, _ := allowedPorts(g.Rules(), t.Addr)
		if len(ports) == 0 {
			g.Log("DENY  %s", Clean(t.Addr))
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
	return errors.New("unsupported request")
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
		g.Log("%s %s (%s)", verdict, Clean(addr), Clean(err.Error()))
		return err
	}
	g.Log("ALLOW %s", Clean(addr))
	s, err := accept()
	if err != nil {
		_ = c.Close()
		return err
	}
	mux.Relay(c.(*net.TCPConn), s)
	return nil
}

// Clean makes text from the sandbox safe for the log: it cannot forge lines,
// send terminal escapes or be arbitrarily long.
func Clean(s string) string {
	const limit = 300
	cut := ""
	if len(s) > limit {
		s, cut = s[:limit], "..."
	}
	q := strconv.QuoteToASCII(s)
	return q[1:len(q)-1] + cut
}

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
		proxy := &httputil.ReverseProxy{
			FlushInterval: -1, // streamed answers
			Rewrite: func(r *httputil.ProxyRequest) {
				r.SetURL(up)
				in.setKey(r.Out.Header, key)
				g.Log("ALLOW %s API %s %s", in.Name, r.In.Method, Clean(r.In.URL.Path))
			},
			ErrorHandler: func(w http.ResponseWriter, _ *http.Request, err error) {
				g.Log("ERROR %s API (%s)", in.Name, Clean(err.Error()))
				w.WriteHeader(http.StatusBadGateway)
			},
		}
		h := http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if !in.allows(r.URL) {
				g.Log("DENY  %s API %s", in.Name, Clean(r.Method+" "+r.URL.Path))
				http.Error(w, "gocker: this endpoint is not available in the sandbox", http.StatusForbidden)
				return
			}
			proxy.ServeHTTP(w, r)
		})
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

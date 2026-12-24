package guard

import (
	"bufio"
	"context"
	"errors"
	"io"
	"net"
	"net/http"
	"net/http/httptest"
	"net/netip"
	"net/url"
	"os"
	"slices"
	"strconv"
	"strings"
	"testing"

	"github.com/lunguini/gocker/internal/mux"
)

func rules(t *testing.T, entries ...string) []Rule {
	t.Helper()
	r, err := ParseRules(entries)
	if err != nil {
		t.Fatal(err)
	}
	return r
}

func TestAllowedPorts(t *testing.T) {
	r := rules(t, "example.com", "*.wild.org", "ssh.dev:22", "github")
	for host, want := range map[string][]int{
		"example.com":         {80, 443},
		"EXAMPLE.com.":        {80, 443},
		"sub.example.com":     nil,
		"notexample.com":      nil,
		"a.b.wild.org":        {80, 443},
		"wild.org":            nil,
		"evilwild.org":        nil,
		"ssh.dev":             {22},
		"github.com":          {80, 443, 22},
		"example.com.evil.io": nil,

		"::ffff:1.2.3.4%x.wild.org": nil,
		"1.2.3.4%.wild.org":         nil,
		"a..wild.org":               nil,
		"":                          nil,
	} {
		if got, _ := allowedPorts(r, host); !slices.Equal(got, want) {
			t.Errorf("%q: got %v, want %v", host, got, want)
		}
	}
}

func TestParseRulesRejects(t *testing.T) {
	for _, e := range []string{"", "*", "*.", "com", "*.com:x", "a b.com", "1.2.3.4", "example.com:0", "example.com:99999", "host.docker.internal", "http://example.com", "*.*.com", "[::1]:80"} {
		if r, err := ParseRules([]string{e}); err == nil {
			t.Errorf("%q accepted as %v", e, r)
		}
	}
}

// Names must not lead back to the Mac or, for wildcards, into the local
// network, whatever their DNS records say.
func TestReachableAddr(t *testing.T) {
	for _, tc := range []struct {
		addr            string
		exact, wildcard bool
	}{
		{"93.184.216.34", true, true}, {"2606:4700::1", true, true},
		{"10.0.0.5", true, false}, {"192.168.1.1", true, false}, {"100.100.1.1", true, false}, {"fd00::1", true, false},
		{"127.0.0.1", false, false}, {"::1", false, false}, {"0.0.0.0", false, false},
		{"169.254.169.254", false, false}, {"fe80::1", false, false}, {"224.0.0.1", false, false},
	} {
		a := netip.MustParseAddr(tc.addr)
		if got := reachableAddr(a, true); got != tc.exact {
			t.Errorf("%s by exact rule: %v", a, got)
		}
		if got := reachableAddr(a, false); got != tc.wildcard {
			t.Errorf("%s by wildcard: %v", a, got)
		}
	}
}

func TestDialDeniesBeforeResolving(t *testing.T) {
	for _, tc := range []struct {
		host string
		port int
	}{{"other.com", 443}, {"example.com", 22}, {"127.0.0.1", 80}, {"localhost", 80}} {
		if _, err := dial(context.Background(), rules(t, "example.com"), tc.host, tc.port); !errors.Is(err, errDenied) {
			t.Errorf("%s:%d: %v", tc.host, tc.port, err)
		}
	}
}

// link connects a guard to the VM side of a session.
func link(t *testing.T, g *Guard) *mux.Session {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	a, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		t.Fatal(err)
	}
	b, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	vm := make(chan *mux.Session, 1)
	go func() {
		s, err := mux.Server(b, nil)
		if err != nil {
			t.Error(err)
		}
		vm <- s
	}()
	host, err := mux.Client(a, g.Handle)
	if err != nil {
		t.Fatal(err)
	}
	t.Cleanup(func() { _ = host.Close() })
	return <-vm
}

func TestGuardOverLink(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) { _, _ = io.WriteString(w, "mac service") }))
	defer srv.Close()
	_, port, _ := net.SplitHostPort(srv.Listener.Addr().String())
	var log strings.Builder
	allowed := rules(t, "host.docker.internal:"+port)
	g := &Guard{Rules: func() []Rule { return allowed }, Log: func(f string, a ...any) {
		log.WriteString(strings.TrimSpace(f) + " " + strings.Trim(strings.Join(strings.Fields(sprint(a)), " "), "[]") + "\n")
	}}
	vm := link(t, g)

	st, err := vm.Open(mux.KindEgress, mux.Target{Net: "tcp", Addr: "host.docker.internal:" + port})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.WriteString(st, "GET / HTTP/1.0\r\n\r\n")
	resp, err := http.ReadResponse(bufio.NewReader(st), nil)
	if err != nil {
		t.Fatal(err)
	}
	body, _ := io.ReadAll(resp.Body)
	if string(body) != "mac service" {
		t.Errorf("got %q", body)
	}

	for _, target := range []mux.Target{
		{Net: "tcp", Addr: "evil.com:443"},
		{Net: "tcp", Addr: "127.0.0.1:" + port},
		{Net: "resolve", Addr: "secret-data.evil.com\n2026 ALLOW forged"},
		{Net: "inject", Addr: "anthropic"},
		{Net: "unix", Addr: "/var/run/docker.sock"},
	} {
		if _, err := vm.Open(mux.KindEgress, target); err == nil {
			t.Errorf("%+v was allowed", target)
		}
	}
	for _, kind := range []string{mux.KindHost, mux.KindDial, mux.KindSSH} {
		if _, err := vm.Open(kind, mux.Target{Net: "tcp", Addr: port}); err == nil {
			t.Errorf("a sandbox could open a %q stream", kind)
		}
	}
	if strings.Contains(log.String(), "\n2026 ALLOW forged") {
		t.Error("the sandbox forged a log line")
	}

	allowed = nil // takes effect at once
	if _, err := vm.Open(mux.KindEgress, mux.Target{Net: "tcp", Addr: "host.docker.internal:" + port}); err == nil {
		t.Error("revoked host is still reachable")
	}
}

func sprint(a []any) string {
	var b strings.Builder
	for _, v := range a {
		switch v := v.(type) {
		case string:
			b.WriteString(v + " ")
		case error:
			b.WriteString(v.Error() + " ")
		case int:
			b.WriteString(strconv.Itoa(v) + " ")
		}
	}
	return b.String()
}

func TestInjectReplacesKey(t *testing.T) {
	var got http.Header
	var path string
	api := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		got, path = r.Header, r.URL.Path
		_, _ = io.WriteString(w, "answer")
	}))
	defer api.Close()
	saved := Injectors[0].Upstream
	Injectors[0].Upstream = api.URL
	defer func() { Injectors[0].Upstream = saved }()

	g := &Guard{Rules: func() []Rule { return nil }, Keys: map[string]string{"anthropic": "sk-real"}, Log: t.Logf}
	vm := link(t, g)
	client := &http.Client{Transport: &http.Transport{DialContext: func(context.Context, string, string) (net.Conn, error) {
		st, err := vm.Open(mux.KindEgress, mux.Target{Net: "inject", Addr: "anthropic"})
		if err != nil {
			return nil, err
		}
		return mux.NetConn(st), nil
	}}}
	defer client.CloseIdleConnections()
	for range 3 { // connections are reused
		req, _ := http.NewRequest(http.MethodPost, "http://x/v1/messages", strings.NewReader("{}"))
		req.Header.Set("X-Api-Key", Placeholder)
		req.Header.Set("Authorization", "Bearer other")
		resp, err := client.Do(req)
		if err != nil {
			t.Fatal(err)
		}
		body, _ := io.ReadAll(resp.Body)
		_ = resp.Body.Close()
		if resp, err := client.Get("http://x/v1/files"); err != nil || resp.StatusCode != http.StatusForbidden {
			t.Errorf("the key works for /v1/files: %v %v", resp, err)
		} else {
			_ = resp.Body.Close()
		}
		if string(body) != "answer" || got.Get("X-Api-Key") != "sk-real" || got.Get("Authorization") != "" || path != "/v1/messages" {
			t.Errorf("body %q, headers %v, path %s", body, got, path)
		}
	}
	if u, err := url.Parse(Injectors[1].URL()); err != nil || u.Path != "/v1" {
		t.Errorf("openai url: %v %v", u, err)
	}
}

func TestInjectorPaths(t *testing.T) {
	for raw, want := range map[string]bool{
		"/v1/messages?beta=true": true, "/v1/models/claude-x": true, "/v1/messages/count_tokens": true,
		"/v1/files": false, "/v1/messages/batches": false, "/v1/models/../files": false, "/v1/messages/%2e%2e/files": false, "/v1/models/a%2Fb": false, "/": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := Injectors[0].allows(u); got != want {
			t.Errorf("%s: %v", raw, got)
		}
	}
	for raw, want := range map[string]bool{
		"/v1beta/models": true, "/v1beta/models/gemini-x.5-pro:streamGenerateContent?alt=sse": true, "/v1beta/models/gemini-x:countTokens": true,
		"/v1beta/files": false, "/upload/v1beta/files": false, "/v1beta/models/x:batchGenerateContent": false, "/v1beta/models/../files": false, "/v1beta/cachedContents": false,
	} {
		u, err := url.Parse(raw)
		if err != nil {
			t.Fatal(err)
		}
		if got := Injectors[2].allows(u); got != want {
			t.Errorf("%s: %v", raw, got)
		}
	}
}

func TestLogIsBounded(t *testing.T) {
	path := t.TempDir() + "/log"
	l, err := OpenLog(path)
	if err != nil {
		t.Fatal(err)
	}
	for range 5000 {
		l.Printf("DENY %s", Clean(strings.Repeat("\x1b\n", 100000)))
	}
	data, err := os.ReadFile(path)
	if err != nil || len(data) > 1<<20 {
		t.Errorf("%d bytes, %v", len(data), err)
	}
	if strings.Contains(string(data), "\x1b") {
		t.Error("escape sequence in the log")
	}
}

func TestStreamLimit(t *testing.T) {
	g := &Guard{Rules: func() []Rule { return nil }, Log: t.Logf}
	g.active.Store(maxStreams)
	if err := g.Handle(mux.KindEgress, mux.Target{Net: "resolve", Addr: "a.b"}, nil); err == nil || !strings.Contains(err.Error(), "too many") {
		t.Errorf("got %v", err)
	}
}

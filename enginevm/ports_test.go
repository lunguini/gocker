package enginevm

import (
	"context"
	"fmt"
	"io"
	"net"
	"strings"
	"testing"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// echoStream stands in for a connection into the VM.
func echoStream(context.Context, string, mux.Target) (mux.Stream, error) {
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		return nil, err
	}
	defer func() { _ = l.Close() }()
	c, err := net.Dial("tcp", l.Addr().String())
	if err != nil {
		return nil, err
	}
	srv, err := l.Accept()
	if err != nil {
		return nil, err
	}
	go func() { _, _ = io.Copy(srv, srv); _ = srv.Close() }()
	return c.(*net.TCPConn), nil
}

func freePort(t *testing.T) int {
	t.Helper()
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	return l.Addr().(*net.TCPAddr).Port
}

func newTestForwarder(t *testing.T) *forwarder {
	f := newForwarder(echoStream, t.Logf)
	t.Cleanup(f.closeAll)
	return f
}

func reachable(port int) bool {
	c, err := net.DialTimeout("tcp", fmt.Sprintf("127.0.0.1:%d", port), time.Second)
	if err != nil {
		return false
	}
	defer func() { _ = c.Close() }()
	_, _ = c.Write([]byte("hi"))
	_ = c.(*net.TCPConn).CloseWrite()
	got, _ := io.ReadAll(c)
	return string(got) == "hi"
}

func TestForwarderFollowsWantedPorts(t *testing.T) {
	f := newTestForwarder(t)
	p := Port{"tcp", "127.0.0.1", freePort(t)}
	f.sync(map[Port]bool{p: true})
	if !reachable(p.Port) {
		t.Fatal("port not published")
	}
	f.sync(nil)
	if reachable(p.Port) {
		t.Error("port still published")
	}
}

// While a container starts, a sync triggered by another container must not
// take away its reserved port.
func TestReservedPortSurvivesSync(t *testing.T) {
	f := newTestForwarder(t)
	p := Port{"tcp", "127.0.0.1", freePort(t)}
	release, err := f.reserve([]Port{p})
	if err != nil {
		t.Fatal(err)
	}
	f.sync(nil)
	if !reachable(p.Port) {
		t.Error("reserved port was closed")
	}
	release()
	f.sync(nil)
	if reachable(p.Port) {
		t.Error("released port is still open")
	}
}

func TestFailedReserveLeavesOthersAlone(t *testing.T) {
	f := newTestForwarder(t)
	running, fresh := Port{"tcp", "127.0.0.1", freePort(t)}, Port{"tcp", "127.0.0.1", freePort(t)}
	f.sync(map[Port]bool{running: true})

	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	taken := Port{"tcp", "127.0.0.1", l.Addr().(*net.TCPAddr).Port}

	_, err = f.reserve([]Port{running, fresh, taken})
	if err == nil || !strings.Contains(err.Error(), "already in use on this Mac") {
		t.Fatalf("got %v", err)
	}
	if !reachable(running.Port) {
		t.Error("the running container lost its port")
	}
	if reachable(fresh.Port) {
		t.Error("port of the failed start is still open")
	}
}

func TestUDPRepliesReachTheirSender(t *testing.T) {
	f := newTestForwarder(t)
	p := Port{"udp", "127.0.0.1", freePort(t)}
	f.sync(map[Port]bool{p: true})
	for i := range 3 {
		c, err := net.Dial("udp", fmt.Sprintf("127.0.0.1:%d", p.Port))
		if err != nil {
			t.Fatal(err)
		}
		defer func() { _ = c.Close() }()
		msg := fmt.Sprintf("client %d", i)
		_, _ = c.Write([]byte(msg))
		_ = c.SetReadDeadline(time.Now().Add(5 * time.Second))
		buf := make([]byte, 100)
		n, err := c.Read(buf)
		if err != nil || string(buf[:n]) != msg {
			t.Errorf("got %q, %v", buf[:n], err)
		}
	}
}

func TestListenAddrs(t *testing.T) {
	for _, tc := range []struct {
		ip    string
		port  int
		first listenAddr
		n     int
	}{
		{"0.0.0.0", 8080, listenAddr{addr: ":8080"}, 1},
		{"127.0.0.1", 8080, listenAddr{addr: "127.0.0.1:8080"}, 2},
		{"127.0.0.1", 80, listenAddr{addr: ":80", localOnly: true}, 1}, // not allowed on 127.0.0.1 without root
		{"192.168.1.5", 80, listenAddr{addr: "192.168.1.5:80"}, 1},
	} {
		got, err := listenAddrs(tc.ip, tc.port)
		if err != nil || len(got) != tc.n || got[0] != tc.first {
			t.Errorf("%s:%d: got %+v, %v", tc.ip, tc.port, got, err)
		}
	}
	if _, err := listenAddrs("nonsense", 1); err == nil {
		t.Error("invalid address accepted")
	}
}

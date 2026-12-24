package mux

import (
	"bytes"
	"crypto/rand"
	"errors"
	"io"
	"net"
	"sync"
	"testing"
	"time"
)

// pair returns two connected sessions; server streams are handled by h.
func pair(t testing.TB, h Handler) (client, server *Session) {
	t.Helper()
	// Real sockets: both sides send first, which deadlocks on net.Pipe.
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
	ready := make(chan *Session, 1)
	go func() {
		s, err := Server(b, h)
		if err != nil {
			t.Error(err)
		}
		ready <- s
	}()
	client, err = Client(a, h)
	if err != nil {
		t.Fatal(err)
	}
	server = <-ready
	t.Cleanup(func() { _ = client.Close(); _ = server.Close() })
	return client, server
}

func echo(_ string, _ Target, accept func() (Stream, error)) error {
	s, err := accept()
	if err != nil {
		return err
	}
	_, _ = io.Copy(s, s)
	_ = s.CloseWrite()
	return nil
}

func TestHalfCloseKeepsOtherDirectionOpen(t *testing.T) {
	c, s := pair(t, echo)
	data := make([]byte, 5<<20)
	_, _ = rand.Read(data)
	for _, from := range []*Session{c, s} { // both sides can open streams
		var wg sync.WaitGroup
		for range 20 {
			wg.Add(1)
			go func() {
				defer wg.Done()
				st, err := from.Open(KindDial, Target{})
				if err != nil {
					t.Error(err)
					return
				}
				go func() { _, _ = st.Write(data); _ = st.CloseWrite() }()
				got, err := io.ReadAll(st)
				if err != nil || !bytes.Equal(got, data) {
					t.Errorf("got %d of %d bytes, err %v", len(got), len(data), err)
				}
				_ = st.Close()
			}()
		}
		wg.Wait()
	}
}

func TestOpenErrorReachesOpener(t *testing.T) {
	c, _ := pair(t, func(string, Target, func() (Stream, error)) error { return errors.New("connection refused") })
	_, err := c.Open(KindDial, Target{Net: "tcp", Addr: "127.0.0.1:1"})
	var oe *OpenError
	if !errors.As(err, &oe) || oe.Message != "connection refused" {
		t.Errorf("got %v", err)
	}
	if !c.Alive() {
		t.Error("a refused stream must not end the session")
	}
}

// Ctrl-C on an endless producer must stop it.
func TestCloseAbortsPeer(t *testing.T) {
	stopped := make(chan struct{})
	c, _ := pair(t, func(_ string, _ Target, accept func() (Stream, error)) error {
		s, err := accept()
		if err != nil {
			return err
		}
		defer close(stopped)
		for {
			if _, err := s.Write(make([]byte, 4096)); err != nil {
				return nil
			}
		}
	})
	st, err := c.Open(KindDial, Target{})
	if err != nil {
		t.Fatal(err)
	}
	_, _ = io.ReadFull(st, make([]byte, 10000))
	_ = st.Close()
	select {
	case <-stopped:
	case <-time.After(5 * time.Second):
		t.Fatal("producer still running")
	}
}

func TestRelayAbortsWhenReceiverIsGone(t *testing.T) {
	c, _ := pair(t, func(_ string, _ Target, accept func() (Stream, error)) error {
		s, err := accept()
		if err != nil {
			return err
		}
		for err == nil {
			_, err = s.Write(make([]byte, 4096))
		}
		return nil
	})
	up, err := c.Open(KindDial, Target{})
	if err != nil {
		t.Fatal(err)
	}
	l, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatal(err)
	}
	defer func() { _ = l.Close() }()
	go func() {
		conn, err := net.Dial("tcp", l.Addr().String())
		if err == nil {
			_, _ = io.ReadFull(conn, make([]byte, 4096))
			_ = conn.Close()
		}
	}()
	conn, err := l.Accept()
	if err != nil {
		t.Fatal(err)
	}
	done := make(chan struct{})
	go func() { Relay(conn.(*net.TCPConn), up); close(done) }()
	select {
	case <-done:
	case <-time.After(5 * time.Second):
		t.Fatal("relay leaked")
	}
}

func TestPackets(t *testing.T) {
	var b bytes.Buffer
	for _, p := range [][]byte{{}, []byte("a"), bytes.Repeat([]byte("x"), MaxPacket)} {
		if err := WritePacket(&b, p); err != nil {
			t.Fatal(err)
		}
		got, err := ReadPacket(&b, make([]byte, MaxPacket))
		if err != nil || !bytes.Equal(got, p) {
			t.Errorf("len %d: got %d, %v", len(p), len(got), err)
		}
	}
	if WritePacket(&b, make([]byte, MaxPacket+1)) == nil {
		t.Error("oversized datagram accepted")
	}
}

func TestDoneAfterPeerCloses(t *testing.T) {
	c, s := pair(t, echo)
	_ = s.Close()
	select {
	case <-c.Done():
	case <-time.After(5 * time.Second):
		t.Fatal("client did not notice")
	}
	if _, err := c.Open(KindDial, Target{}); err == nil {
		t.Error("Open on a dead session succeeded")
	}
}

func BenchmarkThroughput(b *testing.B) {
	c, _ := pair(b, func(_ string, _ Target, accept func() (Stream, error)) error {
		s, err := accept()
		if err == nil {
			_, _ = io.Copy(io.Discard, s)
			_ = s.Close()
		}
		return err
	})
	buf := make([]byte, 1<<20)
	b.SetBytes(int64(len(buf)))
	st, err := c.Open(KindDial, Target{})
	if err != nil {
		b.Fatal(err)
	}
	for b.Loop() {
		if _, err := st.Write(buf); err != nil {
			b.Fatal(err)
		}
	}
}

func TestClockCorrection(t *testing.T) {
	now := time.Now()
	for _, tc := range []struct{ trip, behind, want time.Duration }{
		{20 * time.Millisecond, 0, 0},
		{20 * time.Millisecond, time.Hour, time.Hour}, // the Mac slept
		{20 * time.Millisecond, -time.Minute, -time.Minute},
		{20 * time.Millisecond, 300 * time.Millisecond, 0},
		{8 * time.Second, 4 * time.Second, 0}, // a busy link says nothing about the clock
	} {
		got := ClockCorrection(now, now.Add(tc.trip), now.Add(tc.trip/2-tc.behind))
		if got != tc.want {
			t.Errorf("%+v: got %s", tc, got)
		}
	}
}

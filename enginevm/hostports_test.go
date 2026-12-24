package enginevm

import (
	"errors"
	"io"
	"testing"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

type pipeStream struct {
	*io.PipeReader
	mux.Stream
}

func (p pipeStream) Read(b []byte) (int, error) { return p.PipeReader.Read(b) }
func (p pipeStream) Close() error               { return p.PipeReader.Close() }

func TestHostPortsFollow(t *testing.T) {
	r, w := io.Pipe()
	opened := 0
	changed := make(chan struct{}, 5)
	h := &hostPorts{changed: func() { changed <- struct{}{} }, open: func() (mux.Stream, error) {
		if opened++; opened > 1 {
			return nil, errors.New("gone")
		}
		return pipeStream{PipeReader: r}, nil
	}}
	if len(h.follow(false)) > 0 || opened > 0 {
		t.Error("asked the VM without need")
	}
	h.follow(true)
	_, _ = io.WriteString(w, `[{"proto":"tcp","port":80}]`+"\n")
	select {
	case <-changed:
	case <-time.After(5 * time.Second):
		t.Fatal("no change reported")
	}
	if got := h.follow(true); len(got) != 1 || got[0] != (mux.ListenPort{Proto: "tcp", Port: 80}) {
		t.Errorf("got %v", got)
	}
	if got := h.follow(false); len(got) > 0 {
		t.Errorf("still %v", got)
	}
	if _, err := io.WriteString(w, "[]\n"); err == nil {
		time.Sleep(50 * time.Millisecond)
		if _, err = io.WriteString(w, "[]\n"); err == nil {
			t.Error("the stream was left open")
		}
	}
}

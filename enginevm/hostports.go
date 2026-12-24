package enginevm

import (
	"encoding/json"
	"sync"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// hostPorts knows the ports that containers with --network host listen on.
// Docker Engine publishes nothing for them, as they are supposed to be on the
// machine's own network. For the user, that machine is the Mac.
type hostPorts struct {
	open    func() (mux.Stream, error)
	changed func()

	mu    sync.Mutex
	stop  chan struct{} // nil while not needed
	ports []mux.ListenPort
}

// follow says whether such containers are running, and returns their ports.
func (h *hostPorts) follow(needed bool) []mux.ListenPort {
	h.mu.Lock()
	defer h.mu.Unlock()
	switch {
	case needed && h.stop == nil:
		h.stop = make(chan struct{})
		go h.run(h.stop)
	case !needed && h.stop != nil:
		close(h.stop)
		h.stop, h.ports = nil, nil
	}
	return h.ports
}

func (h *hostPorts) run(stop chan struct{}) {
	for {
		if st, err := h.open(); err == nil {
			h.read(st, stop)
		}
		select {
		case <-stop:
			return
		case <-time.After(2 * time.Second): // the link is being replaced
		}
	}
}

func (h *hostPorts) read(st mux.Stream, stop chan struct{}) {
	ended := make(chan struct{})
	defer close(ended)
	go func() {
		select {
		case <-stop:
		case <-ended:
		}
		_ = st.Close()
	}()
	dec := json.NewDecoder(st)
	for {
		var ports []mux.ListenPort
		if dec.Decode(&ports) != nil {
			return
		}
		h.mu.Lock()
		current := h.stop == stop
		if current {
			h.ports = ports
		}
		h.mu.Unlock()
		if !current {
			return
		}
		h.changed()
	}
}

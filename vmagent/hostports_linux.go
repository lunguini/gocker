package main

import (
	"encoding/json"
	"io"
	"os"
	"path/filepath"
	"slices"
	"strconv"
	"strings"
	"time"

	"github.com/lunguini/gocker/internal/mux"
)

// reportHostPorts writes the ports that containers with --network host listen
// on, now and after each change, until the stream ends.
func reportHostPorts(s mux.Stream) {
	defer func() { _ = s.Close() }()
	closed := make(chan struct{})
	go func() {
		_, _ = io.Copy(io.Discard, s)
		close(closed)
	}()
	enc := json.NewEncoder(s)
	var last []mux.ListenPort
	for first := true; ; first = false {
		ports := hostNetworkPorts()
		if first || !slices.Equal(ports, last) {
			if enc.Encode(ports) != nil {
				return
			}
			last = ports
		}
		select {
		case <-closed:
			return
		case <-time.After(time.Second):
		}
	}
}

// hostNetworkPorts finds the listening sockets of processes that share the
// VM's network but not its files, which only containers do.
func hostNetworkPorts() []mux.ListenPort {
	sockets := map[string]mux.ListenPort{} // by inode
	for _, f := range []string{"tcp", "tcp6", "udp", "udp6"} {
		data, _ := os.ReadFile("/proc/net/" + f)
		parseListeners(string(data), strings.TrimSuffix(f, "6"), sockets)
	}
	ports := []mux.ListenPort{}
	if len(sockets) == 0 {
		return ports
	}
	ns := func(pid, kind string) string {
		link, _ := os.Readlink("/proc/" + pid + "/ns/" + kind)
		return link
	}
	ownNet, ownMnt := ns("self", "net"), ns("self", "mnt")
	procs, _ := filepath.Glob("/proc/[0-9]*")
	for _, dir := range procs {
		pid := filepath.Base(dir)
		if ns(pid, "net") != ownNet || ns(pid, "mnt") == ownMnt {
			continue
		}
		fds, _ := os.ReadDir(dir + "/fd")
		for _, fd := range fds {
			link, _ := os.Readlink(dir + "/fd/" + fd.Name())
			inode, ok := strings.CutPrefix(link, "socket:[")
			if !ok {
				continue
			}
			if p, ok := sockets[strings.TrimSuffix(inode, "]")]; ok {
				ports = append(ports, p)
			}
		}
	}
	slices.SortFunc(ports, func(a, b mux.ListenPort) int {
		if a.Port != b.Port {
			return a.Port - b.Port
		}
		return strings.Compare(a.Proto, b.Proto)
	})
	return slices.Compact(ports)
}

// parseListeners reads a table such as /proc/net/tcp. Only sockets that can be
// reached through 127.0.0.1 count, and for UDP, where clients look the same as
// servers, only ports that are not handed out to clients.
func parseListeners(table, proto string, into map[string]mux.ListenPort) {
	const firstClientPort = 32768
	want := map[string]string{"tcp": "0A", "udp": "07"}[proto]
	for line := range strings.Lines(table) {
		f := strings.Fields(line)
		if len(f) < 10 || f[3] != want {
			continue
		}
		addr, hexPort, _ := strings.Cut(f[1], ":")
		port, err := strconv.ParseUint(hexPort, 16, 16)
		if err != nil || port == 0 || (proto == "udp" && port >= firstClientPort) {
			continue
		}
		wildcard := strings.Trim(addr, "0") == ""
		loopback := len(addr) == 8 && strings.HasSuffix(addr, "7F") // little endian
		if wildcard || loopback {
			into[f[9]] = mux.ListenPort{Proto: proto, Port: int(port)}
		}
	}
}

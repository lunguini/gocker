package enginevm

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"net/netip"
	"path/filepath"
	"slices"
	"strings"
)

// publishLabel remembers which address of the Mac a port was requested on,
// because Docker Engine cannot bind addresses that do not exist in the VM.
const publishLabel = "com.gocker.publish"

// createRewriter adapts container create requests to the VM.
type createRewriter struct {
	shares  []string // directories the running VM can see
	pending []string // configured ones that need a restart of the VM
	sockets []string // paths of gocker's own socket on the Mac
}

// rewrite returns the adapted body. Fields it does not know are passed on
// unchanged. An error is the user's to fix.
func (c createRewriter) rewrite(body []byte) ([]byte, error) {
	dec := json.NewDecoder(bytes.NewReader(body))
	dec.UseNumber()
	var req map[string]any
	if err := dec.Decode(&req); err != nil || req == nil {
		return body, nil // Docker Engine words the error better
	}
	host, ok := req["HostConfig"].(map[string]any)
	if !ok {
		host = map[string]any{}
		req["HostConfig"] = host
	}
	if err := c.binds(host); err != nil {
		return nil, err
	}
	addHostAlias(host)
	if addrs := liftAddresses(host); len(addrs) > 0 {
		labels, ok := req["Labels"].(map[string]any)
		if !ok {
			labels = map[string]any{}
			req["Labels"] = labels
		}
		enc, _ := json.Marshal(addrs)
		labels[publishLabel] = string(enc)
	}
	return json.Marshal(req)
}

func (c createRewriter) binds(host map[string]any) error {
	if binds, ok := host["Binds"].([]any); ok {
		for i, b := range binds {
			spec, _ := b.(string)
			src, rest, ok := strings.Cut(spec, ":")
			if !ok || !strings.HasPrefix(src, "/") {
				continue // a named volume
			}
			src, err := c.source(src)
			if err != nil {
				return err
			}
			binds[i] = src + ":" + rest
		}
	}
	if mounts, ok := host["Mounts"].([]any); ok {
		for _, m := range mounts {
			mount, _ := m.(map[string]any)
			src, _ := mount["Source"].(string)
			if mount["Type"] != "bind" || src == "" {
				continue
			}
			src, err := c.source(src)
			if err != nil {
				return err
			}
			mount["Source"] = src
		}
	}
	return nil
}

// source maps a bind mount's source to a path in the VM.
func (c createRewriter) source(path string) (string, error) {
	clean := filepath.Clean(path)
	if slices.Contains(c.sockets, clean) {
		return engineSocket, nil // "the Docker socket", from a container's view
	}
	// Anything else would silently become a folder on the VM's own disk, and
	// be lost with it.
	if clean == "/" || under(clean, vmPaths...) {
		return path, nil
	}
	real := resolve(clean)
	switch {
	case under(real, c.shares...):
		return path, nil
	case under(real, c.pending...):
		return "", fmt.Errorf("%s is not shared with the Docker VM yet. Run 'gocker daemon restart --vm' to apply the changed settings", path)
	}
	return "", fmt.Errorf("%s is not shared with the Docker VM. Add its folder to sharedVM.workspaceDirs in ~/.gocker/config.yaml, then run 'gocker daemon restart --vm'", path)
}

// vmPaths are places where a bind mount means the engine's machine, as
// monitoring tools and the like expect. None is a place to keep data.
var vmPaths = []string{
	"/proc", "/sys", "/dev", "/run", "/var/run", "/lib/modules", "/usr/src", "/var/lib/docker", "/var/log",
	"/etc/localtime", "/etc/timezone", "/etc/hosts", "/etc/hostname", "/etc/resolv.conf", "/etc/machine-id",
	"/etc/os-release", "/etc/passwd", "/etc/group", "/etc/ssl",
}

// resolve follows symbolic links on the Mac, also for paths that do not exist
// yet. /tmp and /var are links to folders in /private.
func resolve(path string) string {
	rest := ""
	for p := path; ; p = filepath.Dir(p) {
		if real, err := filepath.EvalSymlinks(p); err == nil {
			return filepath.Join(real, rest)
		}
		if p == "/" {
			return path
		}
		rest = filepath.Join(filepath.Base(p), rest)
	}
}

func under(path string, dirs ...string) bool {
	for _, d := range dirs {
		if path == d || d == "/" || strings.HasPrefix(path, d+"/") {
			return true
		}
	}
	return false
}

// addHostAlias makes host.docker.internal resolve, as Docker Desktop does.
func addHostAlias(host map[string]any) {
	if mode, _ := host["NetworkMode"].(string); strings.HasPrefix(mode, "container:") {
		return // shares the other container's hosts file; adding one is an error
	}
	hosts, _ := host["ExtraHosts"].([]any)
	for _, h := range hosts {
		if s, _ := h.(string); strings.HasPrefix(s, "host.docker.internal") {
			return
		}
	}
	host["ExtraHosts"] = append(hosts, "host.docker.internal:host-gateway")
}

// liftAddresses replaces addresses that only exist on the Mac by the VM's
// loopback and returns them by "<container port>:<host port>".
func liftAddresses(host map[string]any) map[string]string {
	lifted := map[string]string{}
	bindings, _ := host["PortBindings"].(map[string]any)
	for port, list := range bindings {
		entries, _ := list.([]any)
		for _, e := range entries {
			b, _ := e.(map[string]any)
			hostIP, _ := b["HostIp"].(string)
			ip, err := netip.ParseAddr(hostIP)
			if err != nil || ip.IsUnspecified() || ip == netip.AddrFrom4([4]byte{127, 0, 0, 1}) {
				continue
			}
			hostPort, _ := b["HostPort"].(string)
			lifted[port+":"+hostPort] = hostIP
			b["HostIp"] = "127.0.0.1"
		}
	}
	return lifted
}

// runningContainer is the part of a container summary that sync needs.
type runningContainer struct {
	Labels     map[string]string
	HostConfig struct{ NetworkMode string }
	Mounts     []struct{ Type, Source string }
	Ports      []struct {
		IP          string
		PrivatePort int
		PublicPort  int
		Type        string
	}
}

func (c runningContainer) published() (ports []Port) {
	lifted := liftedAddresses(c.Labels)
	for _, p := range c.Ports {
		if p.PublicPort == 0 {
			continue
		}
		key := fmt.Sprintf("%d/%s:", p.PrivatePort, p.Type)
		ip := p.IP
		if v, ok := lifted[fmt.Sprint(key, p.PublicPort)]; ok {
			ip = v
		} else if v, ok := lifted[key]; ok {
			ip = v
		}
		ports = append(ports, Port{Proto: p.Type, HostIP: normalizeIP(ip), Port: p.PublicPort})
	}
	return ports
}

func liftedAddresses(labels map[string]string) map[string]string {
	lifted := map[string]string{}
	_ = json.Unmarshal([]byte(labels[publishLabel]), &lifted)
	return lifted
}

// normalizeIP makes the two wildcard addresses equal: one listener on the Mac
// serves both.
func normalizeIP(ip string) string {
	if ip == "" || ip == "::" {
		return "0.0.0.0"
	}
	return ip
}

// startPorts returns the fixed ports a stopped container will publish, from
// its inspect data, and whether it is to be removed when it ends. defaultIP
// is what Docker Engine uses for "".
func startPorts(inspect []byte, defaultIP string) (ports []Port, autoRemove bool, err error) {
	var c struct {
		Config     struct{ Labels map[string]string }
		HostConfig struct {
			AutoRemove   bool
			NetworkMode  string
			PortBindings map[string][]struct{ HostIp, HostPort string } //nolint:revive // Docker's spelling
		}
		State struct{ Running bool }
	}
	if err := json.Unmarshal(inspect, &c); err != nil {
		return nil, false, errors.New("unexpected inspect data from Docker Engine")
	}
	if c.State.Running || c.HostConfig.NetworkMode == "host" || c.HostConfig.NetworkMode == "none" {
		return nil, false, nil
	}
	lifted := liftedAddresses(c.Config.Labels)
	for port, bindings := range c.HostConfig.PortBindings {
		_, proto, _ := strings.Cut(port, "/")
		if proto != "tcp" && proto != "udp" {
			continue
		}
		for _, b := range bindings {
			var n int
			if _, err := fmt.Sscanf(b.HostPort, "%d", &n); err != nil || n == 0 || strings.Contains(b.HostPort, "-") {
				continue // chosen by Docker Engine at start
			}
			ip := b.HostIp
			if v, ok := lifted[port+":"+b.HostPort]; ok {
				ip = v
			} else if ip == "" {
				ip = defaultIP
			}
			ports = append(ports, Port{Proto: proto, HostIP: normalizeIP(ip), Port: n})
		}
	}
	return ports, c.HostConfig.AutoRemove, nil
}

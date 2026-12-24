// Package guard is the host side of a sandbox's network. The sandbox VM has no
// network card: its only way out is a stream to the guard, which runs on the
// Mac, decides per host name, and adds API keys the sandbox never sees.
// Nothing inside the VM, root included, can change those decisions.
package guard

import (
	"context"
	"errors"
	"fmt"
	"net"
	"net/netip"
	"slices"
	"strconv"
	"strings"
	"time"
)

// Rule allows connections to one host name or, with a leading "*.", to all
// names below it.
type Rule struct {
	Host  string
	Ports []int
}

var defaultPorts = []int{80, 443}

// hostAlias is how sandboxes and containers address the Mac.
const hostAlias = "host.docker.internal"

// presets are short names for the hosts common tools need.
var presets = map[string][]string{
	"anthropic": {"api.anthropic.com", "claude.ai", "platform.claude.com", "console.anthropic.com"},
	"gemini":    {"generativelanguage.googleapis.com", "cloudcode-pa.googleapis.com", "oauth2.googleapis.com", "accounts.google.com"},
	"openai":    {"api.openai.com", "auth.openai.com", "chatgpt.com"},
	"github":    {"github.com", "github.com:22", "api.github.com", "codeload.github.com", "*.githubusercontent.com"},
	"npm":       {"registry.npmjs.org", "registry.yarnpkg.com"},
	"pypi":      {"pypi.org", "files.pythonhosted.org"},
	"go":        {"proxy.golang.org", "sum.golang.org"},
	"crates":    {"crates.io", "index.crates.io", "static.crates.io"},
	"debian":    {"deb.debian.org", "security.debian.org"},
}

// Presets lists the preset names.
func Presets() []string {
	names := make([]string, 0, len(presets))
	for n := range presets {
		names = append(names, n)
	}
	slices.Sort(names)
	return names
}

// ParseRules reads entries like "github", "example.com", "*.example.com" and
// "example.com:8443".
func ParseRules(entries []string) ([]Rule, error) {
	var rules []Rule
	for _, e := range entries {
		e = strings.ToLower(strings.TrimSpace(e))
		if hosts, ok := presets[e]; ok {
			sub, err := ParseRules(hosts)
			if err != nil {
				return nil, err
			}
			rules = append(rules, sub...)
			continue
		}
		host, ports := e, defaultPorts
		if h, p, err := net.SplitHostPort(e); err == nil {
			n, err := strconv.ParseUint(p, 10, 16)
			if err != nil || n == 0 {
				return nil, fmt.Errorf("invalid port in %q", e)
			}
			host, ports = h, []int{int(n)}
		} else if host == hostAlias {
			return nil, fmt.Errorf("%s needs a port, e.g. %s:3000", hostAlias, hostAlias)
		}
		host = strings.TrimSuffix(host, ".")
		name := strings.TrimPrefix(host, "*.")
		if !validHost(name) || !strings.Contains(name, ".") {
			return nil, fmt.Errorf("invalid host %q: use a name like example.com, *.example.com, example.com:8443, or one of %s", e, strings.Join(Presets(), ", "))
		}
		if _, err := netip.ParseAddr(name); err == nil {
			return nil, fmt.Errorf("%q: allow hosts by name, not by address", e)
		}
		rules = append(rules, Rule{Host: host, Ports: ports})
	}
	return rules, nil
}

func validHost(s string) bool {
	if s == "" || len(s) > 253 {
		return false
	}
	for label := range strings.SplitSeq(s, ".") {
		if label == "" || len(label) > 63 {
			return false
		}
		for _, c := range label {
			if (c < 'a' || c > 'z') && (c < '0' || c > '9') && c != '-' && c != '_' {
				return false
			}
		}
	}
	return true
}

func (r Rule) exact() bool { return !strings.HasPrefix(r.Host, "*.") }

func (r Rule) matches(host string) bool {
	if r.exact() {
		return host == r.Host
	}
	return strings.HasSuffix(host, r.Host[1:])
}

// allowedPorts returns the ports that rules open for host, and whether a rule
// names it exactly.
func allowedPorts(rules []Rule, host string) (ports []int, exact bool) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	// Not only tidiness: "::ffff:1.2.3.4%x.example.com" ends like a name below
	// example.com, and is an address to Go's resolver.
	if !validHost(host) {
		return nil, false
	}
	for _, r := range rules {
		if !r.matches(host) {
			continue
		}
		exact = exact || r.exact()
		for _, p := range r.Ports {
			if !slices.Contains(ports, p) {
				ports = append(ports, p)
			}
		}
	}
	return ports, exact
}

var errDenied = errors.New("not allowed by the sandbox's network policy")

// dial connects to host:port if rules allow it. The name is resolved here,
// once, and the checked address is the one connected to.
func dial(ctx context.Context, rules []Rule, host string, port int) (net.Conn, error) {
	host = strings.ToLower(strings.TrimSuffix(host, "."))
	ports, exact := allowedPorts(rules, host)
	if port < 1 || port > 65535 || !slices.Contains(ports, port) {
		return nil, errDenied
	}
	ctx, cancel := context.WithTimeout(ctx, 20*time.Second)
	defer cancel()
	d := &net.Dialer{}
	if host == hostAlias {
		c, err := d.DialContext(ctx, "tcp", net.JoinHostPort("127.0.0.1", strconv.Itoa(port)))
		if err != nil {
			c, err = d.DialContext(ctx, "tcp", net.JoinHostPort("::1", strconv.Itoa(port)))
		}
		return c, err
	}
	addrs, err := net.DefaultResolver.LookupNetIP(ctx, "ip", host)
	if err != nil {
		return nil, err
	}
	err = errDenied
	for _, a := range addrs {
		a = a.Unmap()
		if !reachableAddr(a, exact) {
			err = fmt.Errorf("%s resolves to the local address %s: %w", host, a, errDenied)
			continue
		}
		var c net.Conn
		if c, err = d.DialContext(ctx, "tcp", netip.AddrPortFrom(a, uint16(port)).String()); err == nil {
			return c, nil
		}
	}
	return nil, err
}

var sharedSpace = netip.MustParsePrefix("100.64.0.0/10") // carrier NAT, Tailscale

// reachableAddr keeps names from leading to services on the Mac or, unless
// the user named the host exactly, on the local network.
func reachableAddr(a netip.Addr, exact bool) bool {
	if !a.IsGlobalUnicast() { // loopback, link-local, multicast, unspecified
		return false
	}
	return exact || (!a.IsPrivate() && !sharedSpace.Contains(a))
}

package enginevm

import (
	"encoding/json"
	"os"
	"path/filepath"
	"reflect"
	"slices"
	"strings"
	"testing"
)

func rewriteJSON(t *testing.T, c createRewriter, in string) map[string]any {
	t.Helper()
	out, err := c.rewrite([]byte(in))
	if err != nil {
		t.Fatal(err)
	}
	var m map[string]any
	if err := json.Unmarshal(out, &m); err != nil {
		t.Fatal(err)
	}
	return m
}

func TestRewriteKeepsUnknownFieldsAndLargeNumbers(t *testing.T) {
	out, err := createRewriter{}.rewrite([]byte(`{"Image":"x","New":{"a":[1]},"HostConfig":{"Memory":9007199254740993}}`))
	if err != nil {
		t.Fatal(err)
	}
	for _, want := range []string{`"New":{"a":[1]}`, `9007199254740993`} {
		if !strings.Contains(string(out), want) {
			t.Errorf("%s lost: %s", want, out)
		}
	}
	if out, _ := (createRewriter{}).rewrite([]byte(`{broken`)); string(out) != `{broken` {
		t.Errorf("invalid JSON must reach Docker Engine unchanged, got %s", out)
	}
}

func TestBindSources(t *testing.T) {
	shared, err := filepath.EvalSymlinks(t.TempDir())
	if err != nil {
		t.Fatal(err)
	}
	outside, link := t.TempDir(), filepath.Join(shared, "link")
	if err := os.Symlink(outside, link); err != nil {
		t.Fatal(err)
	}
	c := createRewriter{shares: []string{shared}, sockets: []string{"/Users/me/.gocker/gocker.sock"}}
	for src, want := range map[string]string{
		shared:                          shared,
		shared + "/not/yet":             shared + "/not/yet",
		"/etc/localtime":                "/etc/localtime", // the VM's own
		"/Users/me/.gocker/gocker.sock": engineSocket,
		"/Users/somebody":               "",
		"/":                             "/",
		"/proc":                         "/proc",
		"/opt/data":                     "", // would live on the VM's disk
		"/srv/db":                       "",
		"/var/lib/postgresql":           "",
		"/etc/myapp":                    "",
		"/Volumes/USB/x":                "",
		link:                            "", // leads out of the shared folder
		shared + "-other":               "",
	} {
		got, err := c.source(src)
		if (err != nil) != (want == "") || got != want {
			t.Errorf("%s: got %q, %v; want %q", src, got, err, want)
		}
	}

	m := rewriteJSON(t, c, `{"HostConfig":{"Binds":["vol:/v","/Users/me/.gocker/gocker.sock:/s:ro"],"Mounts":[{"Type":"bind","Source":"/Users/me/.gocker/gocker.sock","Target":"/t"},{"Type":"volume","Source":"v"}]}}`)
	host := m["HostConfig"].(map[string]any)
	if got := host["Binds"]; !reflect.DeepEqual(got, []any{"vol:/v", engineSocket + ":/s:ro"}) {
		t.Errorf("binds: %v", got)
	}
	if got := host["Mounts"].([]any)[0].(map[string]any)["Source"]; got != engineSocket {
		t.Errorf("mount source: %v", got)
	}
}

func TestHostAlias(t *testing.T) {
	for in, want := range map[string]any{
		`{}`: []any{"host.docker.internal:host-gateway"},
		`{"HostConfig":{"ExtraHosts":["a:1.1.1.1"]}}`:                     []any{"a:1.1.1.1", "host.docker.internal:host-gateway"},
		`{"HostConfig":{"ExtraHosts":["host.docker.internal:10.0.0.1"]}}`: []any{"host.docker.internal:10.0.0.1"},
		`{"HostConfig":{"NetworkMode":"container:abc"}}`:                  nil,
	} {
		got := rewriteJSON(t, createRewriter{}, in)["HostConfig"].(map[string]any)["ExtraHosts"]
		if !reflect.DeepEqual(got, want) {
			t.Errorf("%s: got %v, want %v", in, got, want)
		}
	}
}

// A port asked for on an address of the Mac must be published there, although
// Docker Engine only ever sees the VM's loopback.
func TestAddressesOfTheMac(t *testing.T) {
	m := rewriteJSON(t, createRewriter{}, `{"HostConfig":{"PortBindings":{
		"80/tcp":[{"HostIp":"192.168.1.5","HostPort":"8080"}],
		"81/tcp":[{"HostIp":"192.168.1.5","HostPort":""}],
		"82/tcp":[{"HostIp":"","HostPort":"8082"}],
		"83/tcp":[{"HostIp":"0.0.0.0","HostPort":"8083"}]}}}`)
	label := m["Labels"].(map[string]any)[publishLabel].(string)
	bindings := m["HostConfig"].(map[string]any)["PortBindings"].(map[string]any)
	hostIP := func(port string) any { return bindings[port].([]any)[0].(map[string]any)["HostIp"] }
	if hostIP("80/tcp") != "127.0.0.1" || hostIP("82/tcp") != "" || hostIP("83/tcp") != "0.0.0.0" {
		t.Errorf("bindings: %v", bindings)
	}

	inspect, _ := json.Marshal(map[string]any{
		"Config":     map[string]any{"Labels": map[string]string{publishLabel: label}},
		"HostConfig": map[string]any{"PortBindings": bindings, "AutoRemove": true},
	})
	ports, autoRemove, err := startPorts(inspect, "127.0.0.1")
	if err != nil || !autoRemove {
		t.Fatalf("autoRemove %v, err %v", autoRemove, err)
	}
	slices.SortFunc(ports, func(a, b Port) int { return a.Port - b.Port })
	want := []Port{{"tcp", "192.168.1.5", 8080}, {"tcp", "127.0.0.1", 8082}, {"tcp", "0.0.0.0", 8083}}
	if !slices.Equal(ports, want) {
		t.Errorf("before start: %v, want %v", ports, want)
	}

	var running runningContainer
	list, _ := json.Marshal(map[string]any{
		"Labels": map[string]string{publishLabel: label},
		"Ports": []map[string]any{
			{"IP": "127.0.0.1", "PrivatePort": 80, "PublicPort": 8080, "Type": "tcp"},
			{"IP": "127.0.0.1", "PrivatePort": 81, "PublicPort": 32801, "Type": "tcp"},
			{"IP": "::", "PrivatePort": 83, "PublicPort": 8083, "Type": "tcp"},
			{"PrivatePort": 99, "Type": "tcp"},
		},
	})
	if err := json.Unmarshal(list, &running); err != nil {
		t.Fatal(err)
	}
	want = []Port{{"tcp", "192.168.1.5", 8080}, {"tcp", "192.168.1.5", 32801}, {"tcp", "0.0.0.0", 8083}}
	if got := running.published(); !slices.Equal(got, want) {
		t.Errorf("running: %v, want %v", got, want)
	}
}

func TestStartPortsSkipsWhatDockerDecides(t *testing.T) {
	for _, in := range []string{
		`{"HostConfig":{"NetworkMode":"host","PortBindings":{"80/tcp":[{"HostPort":"80"}]}}}`,
		`{"State":{"Running":true},"HostConfig":{"PortBindings":{"80/tcp":[{"HostPort":"80"}]}}}`,
		`{"HostConfig":{"PortBindings":{"80/tcp":[{"HostPort":"8000-8010"}],"81/tcp":[{"HostPort":"0"}],"82/sctp":[{"HostPort":"82"}]}}}`,
	} {
		if ports, _, err := startPorts([]byte(in), "127.0.0.1"); err != nil || len(ports) > 0 {
			t.Errorf("%s: %v, %v", in, ports, err)
		}
	}
}

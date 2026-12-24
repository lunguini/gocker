package api

import (
	"context"
	"encoding/json"
	"net/http"
	"net/url"
	"slices"
	"strings"
	"testing"

	"github.com/lunguini/gocker/engine"
)

func TestContainerCreate_CommandHasNoSeparator(t *testing.T) {
	var got []string
	srv := NewServer(&stubRuntime{containerCreate: func(_ context.Context, a []string) (string, error) {
		got = a
		return "id", nil
	}}, "")
	doPOST(t, srv, "/containers/create", `{"Image":"alpine","Cmd":["sh","-c","echo hi"]}`)
	if want := []string{"alpine", "sh", "-c", "echo hi"}; !slices.Equal(got, want) {
		t.Errorf("got %q, want %q (Apple's CLI executes a literal --)", got, want)
	}
}

func TestContainerCreate_AppliesMountsAndUser(t *testing.T) {
	var got []string
	srv := NewServer(&stubRuntime{containerCreate: func(_ context.Context, a []string) (string, error) {
		got = a
		return "id", nil
	}}, "")
	doPOST(t, srv, "/containers/create", `{"Image":"postgres:17","User":"1000","HostConfig":{"CapDrop":["ALL"],"ReadonlyRootfs":true,"Mounts":[
		{"Type":"volume","Source":"db","Target":"/var/lib/postgresql/data"},
		{"Type":"bind","Source":"/src","Target":"/app","ReadOnly":true},
		{"Type":"tmpfs","Target":"/run"}]}}`)
	joined := strings.Join(got, " ")
	for _, want := range []string{
		"-v db:/var/lib/postgresql/data", "-v /src:/app:ro", "--tmpfs /run",
		"-u 1000", "--cap-drop ALL", "--read-only",
		"PGDATA=", // the lost+found workaround must see Mounts too
	} {
		if !strings.Contains(joined, want) {
			t.Errorf("missing %q in %q", want, joined)
		}
	}
	rr := doPOST(t, srv, "/containers/create", `{"Image":"a","HostConfig":{"Mounts":[{"Type":"npipe","Target":"/x"}]}}`)
	if rr.Code != http.StatusBadRequest {
		t.Errorf("unsupported mount type: got %d, want 400", rr.Code)
	}
}

// Lists are piped into deletes, so a filter that cannot be applied must fail
// instead of matching everything.
func TestListFilters_NeverOvermatch(t *testing.T) {
	srv := NewServer(&stubRuntime{
		containerList: func(context.Context, bool) ([]engine.ContainerInfo, error) {
			return []engine.ContainerInfo{{ID: "1", Image: "docker.io/library/redis:latest"}, {ID: "2", Image: "nginx:1"}}, nil
		},
		volumeList: func(context.Context) ([]engine.VolumeInfo, error) {
			return []engine.VolumeInfo{{Name: "keep"}, {Name: "drop", Labels: map[string]string{"tmp": "1"}}}, nil
		},
	}, "")
	get := func(path, filters string) (int, []byte) {
		rr := doGET(t, srv, path+"?filters="+url.QueryEscape(filters))
		return rr.Code, rr.Body.Bytes()
	}

	_, body := get("/containers/json", `{"ancestor":["redis"]}`)
	var cs []ContainerJSON
	if err := json.Unmarshal(body, &cs); err != nil || len(cs) != 1 || cs[0].ID != "1" {
		t.Errorf("ancestor filter: %v %+v", err, cs)
	}
	_, body = get("/volumes", `{"label":{"tmp=1":true}}`)
	var vs VolumeListResponse
	if err := json.Unmarshal(body, &vs); err != nil || len(vs.Volumes) != 1 || vs.Volumes[0].Name != "drop" {
		t.Errorf("volume label filter: %v %s", err, body)
	}
	for _, path := range []string{"/containers/json", "/volumes", "/networks", "/images/json"} {
		if code, _ := get(path, `{"before":["x"]}`); code != http.StatusBadRequest {
			t.Errorf("%s with an unsupported filter: got %d, want 400", path, code)
		}
	}
}

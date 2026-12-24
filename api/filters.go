package api

import (
	"encoding/json"
	"fmt"
	"net/http"
	"slices"
	"strings"

	"github.com/lunguini/gocker/engine"
)

// listFilters models the Docker API filter query param for /containers/json
// (and similar list endpoints). The wire format is a JSON object mapping a
// filter category (label, name, id, status, …) to either a list of match
// strings or a map[string]bool "set". Compose v2 uses the map form:
//
//	{"label": {"com.docker.compose.project=tmf": true,
//	           "com.docker.compose.service=server": true,
//	           "com.docker.compose.config-hash": true}}
//
// Each label entry is either "key=value" (exact match) or a bare "key"
// (presence check).
type listFilters struct {
	labels   []labelConstraint
	names    []string
	ids      []string
	statuses []string
	// ancestors, drivers and dangling only apply to some resource kinds; the
	// handlers say which keys they support via rejectUnsupported.
	ancestors []string
	drivers   []string
	dangling  []string
	keys      []string // every category the client sent
}

// rejectUnsupported fails when the client sent a filter the endpoint cannot
// apply. Ignoring it would return unrelated resources, and lists are routinely
// piped into a delete: `docker rm $(docker ps -aqf ancestor=x)`.
func (f *listFilters) rejectUnsupported(supported ...string) error {
	for _, k := range f.keys {
		if !slices.Contains(supported, k) {
			return fmt.Errorf("filter %q is not supported by gocker", k)
		}
	}
	return nil
}

func (f *listFilters) matchLabels(labels map[string]string) bool {
	// Labels are ANDed across distinct constraints: Docker requires every
	// requested label to be present (and equal, when a value is given).
	for _, cst := range f.labels {
		v, ok := labels[cst.key]
		if !ok || (cst.hasV && v != cst.value) {
			return false
		}
	}
	return true
}

// matchNamed applies the filters shared by networks and volumes. Docker
// matches their names by substring.
func (f *listFilters) matchNamed(name, id, driver string, labels map[string]string) bool {
	if !f.matchLabels(labels) {
		return false
	}
	if len(f.names) > 0 && !slices.ContainsFunc(f.names, func(n string) bool { return strings.Contains(name, n) }) {
		return false
	}
	if len(f.ids) > 0 && !slices.ContainsFunc(f.ids, func(v string) bool { return strings.HasPrefix(id, v) }) {
		return false
	}
	return len(f.drivers) == 0 || slices.Contains(f.drivers, driver)
}

type labelConstraint struct {
	key   string
	value string
	hasV  bool
}

func (f *listFilters) match(c engine.ContainerInfo) bool {
	if !f.matchLabels(c.Labels) {
		return false
	}
	if len(f.ancestors) > 0 && !slices.ContainsFunc(f.ancestors, func(a string) bool { return sameImageRef(c.Image, a) }) {
		return false
	}
	// Within a single filter key (name, id, status) Docker ORs the values:
	// the container matches if it satisfies ANY of them. Distinct keys are
	// still ANDed (handled by the sequential returns below).
	if len(f.names) > 0 {
		name := strings.TrimPrefix(c.Name, "/")
		found := false
		for _, want := range f.names {
			if name == strings.TrimPrefix(want, "/") {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if len(f.ids) > 0 {
		found := false
		for _, want := range f.ids {
			if c.ID == want || strings.HasPrefix(c.ID, want) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	if len(f.statuses) > 0 {
		state := deriveContainerState(c.State, c.Status)
		found := false
		for _, want := range f.statuses {
			if state == strings.ToLower(strings.TrimSpace(want)) {
				found = true
				break
			}
		}
		if !found {
			return false
		}
	}
	return true
}

// parseListFilters decodes Docker's filters param. Accepts both the map
// shape ({"label":{"k":true}}) compose v2 uses and the array shape
// ({"label":["k=v"]}) older clients send.
func parseListFilters(raw string) (listFilters, error) {
	var f listFilters
	if raw == "" {
		return f, nil
	}
	var decoded map[string]json.RawMessage
	if err := json.Unmarshal([]byte(raw), &decoded); err != nil {
		return f, err
	}
	for key, body := range decoded {
		entries, err := decodeFilterEntries(body)
		if err != nil {
			return f, err
		}
		f.keys = append(f.keys, key)
		switch key {
		case "label":
			for _, e := range entries {
				f.labels = append(f.labels, parseLabelConstraint(e))
			}
		case "name":
			f.names = append(f.names, entries...)
		case "id":
			f.ids = append(f.ids, entries...)
		case "status":
			f.statuses = append(f.statuses, entries...)
		case "ancestor":
			f.ancestors = append(f.ancestors, entries...)
		case "driver":
			f.drivers = append(f.drivers, entries...)
		case "dangling":
			f.dangling = append(f.dangling, entries...)
		}
	}
	return f, nil
}

// sameImageRef compares image references regardless of Docker Hub's default
// prefix and an implied :latest.
func sameImageRef(a, b string) bool {
	norm := func(ref string) string {
		ref = strings.TrimPrefix(strings.TrimPrefix(ref, "docker.io/"), "library/")
		if !strings.Contains(ref, "@") && strings.LastIndex(ref, ":") <= strings.LastIndex(ref, "/") {
			ref += ":latest"
		}
		return ref
	}
	return norm(a) == norm(b)
}

// listFiltersFor parses the request's filters and answers 400 (returning
// ok=false) when they are malformed or not supported by the endpoint.
func listFiltersFor(w http.ResponseWriter, r *http.Request, supported ...string) (f listFilters, ok bool) {
	f, err := parseListFilters(r.URL.Query().Get("filters"))
	if err == nil {
		err = f.rejectUnsupported(supported...)
	}
	if err != nil {
		writeError(w, http.StatusBadRequest, "invalid filters: "+err.Error())
		return f, false
	}
	return f, true
}

func decodeFilterEntries(body json.RawMessage) ([]string, error) {
	var asMap map[string]bool
	if err := json.Unmarshal(body, &asMap); err == nil {
		out := make([]string, 0, len(asMap))
		for k, v := range asMap {
			if v {
				out = append(out, k)
			}
		}
		return out, nil
	}
	var asList []string
	if err := json.Unmarshal(body, &asList); err == nil {
		return asList, nil
	}
	// Docker also accepts a single string for some categories.
	var asStr string
	if err := json.Unmarshal(body, &asStr); err == nil && asStr != "" {
		return []string{asStr}, nil
	}
	return nil, nil
}

func parseLabelConstraint(entry string) labelConstraint {
	if key, value, ok := strings.Cut(entry, "="); ok {
		return labelConstraint{key: key, value: value, hasV: true}
	}
	return labelConstraint{key: entry}
}

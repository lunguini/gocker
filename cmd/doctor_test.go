package cmd

import (
	"strings"
	"testing"
)

func TestRenderDiagnostics_HealthyWhenNoFailures(t *testing.T) {
	checks := []diagCheck{
		{name: "Platform", detail: "darwin", status: statusOK},
		{name: "Daemon", detail: "not running", status: statusWarn},
	}
	out, healthy := renderDiagnostics(checks)
	if !healthy {
		t.Error("warnings alone should not mark unhealthy")
	}
	if !strings.Contains(out, "Platform") || !strings.Contains(out, "darwin") {
		t.Errorf("output missing check content: %q", out)
	}
}

func TestRenderDiagnostics_UnhealthyOnFailure(t *testing.T) {
	checks := []diagCheck{
		{name: "Container binary", detail: "missing", status: statusFail},
	}
	_, healthy := renderDiagnostics(checks)
	if healthy {
		t.Error("a failing check must mark the report unhealthy")
	}
}

func TestDamagedImages(t *testing.T) {
	got := damagedImages(`skipping unreadable image: ["error": notFound: "content with digest sha256:d4e0", "image": docker.io/adyjay/gocker:base-latest]
some other message
skipping unreadable image: ["image": ghcr.io/apple/containerization/vminit:0.26.3, "error": notFound: "content with digest sha256:4800"]
`)
	if len(got) != 2 || got[0] != "docker.io/adyjay/gocker:base-latest" || got[1] != "ghcr.io/apple/containerization/vminit:0.26.3" {
		t.Errorf("got %q", got)
	}
}

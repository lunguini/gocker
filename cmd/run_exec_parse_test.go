package cmd

import (
	"strings"
	"testing"
)

func TestParseRunArgs(t *testing.T) {
	for _, tt := range []struct{ in, want string }{
		{"--user 1000 --entrypoint /bin/echo alpine hi", "-u 1000 --entrypoint /bin/echo alpine hi"},
		{"-u 1000 alpine", "-u 1000 alpine"},
		{"--mount type=tmpfs,target=/x alpine", "--mount type=tmpfs,target=/x alpine"},
		{"--net host alpine", "--network host alpine"},
		{"--cap-drop ALL --read-only alpine", "--cap-drop ALL --read-only alpine"},
		// Unsupported flags must take their value with them, or the value
		// becomes the image name.
		{"--sysctl a=1 --volumes-from c alpine sh", "alpine sh"},
		{"-a STDOUT -a STDERR alpine", "alpine"},
		{"-Pd alpine", "-d alpine"},
		{"--rm=false alpine", "alpine"},
		{"--rm=true alpine", "--rm alpine"},
		{"alpine ls --user x -v /a:/b", "alpine ls --user x -v /a:/b"},
		{"-v data:/d alpine", "-v data:/d alpine"},
	} {
		got, _, err := parseRunArgs(strings.Fields(tt.in))
		if err != nil || strings.Join(got, " ") != tt.want {
			t.Errorf("%q:\n got %q (%v)\nwant %q", tt.in, strings.Join(got, " "), err, tt.want)
		}
	}
	t.Chdir(t.TempDir())
	got, _, _ := parseRunArgs([]string{"-v", "./data:/d", "alpine"})
	if !strings.HasPrefix(got[1], "/") || !strings.HasSuffix(got[1], "/data:/d") {
		t.Errorf("relative bind source not made absolute: %q", got[1])
	}
}

func TestParseExecArgs(t *testing.T) {
	for _, tt := range []struct {
		in, flags, rest string
		i, tty          bool
	}{
		{"web ls -it", "", "web ls -it", false, false},
		{"-it web sh", "", "web sh", true, true},
		{"--interactive --tty web sh", "", "web sh", true, true},
		{"-itu root web sh", "-u root", "web sh", true, true},
		{"-uroot web id", "-u root", "web id", false, false},
		{"--user=root --env A=b=c web env", "-u root -e A=b=c", "web env", false, false},
		{"-e A=1 -d web x", "-e A=1 -d", "web x", false, false},
		{"--privileged web id", "", "web id", false, false},
	} {
		opts, rest, err := parseExecArgs(strings.Fields(tt.in))
		if err != nil || strings.Join(opts.Flags, " ") != tt.flags || strings.Join(rest, " ") != tt.rest || opts.Interactive != tt.i || opts.TTY != tt.tty {
			t.Errorf("%q: got %+v %q (%v)", tt.in, opts, rest, err)
		}
	}
	if _, _, err := parseExecArgs([]string{"-u"}); err == nil {
		t.Error("missing value must be an error")
	}
}

func TestCheckCLIVersion(t *testing.T) {
	for out, want := range map[string]checkStatus{
		"container CLI version 1.1.0 (build: release, commit: 5973b9c)": statusWarn,
		"container CLI version 1.8.0 (build: release)":                  statusOK,
		"container CLI version 1.10.2":                                  statusOK,
		"garbage":                                                       statusWarn,
	} {
		if got := checkCLIVersion(out); got.status != want {
			t.Errorf("%q: got %+v", out, got)
		}
	}
}

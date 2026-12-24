package main

import (
	"maps"
	"testing"

	"github.com/lunguini/gocker/internal/mux"
)

func TestParseListeners(t *testing.T) {
	got := map[string]mux.ListenPort{}
	parseListeners(`  sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000:0050 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 11 1 0 100 0 0 10 0
   1: 0100007F:1F90 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 12 1 0 100 0 0 10 0
   2: 0240A8C0:0016 00000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 13 1 0 100 0 0 10 0
   3: 0100007F:1F90 0100007F:9C40 01 00000000:00000000 00:00000000 00000000     0        0 14 1 0 100 0 0 10 0
`, "tcp", got)
	parseListeners(`  sl  local_address                         remote_address                        st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode
   0: 00000000000000000000000000000000:0051 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 21 1 0 100 0 0 10 0
   1: 00000000000000000000000001000000:0052 00000000000000000000000000000000:0000 0A 00000000:00000000 00:00000000 00000000     0        0 22 1 0 100 0 0 10 0
`, "tcp", got)
	parseListeners(`   sl  local_address rem_address   st tx_queue rx_queue tr tm->when retrnsmt   uid  timeout inode ref pointer drops
  100: 00000000:0035 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 31 2 0 0
  101: 00000000:C350 00000000:0000 07 00000000:00000000 00:00000000 00000000     0        0 32 2 0 0
`, "udp", got)
	want := map[string]mux.ListenPort{"11": {Proto: "tcp", Port: 80}, "12": {Proto: "tcp", Port: 8080}, "21": {Proto: "tcp", Port: 81}, "31": {Proto: "udp", Port: 53}}
	if !maps.Equal(got, want) {
		t.Errorf("got %v, want %v", got, want)
	}
}

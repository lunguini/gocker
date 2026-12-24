package enginevm

import "testing"

func TestParseLoadFactor(t *testing.T) {
	for in, want := range map[string]int{
		"{ 2.10 3.00 4.00 }\n": 1, "{ 31,9 3 4 }": 1, "{ 64.0 1 1 }": 2, "{ 395.5 1 1 }": 4, "": 1, "x": 1,
	} {
		if got := parseLoadFactor(in, 16); got != want {
			t.Errorf("%q: got %d, want %d", in, got, want)
		}
	}
}

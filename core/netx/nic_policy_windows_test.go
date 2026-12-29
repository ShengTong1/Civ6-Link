package netx

import "testing"

func TestWindowsDADState(t *testing.T) {
	for _, tc := range []struct {
		name  string
		state int32
		want  bool
	}{
		{"Invalid", 0, false},
		{"Tentative", 1, false},
		{"Duplicate", 2, false},
		{"Deprecated", 3, false},
		{"Preferred", 4, true},
		{"Unknown", 5, false},
	} {
		t.Run(tc.name, func(t *testing.T) {
			if got := usableDADState(tc.state); got != tc.want {
				t.Fatalf("usableDADState(%d) = %t, want %t", tc.state, got, tc.want)
			}
		})
	}
}

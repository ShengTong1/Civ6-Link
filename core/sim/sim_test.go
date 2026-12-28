package sim

import "testing"

func TestDirected(t *testing.T) {
	for _, n := range []int{2, 3, 4, 6, 8} {
		r, e := Run(n)
		if e != nil || r.Directions != n*(n-1) || r.Packets != 8*n*(n-1) || r.Fanout != n-1 {
			t.Fatal(r, e)
		}
		t.Log(r)
	}
	if _, e := Run(99); e == nil {
		t.Fatal("count")
	}
}

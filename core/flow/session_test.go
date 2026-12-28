package flow

import "testing"

func TestABA(t *testing.T) {
	var req Ticket
	a, i := req.Begin()
	_, j := req.Begin()
	_, k := req.Begin()
	if a.Err() == nil || req.Active(i) || req.Active(j) || !req.Active(k) {
		t.Fatal("stale result")
	}
	req.Reset()
	if req.Active(k) {
		t.Fatal("clear did not cancel")
	}
}

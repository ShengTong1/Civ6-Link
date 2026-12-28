package flow

import "context"

// Ticket is owned by the UI thread. Every edit invalidates the previous result.
type Ticket struct {
	seq    uint64
	cancel context.CancelFunc
}

func (t *Ticket) Reset() {
	t.seq++
	if t.cancel != nil {
		t.cancel()
		t.cancel = nil
	}
}
func (t *Ticket) Begin() (context.Context, uint64) {
	t.Reset()
	ctx, cancel := context.WithCancel(context.Background())
	t.cancel = cancel
	return ctx, t.seq
}
func (t *Ticket) Active(seq uint64) bool { return t.seq == seq && t.cancel != nil }

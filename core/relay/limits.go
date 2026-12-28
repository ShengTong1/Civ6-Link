package relay

import "time"

// replay accepts unsigned 64-bit sequence numbers within a 256-packet window.
// Each slot stores its full sequence number, so advancing requires no shifts.
type replay struct {
	high uint64
	seen [256]uint64
}

func (r *replay) accept(seq uint64) bool {
	if seq == 0 || (seq <= r.high && r.high-seq >= uint64(len(r.seen))) {
		return false
	}
	slot := &r.seen[seq%uint64(len(r.seen))]
	if *slot == seq {
		return false
	}
	*slot = seq
	if seq > r.high {
		r.high = seq
	}
	return true
}

type bucket struct {
	last           time.Time
	packets, bytes float64
}

func (b *bucket) allow(now time.Time, size, pps, bps int) bool {
	seconds := now.Sub(b.last).Seconds()
	if b.last.IsZero() || seconds >= 2 {
		b.packets, b.bytes = 2*float64(pps), 2*float64(bps)
	} else if seconds > 0 {
		b.packets = min(2*float64(pps), b.packets+seconds*float64(pps))
		b.bytes = min(2*float64(bps), b.bytes+seconds*float64(bps))
	}
	b.last = now
	if b.packets < 1 || b.bytes < float64(size) {
		return false
	}
	b.packets--
	b.bytes -= float64(size)
	return true
}

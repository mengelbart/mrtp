// Package forward measures per-layer rates for RTP forwarding.
package forward

import (
	"sync"
	"time"
)

const (
	rateBuckets = 10
	rateBucket  = 100 * time.Millisecond
)

// Rates measures the bitrate of each layer of a track over the last second.
// It is safe for concurrent use.
type Rates struct {
	mu     sync.Mutex
	layers []rateWindow
}

type rateWindow struct {
	bytes [rateBuckets]int
	// slot holds the bucket number each entry of bytes counts.
	slot  [rateBuckets]int64
	first int64
	seen  bool
}

// NewRates returns a Rates for n layers.
func NewRates(n int) *Rates {
	return &Rates{layers: make([]rateWindow, n)}
}

// Add counts size bytes of layer i received at now.
func (r *Rates) Add(i, size int, now time.Time) {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i < 0 || i >= len(r.layers) {
		return
	}
	w := &r.layers[i]
	n := now.UnixNano() / int64(rateBucket)
	if !w.seen {
		w.seen, w.first = true, n
	}
	k := n % rateBuckets
	if w.slot[k] != n {
		w.slot[k], w.bytes[k] = n, 0
	}
	w.bytes[k] += size
}

// Bitrate returns the bitrate of layer i in bit/s at now, 0 if nothing
// arrived within the window.
func (r *Rates) Bitrate(i int, now time.Time) uint64 {
	r.mu.Lock()
	defer r.mu.Unlock()
	if i < 0 || i >= len(r.layers) || !r.layers[i].seen {
		return 0
	}
	w := &r.layers[i]
	n := now.UnixNano() / int64(rateBucket)
	total := 0
	for k := range w.bytes {
		if w.slot[k] > n-rateBuckets && w.slot[k] <= n {
			total += w.bytes[k]
		}
	}
	span := min(n-w.first+1, rateBuckets)
	return uint64(total) * 8 * uint64(time.Second) / (uint64(span) * uint64(rateBucket))
}

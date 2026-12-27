package proctrack

import "sync"

// BoundedBuffer is an io.Writer that retains at most maxBytes of one child
// stream, counting anything beyond the cap as dropped. A chatty child can
// then never grow operator memory without bound; the retained prefix and
// the dropped count are enough for diagnostics.
type BoundedBuffer struct {
	mu      sync.Mutex
	max     int
	buf     []byte
	dropped int64
}

// NewBoundedBuffer returns a buffer keeping at most maxBytes; maxBytes <= 0
// keeps nothing (only the dropped count), which callers should avoid.
func NewBoundedBuffer(maxBytes int) *BoundedBuffer {
	return &BoundedBuffer{max: maxBytes}
}

// Write always consumes the whole input and never fails: an overflow only
// drops bytes, so the child's writes (and its exit status) stay intact.
func (b *BoundedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()
	keep := min(max(b.max-len(b.buf), 0), len(p))
	b.buf = append(b.buf, p[:keep]...)
	b.dropped += int64(len(p) - keep)
	return len(p), nil
}

// Bytes returns a copy of the retained prefix.
func (b *BoundedBuffer) Bytes() []byte {
	b.mu.Lock()
	defer b.mu.Unlock()
	return append([]byte(nil), b.buf...)
}

// Dropped reports how many bytes overflowed the cap.
func (b *BoundedBuffer) Dropped() int64 {
	b.mu.Lock()
	defer b.mu.Unlock()
	return b.dropped
}

// Overflowed reports whether any byte was dropped.
func (b *BoundedBuffer) Overflowed() bool {
	return b.Dropped() > 0
}

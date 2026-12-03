package worker

import (
	"strings"
	"sync"
)

// CappedBuffer is a thread-safe byte buffer that retains only the tail of
// written data up to maxBytes. Once the limit is exceeded, older data is
// discarded and a truncation marker is inserted once. It is designed to
// replace unbounded strings.Builder instances that accumulate CLI output
// during long-running tasks, preventing OOM kills.
//
// The buffer is safe for concurrent use.
type CappedBuffer struct {
	mu        sync.Mutex
	buf       []byte
	maxBytes  int
	truncated bool
}

// truncationMarker is inserted once when the buffer first overflows.
var truncationMarker = []byte("\n...[output truncated — showing tail only]...\n")

// NewCappedBuffer creates a new CappedBuffer with the given byte limit.
// The limit must be positive; values ≤ 0 are treated as 1 to avoid
// degenerate cases.
func NewCappedBuffer(maxBytes int) *CappedBuffer {
	if maxBytes < 1 {
		maxBytes = 1
	}
	return &CappedBuffer{
		buf:      make([]byte, 0, maxBytes),
		maxBytes: maxBytes,
	}
}

// Write appends data to the buffer. If adding the data would exceed maxBytes,
// the oldest data is discarded to make room. A truncation marker is inserted
// once when the first overflow occurs. Returns the number of bytes written
// from p (always len(p)).
func (b *CappedBuffer) Write(p []byte) (int, error) {
	b.mu.Lock()
	defer b.mu.Unlock()

	// Fast path: still within budget.
	if !b.truncated && len(b.buf)+len(p) <= b.maxBytes {
		b.buf = append(b.buf, p...)
		return len(p), nil
	}

	// Overflow: keep only the tail. The marker is added by String, so sliding
	// the window never moves the whole buffer.
	b.truncated = true
	b.buf = append(b.buf, p...)
	if over := len(b.buf) - b.tailLimit(); over > 0 {
		b.buf = b.buf[over:]
	}

	return len(p), nil
}

// tailLimit is how many data bytes fit next to the marker. A buffer too small
// for the marker keeps data only.
func (b *CappedBuffer) tailLimit() int {
	if b.maxBytes <= len(truncationMarker) {
		return b.maxBytes
	}
	return b.maxBytes - len(truncationMarker)
}

// render returns the marker (when truncated) followed by the data.
func (b *CappedBuffer) render() string {
	if b.truncated && b.maxBytes > len(truncationMarker) {
		return string(truncationMarker) + string(b.buf)
	}
	return string(b.buf)
}

// WriteString is a convenience wrapper around Write for string input.
func (b *CappedBuffer) WriteString(s string) (int, error) {
	return b.Write([]byte(s))
}

// String returns the buffered content as valid UTF-8; a character cut in half
// by the byte limit is dropped.
func (b *CappedBuffer) String() string {
	b.mu.Lock()
	defer b.mu.Unlock()
	return strings.ToValidUTF8(b.render(), "")
}

// Len returns the current length of the buffered data in bytes.
func (b *CappedBuffer) Len() int {
	b.mu.Lock()
	defer b.mu.Unlock()
	return len(b.render())
}

// Reset resets the buffer to empty and clears the truncated flag.
func (b *CappedBuffer) Reset() {
	b.mu.Lock()
	defer b.mu.Unlock()
	b.buf = b.buf[:0]
	b.truncated = false
}

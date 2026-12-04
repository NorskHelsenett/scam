package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"io"
	"sync"
	"time"
)

const (
	// defaultBufferRecords / defaultBufferBytes bound the records held
	// for push. Bytes are the real constraint (GOMEMLIMIT is 96 MiB);
	// the record cap only guards against a flood of tiny lines.
	defaultBufferRecords = 20_000
	defaultBufferBytes   = 24 << 20
)

// LineCapture is an io.Writer that always writes to stdout and additionally
// buffers each JSON line for periodic push to SPAM.
//
// When the buffer is full the oldest records are dropped. Drops are
// counted (TakeDropped) so the push loop can log them and schedule a
// reconcile snapshot that restores what was lost. Writing never blocks:
// Write runs on informer goroutines and the slog handler.
type LineCapture struct {
	Stdout io.Writer
	// MaxRecords / MaxBytes override the defaults (tests). Zero means
	// default. Set before first use.
	MaxRecords int
	MaxBytes   int

	// outMu serialises writes to Stdout. slog locks per handler, but Log
	// and LogLocal are separate handlers on the same stdout, and a record
	// over PIPE_BUF can be split by the kernel, so concurrent writes
	// could interleave lines. Separate from mu so stdout I/O never holds
	// up the push loop's buffer operations.
	outMu sync.Mutex

	mu      sync.Mutex
	buf     []json.RawMessage
	size    int    // sum of len(buf[i])
	dropped uint64 // dropped since the last TakeDropped
	total   uint64 // dropped over the process lifetime
	stalled bool   // push loop is backing off; pacing must not wait
	drained chan struct{}
	kick    chan struct{}
}

func (lc *LineCapture) maxRecords() int {
	if lc.MaxRecords > 0 {
		return lc.MaxRecords
	}
	return defaultBufferRecords
}

func (lc *LineCapture) maxBytes() int {
	if lc.MaxBytes > 0 {
		return lc.MaxBytes
	}
	return defaultBufferBytes
}

// init lazily creates the channels; callers hold mu.
func (lc *LineCapture) init() {
	if lc.drained == nil {
		lc.drained = make(chan struct{})
		lc.kick = make(chan struct{}, 1)
	}
}

func (lc *LineCapture) Write(p []byte) (int, error) {
	lc.outMu.Lock()
	n, err := lc.Stdout.Write(p)
	lc.outMu.Unlock()
	trimmed := bytes.TrimSpace(p)
	if len(trimmed) > 0 && trimmed[0] == '{' {
		rec := json.RawMessage(append([]byte(nil), trimmed...))
		lc.mu.Lock()
		lc.init()
		lc.buf = append(lc.buf, rec)
		lc.size += len(rec)
		lc.evictLocked()
		full := len(lc.buf) >= pushBatchLimit || lc.size >= pushBatchMaxBytes
		lc.mu.Unlock()
		if full {
			// A full batch is waiting: wake the push loop now rather
			// than at the next tick (non-blocking; one pending kick is
			// enough).
			select {
			case lc.kick <- struct{}{}:
			default:
			}
		}
	}
	return n, err
}

// Direct returns a writer to Stdout that shares Write's stdout lock but
// does not buffer: for LogLocal, whose lines must not be pushed.
func (lc *LineCapture) Direct() io.Writer { return directWriter{lc} }

type directWriter struct{ lc *LineCapture }

func (d directWriter) Write(p []byte) (int, error) {
	d.lc.outMu.Lock()
	defer d.lc.outMu.Unlock()
	return d.lc.Stdout.Write(p)
}

// evictLocked drops the oldest records until both caps hold. Never
// drops the newest record, so one record larger than MaxBytes still
// gets a chance to be sent (and, if SPAM refuses it, is dropped as
// poison by the push loop).
func (lc *LineCapture) evictLocked() {
	maxR, maxB := lc.maxRecords(), lc.maxBytes()
	drop := 0
	size := lc.size
	for drop < len(lc.buf)-1 && (len(lc.buf)-drop > maxR || size > maxB) {
		size -= len(lc.buf[drop])
		drop++
	}
	if drop == 0 {
		return
	}
	for i := range drop {
		lc.buf[i] = nil // release for GC
	}
	lc.buf = lc.buf[drop:]
	lc.size = size
	lc.dropped += uint64(drop)
	lc.total += uint64(drop)
}

// Flush takes every buffered record.
func (lc *LineCapture) Flush() []json.RawMessage {
	lc.mu.Lock()
	lc.init()
	lines := lc.buf
	lc.buf = nil
	lc.size = 0
	close(lc.drained)
	lc.drained = make(chan struct{})
	lc.mu.Unlock()
	return lines
}

// Rebuffer puts unsent records back, ahead of anything written since,
// for retry on the next tick. Overflow drops the oldest and is counted.
func (lc *LineCapture) Rebuffer(records []json.RawMessage) {
	if len(records) == 0 {
		return
	}
	lc.mu.Lock()
	lc.init()
	for _, r := range records {
		lc.size += len(r)
	}
	lc.buf = append(append(make([]json.RawMessage, 0, len(records)+len(lc.buf)), records...), lc.buf...)
	lc.evictLocked()
	lc.mu.Unlock()
}

// TakeDropped returns the records dropped since the last call and
// resets that count.
func (lc *LineCapture) TakeDropped() uint64 {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	n := lc.dropped
	lc.dropped = 0
	return n
}

// Stats reports the buffer depth and lifetime drop count.
func (lc *LineCapture) Stats() (records, bytes int, droppedTotal uint64) {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	return len(lc.buf), lc.size, lc.total
}

// Kick is signalled when a full batch is waiting.
func (lc *LineCapture) Kick() <-chan struct{} {
	lc.mu.Lock()
	defer lc.mu.Unlock()
	lc.init()
	return lc.kick
}

// SetStalled is set by the push loop while it backs off. A stalled
// buffer won't drain, so WaitForRoom returns at once instead of
// holding the snapshot emitter.
func (lc *LineCapture) SetStalled(v bool) {
	lc.mu.Lock()
	lc.stalled = v
	lc.mu.Unlock()
}

// WaitForRoom blocks while the buffer is above half its caps, until
// the push loop drains it, the loop stalls, ctx ends, or deadline
// passes. It returns false once the deadline has passed, so callers
// can stop pacing for the rest of a snapshot.
//
// A full snapshot of a large cluster is written far faster than it can
// be pushed. Without pacing it overruns the buffer and the oldest
// records (SNAPSHOT_BEGIN and the first INITIALs) are dropped on every
// start; pacing lets the push loop keep up.
func (lc *LineCapture) WaitForRoom(ctx context.Context, deadline time.Time) bool {
	for {
		lc.mu.Lock()
		lc.init()
		room := len(lc.buf) < lc.maxRecords()/2 && lc.size < lc.maxBytes()/2
		stalled := lc.stalled
		drained := lc.drained
		lc.mu.Unlock()
		if room || stalled {
			return true
		}
		wait := time.Until(deadline)
		if wait <= 0 {
			return false
		}
		t := time.NewTimer(wait)
		select {
		case <-drained:
			t.Stop()
		case <-ctx.Done():
			t.Stop()
			return false
		case <-t.C:
			return false
		}
	}
}

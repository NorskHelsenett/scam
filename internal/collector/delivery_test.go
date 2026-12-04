package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"log/slog"
	"net/http"
	"reflect"
	"strings"
	"sync"
	"sync/atomic"
	"testing"
	"time"
)

// fakeClock is advanced by hand; the pusher reads it through p.now.
type fakeClock struct{ t time.Time }

func (c *fakeClock) now() time.Time          { return c.t }
func (c *fakeClock) advance(d time.Duration) { c.t = c.t.Add(d) }

// triggerCounter counts reconcile triggers. The pusher fires them on a
// goroutine, so tests wait with waitFired.
type triggerCounter struct {
	n  atomic.Int64
	ch chan struct{}
}

func newTriggerCounter() *triggerCounter {
	return &triggerCounter{ch: make(chan struct{}, 16)}
}

func (tc *triggerCounter) fire() {
	tc.n.Add(1)
	tc.ch <- struct{}{}
}

func (tc *triggerCounter) waitFired(t *testing.T) {
	t.Helper()
	select {
	case <-tc.ch:
	case <-time.After(5 * time.Second):
		t.Fatal("reconcile trigger did not fire")
	}
}

// assertNotFired checks no trigger is pending. Triggers are started
// synchronously by tick (only the call runs on a goroutine), so a short
// wait is enough to catch one.
func (tc *triggerCounter) assertNotFired(t *testing.T) {
	t.Helper()
	select {
	case <-tc.ch:
		t.Fatal("reconcile trigger fired unexpectedly")
	case <-time.After(50 * time.Millisecond):
	}
}

func resetDeliveryStats() {
	deliveryStats.capture.Store(nil)
	deliveryStats.consecutiveFailures.Store(0)
	deliveryStats.lastSuccessUnix.Store(0)
	deliveryStats.poisonedTotal.Store(0)
}

func newTestPusher(t *testing.T, spam *fakeSPAM, lc *LineCapture, trigger func()) (*pusher, *fakeClock) {
	t.Helper()
	resetDeliveryStats()
	clock := &fakeClock{t: time.Date(2026, 1, 1, 0, 0, 0, 0, time.UTC)}
	p := newPusher(spam.url(), lc, trigger)
	p.now = clock.now
	return p, clock
}

func newCapture() *LineCapture { return &LineCapture{Stdout: &discardWriter{}} }

func ids(from, to uint64) []uint64 {
	var out []uint64
	for i := from; i <= to; i++ {
		out = append(out, i)
	}
	return out
}

// --- Fix 1: shutdown flush -------------------------------------------

func TestPushLoopFlushesOnCancel(t *testing.T) {
	resetDeliveryStats()
	spam := newFakeSPAM(t, false)
	lc := newCapture()
	for i := uint64(1); i <= 50; i++ {
		writeLines(lc, rec("Container", "INITIAL", i))
	}

	ctx, cancel := context.WithCancel(context.Background())
	done := make(chan struct{})
	go func() {
		defer close(done)
		PushLoop(ctx, spam.url(), lc, nil)
	}()
	// PushInterval is 30s and 50 records is below the kick threshold,
	// so nothing is pushed until cancel: the final flush must do it.
	cancel()
	select {
	case <-done:
	case <-time.After(ShutdownFlushTimeout + 5*time.Second):
		t.Fatal("PushLoop did not return after cancel")
	}
	if got := spam.acceptedIDs(); !reflect.DeepEqual(got, ids(1, 50)) {
		t.Fatalf("final flush delivered %v, want 1..50", got)
	}
	if n, _, _ := lc.Stats(); n != 0 {
		t.Errorf("buffer holds %d records after final flush", n)
	}
}

func TestPushLoopKickFlushesFullBatch(t *testing.T) {
	resetDeliveryStats()
	spam := newFakeSPAM(t, false)
	lc := newCapture()
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	done := make(chan struct{})
	go func() {
		defer close(done)
		PushLoop(ctx, spam.url(), lc, nil)
	}()
	// A full batch wakes the loop long before the 30s ticker.
	for i := uint64(1); i <= pushBatchLimit; i++ {
		writeLines(lc, rec("Container", "INITIAL", i))
	}
	deadline := time.Now().Add(5 * time.Second)
	for spam.postCount() == 0 {
		if time.Now().After(deadline) {
			t.Fatal("full buffer did not wake the push loop")
		}
		time.Sleep(10 * time.Millisecond)
	}
	cancel()
	<-done
}

// --- Fix 2: backoff ----------------------------------------------------

func TestPushBackoffGrowsAndResets(t *testing.T) {
	spam := newFakeSPAM(t, false)
	spam.setStatus(func([]json.RawMessage) int { return http.StatusServiceUnavailable })
	lc := newCapture()
	p, clock := newTestPusher(t, spam, lc, nil)
	writeLines(lc, rec("Container", "INITIAL", 1))

	want := []time.Duration{
		30 * time.Second, time.Minute, 2 * time.Minute, 4 * time.Minute,
		5 * time.Minute, 5 * time.Minute, // capped at maxBackoff
	}
	for i, w := range want {
		posts := spam.postCount()
		p.tick(context.Background())
		if spam.postCount() != posts+1 {
			t.Fatalf("attempt %d: expected a POST", i)
		}
		if p.level != w {
			t.Fatalf("attempt %d: backoff = %v, want %v", i, p.level, w)
		}
		if got := deliveryStats.consecutiveFailures.Load(); got != int64(i+1) {
			t.Errorf("attempt %d: consecutive failures = %d", i, got)
		}
		// Ticks before retryAt must not touch SPAM.
		clock.advance(w - time.Second)
		p.tick(context.Background())
		if spam.postCount() != posts+1 {
			t.Fatalf("attempt %d: pushed during backoff", i)
		}
		clock.advance(time.Second)
	}

	// Stalled while backing off: a snapshot must not wait on a drain.
	if !lc.WaitForRoom(context.Background(), time.Now().Add(time.Hour)) {
		t.Error("WaitForRoom should return at once while stalled")
	}

	// Recovery: one success resets everything.
	spam.setStatus(nil)
	p.tick(context.Background())
	if p.level != 0 || !p.retryAt.IsZero() {
		t.Errorf("after success: level=%v retryAt=%v, want reset", p.level, p.retryAt)
	}
	if deliveryStats.consecutiveFailures.Load() != 0 || deliveryStats.lastSuccessUnix.Load() != clock.t.Unix() {
		t.Error("delivery stats not reset on success")
	}
	if got := spam.acceptedIDs(); !reflect.DeepEqual(got, []uint64{1}) {
		t.Errorf("record not delivered after recovery: %v", got)
	}
}

func TestNextBackoff(t *testing.T) {
	tests := []struct {
		current time.Duration
		want    time.Duration
	}{
		{0, PushInterval},
		{PushInterval, 2 * PushInterval},
		{2 * PushInterval, 4 * PushInterval},
		{3 * time.Minute, 5 * time.Minute}, // capped at maxBackoff
		{5 * time.Minute, 5 * time.Minute}, // already at cap
	}
	for _, tt := range tests {
		if got := NextBackoff(tt.current); got != tt.want {
			t.Errorf("NextBackoff(%v) = %v, want %v", tt.current, got, tt.want)
		}
	}
}

// --- Fix 3: overflow ---------------------------------------------------

func TestOverflowCountedAndReconciled(t *testing.T) {
	spam := newFakeSPAM(t, false)
	lc := &LineCapture{Stdout: &discardWriter{}, MaxRecords: 5}
	tc := newTriggerCounter()
	p, clock := newTestPusher(t, spam, lc, tc.fire)

	for i := uint64(1); i <= 8; i++ {
		writeLines(lc, rec("Container", "INITIAL", i))
	}
	if _, _, total := lc.Stats(); total != 3 {
		t.Fatalf("dropped total = %d, want 3", total)
	}

	p.tick(context.Background())
	// The newest five survive, in order.
	if got := spam.acceptedIDs(); !reflect.DeepEqual(got, ids(4, 8)) {
		t.Fatalf("delivered %v, want 4..8", got)
	}
	tc.waitFired(t) // buffer drained: the owed reconcile fires
	if p.needReconcile {
		t.Error("needReconcile should clear once fired")
	}

	// A second overflow inside the cooldown waits for it.
	for i := uint64(9); i <= 16; i++ {
		writeLines(lc, rec("Container", "INITIAL", i))
	}
	clock.advance(time.Minute)
	p.tick(context.Background())
	tc.assertNotFired(t)
	if !p.needReconcile {
		t.Fatal("drop must stay owed during the cooldown")
	}
	// After the cooldown, an empty tick pays the debt.
	clock.advance(snapshotCooldown)
	p.tick(context.Background())
	tc.waitFired(t)
	if got := tc.n.Load(); got != 2 {
		t.Errorf("triggers = %d, want 2", got)
	}
}

func TestOverflowReconcileWaitsForDrain(t *testing.T) {
	spam := newFakeSPAM(t, false)
	spam.setStatus(func([]json.RawMessage) int { return http.StatusServiceUnavailable })
	lc := &LineCapture{Stdout: &discardWriter{}, MaxRecords: 3}
	tc := newTriggerCounter()
	p, clock := newTestPusher(t, spam, lc, tc.fire)

	for i := uint64(1); i <= 5; i++ {
		writeLines(lc, rec("Container", "INITIAL", i))
	}
	p.tick(context.Background()) // fails: buffer not drained
	tc.assertNotFired(t)

	spam.setStatus(nil)
	clock.advance(p.level)
	p.tick(context.Background())
	tc.waitFired(t)
}

func TestLineCaptureByteCap(t *testing.T) {
	lc := &LineCapture{Stdout: &discardWriter{}, MaxBytes: 300}
	r := rec("Container", "INITIAL", 1) // ~95 bytes
	for range 10 {
		writeLines(lc, r)
	}
	n, size, total := lc.Stats()
	if size > 300 || n != 300/len(r) {
		t.Errorf("records=%d bytes=%d, want %d records within 300 bytes", n, size, 300/len(r))
	}
	if total != uint64(10-n) {
		t.Errorf("dropped=%d, want %d", total, 10-n)
	}
	if lc.TakeDropped() != total || lc.TakeDropped() != 0 {
		t.Error("TakeDropped should return the count once")
	}
}

func TestLineCaptureKeepsOversizedNewest(t *testing.T) {
	lc := &LineCapture{Stdout: &discardWriter{}, MaxBytes: 100}
	writeLines(lc, rec("Container", "INITIAL", 1))
	big := json.RawMessage(`{"pad":"` + strings.Repeat("x", 500) + `"}`)
	writeLines(lc, big)
	recs := lc.Flush()
	if len(recs) != 1 || !bytes.Equal(recs[0], big) {
		t.Fatalf("want only the oversized newest record kept, got %d records", len(recs))
	}
}

func TestRebufferOrderAndAccounting(t *testing.T) {
	lc := newCapture()
	writeLines(lc, rec("Container", "INITIAL", 1), rec("Container", "INITIAL", 2))
	first := lc.Flush()
	writeLines(lc, rec("Container", "INITIAL", 3))
	lc.Rebuffer(first)
	got := lc.Flush()
	var order []uint64
	for _, r := range got {
		order = append(order, scanMaxEventID([]json.RawMessage{r}))
	}
	if !reflect.DeepEqual(order, []uint64{1, 2, 3}) {
		t.Errorf("rebuffer order = %v, want [1 2 3]", order)
	}
	if n, size, _ := lc.Stats(); n != 0 || size != 0 {
		t.Errorf("after flush: records=%d bytes=%d", n, size)
	}
}

func TestLineCaptureBasic(t *testing.T) {
	lc := newCapture()
	_, _ = lc.Write([]byte(`{"msg":"hello"}` + "\n"))
	_, _ = lc.Write([]byte("plain text\n")) // not JSON: not buffered
	_, _ = lc.Write([]byte(`{"msg":"world"}` + "\n"))
	records := lc.Flush()
	if len(records) != 2 || string(records[0]) != `{"msg":"hello"}` {
		t.Fatalf("records = %q", records)
	}
	if more := lc.Flush(); len(more) != 0 {
		t.Errorf("expected 0 after flush, got %d", len(more))
	}
}

func TestWaitForRoom(t *testing.T) {
	lc := &LineCapture{Stdout: &discardWriter{}, MaxRecords: 4}
	if !lc.WaitForRoom(context.Background(), time.Now().Add(time.Hour)) {
		t.Fatal("empty buffer has room")
	}
	writeLines(lc, rec("Container", "INITIAL", 1), rec("Container", "INITIAL", 2))

	done := make(chan bool, 1)
	go func() { done <- lc.WaitForRoom(context.Background(), time.Now().Add(time.Hour)) }()
	select {
	case <-done:
		t.Fatal("returned while the buffer was at half its cap")
	case <-time.After(50 * time.Millisecond):
	}
	lc.Flush()
	select {
	case ok := <-done:
		if !ok {
			t.Error("want true after drain")
		}
	case <-time.After(5 * time.Second):
		t.Fatal("did not wake on drain")
	}

	writeLines(lc, rec("Container", "INITIAL", 3), rec("Container", "INITIAL", 4))
	if lc.WaitForRoom(context.Background(), time.Now().Add(-time.Second)) {
		t.Error("past deadline: want false")
	}
	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	if lc.WaitForRoom(ctx, time.Now().Add(time.Hour)) {
		t.Error("cancelled ctx: want false")
	}
}

func TestPaceSnapshotStopsAfterDeadline(t *testing.T) {
	calls := 0
	SnapshotPace = func(time.Time) bool { calls++; return false }
	defer func() { SnapshotPace = nil; paceUntil = time.Time{} }()
	paceUntil = time.Now().Add(time.Minute)
	paceSnapshot()
	paceSnapshot()
	if calls != 1 {
		t.Errorf("pacer called %d times, want 1 (stop after the budget is spent)", calls)
	}
}

// --- Fix 4: poison records ------------------------------------------------

func TestPoisonRecordIsolated(t *testing.T) {
	for _, status := range []int{http.StatusBadRequest, http.StatusRequestEntityTooLarge} {
		t.Run(http.StatusText(status), func(t *testing.T) {
			spam := newFakeSPAM(t, false)
			spam.setStatus(func(batch []json.RawMessage) int {
				for _, r := range batch {
					if bytes.Contains(r, []byte(`"uid-4"`)) {
						return status
					}
				}
				return 0
			})
			lc := newCapture()
			p, _ := newTestPusher(t, spam, lc, nil)
			for i := uint64(1); i <= 10; i++ {
				writeLines(lc, rec("Container", "INITIAL", i))
			}
			p.tick(context.Background())

			want := []uint64{1, 2, 3, 5, 6, 7, 8, 9, 10}
			if got := spam.acceptedIDs(); !reflect.DeepEqual(got, want) {
				t.Fatalf("delivered %v, want %v", got, want)
			}
			if got := deliveryStats.poisonedTotal.Load(); got != 1 {
				t.Errorf("rejected total = %d, want 1", got)
			}
			if p.level != 0 {
				t.Errorf("a poison record must not trigger backoff (level %v)", p.level)
			}
			if n, _, _ := lc.Stats(); n != 0 {
				t.Errorf("%d records left in the buffer", n)
			}
		})
	}
}

func TestServerErrorStillRetried(t *testing.T) {
	spam := newFakeSPAM(t, false)
	spam.setStatus(func([]json.RawMessage) int { return http.StatusInternalServerError })
	lc := newCapture()
	p, _ := newTestPusher(t, spam, lc, nil)
	for i := uint64(1); i <= 10; i++ {
		writeLines(lc, rec("Container", "INITIAL", i))
	}
	p.tick(context.Background())
	if n, _, _ := lc.Stats(); n != 10 {
		t.Errorf("5xx must rebuffer the batch: %d records buffered, want 10", n)
	}
	if deliveryStats.poisonedTotal.Load() != 0 {
		t.Error("5xx must not drop records")
	}
	if spam.postCount() != 1 {
		t.Errorf("5xx must not bisect: %d posts", spam.postCount())
	}
}

func TestOversizedRecordAgainstBodyLimit(t *testing.T) {
	// A single record over SPAM's 10 MiB limit goes out alone (batchEnd)
	// and is refused by MaxBytesReader with a 400, as real SPAM does.
	spam := newFakeSPAM(t, false)
	lc := newCapture()
	p, _ := newTestPusher(t, spam, lc, nil)
	huge := json.RawMessage(`{"msg":"INITIAL","kind":"HostRule","event_id":2,"cluster_id":"test-cluster","uid":"uid-2","spec":"` +
		strings.Repeat("x", spamMaxBody) + `"}`)
	writeLines(lc, rec("Container", "INITIAL", 1))
	writeLines(lc, huge)
	writeLines(lc, rec("Container", "INITIAL", 3))
	p.tick(context.Background())
	if got := spam.acceptedIDs(); !reflect.DeepEqual(got, []uint64{1, 3}) {
		t.Fatalf("delivered %v, want [1 3]", got)
	}
	if deliveryStats.poisonedTotal.Load() != 1 {
		t.Error("oversized record should be dropped as rejected")
	}
}

func TestBatchEnd(t *testing.T) {
	small := json.RawMessage(`{"i":1}`)
	big := json.RawMessage(bytes.Repeat([]byte("x"), pushBatchMaxBytes/3))

	many := make([]json.RawMessage, pushBatchLimit+5)
	for i := range many {
		many[i] = small
	}
	if got := batchEnd(many); got != pushBatchLimit {
		t.Errorf("count cap: got %d, want %d", got, pushBatchLimit)
	}
	if got := batchEnd([]json.RawMessage{big, big, big, big}); got != 2 {
		t.Errorf("byte cap: got %d, want 2", got)
	}
	huge := json.RawMessage(bytes.Repeat([]byte("x"), pushBatchMaxBytes+1))
	if got := batchEnd([]json.RawMessage{huge, small}); got != 1 {
		t.Errorf("oversized single record: got %d, want 1", got)
	}
	if got := batchEnd(nil); got != 0 {
		t.Errorf("empty: got %d, want 0", got)
	}
}

// --- ACK behaviour against old and new SPAM --------------------------------
//
// SCAM's ACK comparison is unchanged here; these pin down how it plays
// against each server so the SPAM-side fix can be checked end to end.
// A batch whose highest id is a Snapshot record fires a reconcile on
// every cooldown against old SPAM (the loop SPAM #184 fixes) and not
// against new SPAM. The restart case is TestRestartSequence.

func TestACKAgainstOldAndNewSPAM(t *testing.T) {
	scenarios := []struct {
		name        string
		batch       []json.RawMessage
		wantFireOld bool
		wantFireNew bool
	}{
		{
			name: "snapshot envelope carries the highest id",
			batch: []json.RawMessage{
				rec("Container", "ADD", 1),
				snapRec("SNAPSHOT_BEGIN", "reconcile", 2),
				snapRec("SNAPSHOT_END", "", 3),
			},
			wantFireOld: true,
			wantFireNew: false,
		},
		{
			name: "only resource records",
			batch: []json.RawMessage{
				rec("Container", "ADD", 1),
				rec("Service", "ADD", 2),
			},
			wantFireOld: false,
			wantFireNew: false,
		},
	}
	for _, sc := range scenarios {
		for _, newRules := range []bool{false, true} {
			name := sc.name + "/old SPAM"
			want := sc.wantFireOld
			if newRules {
				name = sc.name + "/new SPAM"
				want = sc.wantFireNew
			}
			t.Run(name, func(t *testing.T) {
				spam := newFakeSPAM(t, newRules)
				lc := newCapture()
				tc := newTriggerCounter()
				p, _ := newTestPusher(t, spam, lc, tc.fire)
				writeLines(lc, sc.batch...)
				p.tick(context.Background())
				if want {
					tc.waitFired(t)
				} else {
					tc.assertNotFired(t)
				}
			})
		}
	}
}

// TestRestartSequence: process A pushes 1..150, then process B starts
// again at 1 and pushes its init snapshot. New SPAM acknowledges B's
// init batch at B's own max, so no reconcile fires; old SPAM keeps A's
// watermark and B sees a mismatch on every cooldown.
func TestRestartSequence(t *testing.T) {
	for _, newRules := range []bool{false, true} {
		name := "old SPAM"
		if newRules {
			name = "new SPAM"
		}
		t.Run(name, func(t *testing.T) {
			spam := newFakeSPAM(t, newRules)

			lcA := newCapture()
			pA, _ := newTestPusher(t, spam, lcA, nil)
			writeLines(lcA, snapRec("SNAPSHOT_BEGIN", "init", 1))
			for i := uint64(2); i <= 99; i++ {
				writeLines(lcA, rec("Container", "INITIAL", i))
			}
			writeLines(lcA, snapRec("SNAPSHOT_END", "", 100))
			for i := uint64(101); i <= 150; i++ {
				writeLines(lcA, rec("Container", "ADD", i))
			}
			pA.tick(context.Background())

			lcB := newCapture()
			tc := newTriggerCounter()
			pB, _ := newTestPusher(t, spam, lcB, tc.fire)
			writeLines(lcB, snapRec("SNAPSHOT_BEGIN", "init", 1))
			for i := uint64(2); i <= 19; i++ {
				writeLines(lcB, rec("Container", "INITIAL", i))
			}
			writeLines(lcB, snapRec("SNAPSHOT_END", "", 20))
			pB.tick(context.Background())

			spam.mu.Lock()
			lastSeen := spam.lastSeen
			spam.mu.Unlock()
			if newRules {
				if lastSeen != 20 {
					t.Errorf("new SPAM last_seen = %d, want B's max 20", lastSeen)
				}
				tc.assertNotFired(t)
			} else {
				if lastSeen != 150 {
					t.Errorf("old SPAM last_seen = %d, want A's 150", lastSeen)
				}
				tc.waitFired(t)
			}
		})
	}
}

// captureLog points Log at lc with a test cluster_id stamped on every
// record, as main does, and restores it afterwards.
func captureLog(t *testing.T, lc *LineCapture) {
	t.Helper()
	prev := Log
	Log = slog.New(WithClusterAttrs(slog.NewJSONHandler(lc, nil)))
	SetClusterAttrs([]slog.Attr{slog.String("cluster_id", "test-cluster")})
	t.Cleanup(func() {
		Log = prev
		SetClusterAttrs([]slog.Attr{})
	})
}

func snapshotBeginTypes(recs []json.RawMessage) []string {
	var out []string
	for _, r := range recs {
		var e struct {
			Msg          string `json:"msg"`
			SnapshotType string `json:"snapshot_type"`
		}
		if json.Unmarshal(r, &e) == nil && e.Msg == "SNAPSHOT_BEGIN" {
			out = append(out, e.SnapshotType)
		}
	}
	return out
}

func TestInitSnapshotOncePerProcess(t *testing.T) {
	initSnapshotDone.Store(false)
	t.Cleanup(func() { initSnapshotDone.Store(false) })
	lc := newCapture()
	captureLog(t, lc)

	EmitFullSnapshot(SnapshotResources{}, "init")
	EmitFullSnapshot(SnapshotResources{}, "init") // a second init is demoted
	ReconcileTrigger(SnapshotResources{})()

	got := snapshotBeginTypes(lc.Flush())
	if want := []string{"init", "reconcile", "reconcile"}; !reflect.DeepEqual(got, want) {
		t.Errorf("SNAPSHOT_BEGIN types = %v, want %v", got, want)
	}
}

// The overflow-recovery path must send a "reconcile", never an "init":
// an init would reset SPAM's watermark backwards.
func TestOverflowReconcileIsNotInit(t *testing.T) {
	initSnapshotDone.Store(true) // startup snapshot already sent
	t.Cleanup(func() { initSnapshotDone.Store(false) })
	spam := newFakeSPAM(t, true)
	lc := &LineCapture{Stdout: &discardWriter{}, MaxRecords: 5}
	captureLog(t, lc)
	tc := newTriggerCounter()
	reconcile := ReconcileTrigger(SnapshotResources{})
	p, clock := newTestPusher(t, spam, lc, func() { reconcile(); tc.fire() })

	for i := uint64(1); i <= 8; i++ {
		writeLines(lc, rec("Container", "INITIAL", i))
	}
	p.tick(context.Background())
	tc.waitFired(t)
	clock.advance(PushInterval)
	p.tick(context.Background()) // delivers the reconcile envelope

	spam.mu.Lock()
	got := snapshotBeginTypes(spam.accepted)
	spam.mu.Unlock()
	if !reflect.DeepEqual(got, []string{"reconcile"}) {
		t.Errorf("SNAPSHOT_BEGIN types delivered = %v, want [reconcile]", got)
	}
}

func TestFakeSPAMRejectsUnknownKinds(t *testing.T) {
	spam := newFakeSPAM(t, false)
	lc := newCapture()
	p, _ := newTestPusher(t, spam, lc, nil)
	writeLines(lc, rec("Container", "ADD", 1), rec("Bogus", "ADD", 2), rec("Container", "ADD", 3))
	p.tick(context.Background())
	spam.mu.Lock()
	rejected := spam.rejected
	spam.mu.Unlock()
	if rejected != 1 {
		t.Errorf("rejected = %d, want 1", rejected)
	}
	// Per-record rejection is a 200: nothing is retried or dropped.
	if p.level != 0 || deliveryStats.poisonedTotal.Load() != 0 {
		t.Error("an unknown kind must not fail the batch")
	}
}

// --- Fix 7: delivery health on the heartbeat --------------------------------

func TestHeartbeatCarriesDeliveryHealth(t *testing.T) {
	resetDeliveryStats()
	defer resetDeliveryStats()
	lc := &LineCapture{Stdout: &discardWriter{}, MaxRecords: 2}
	writeLines(lc, rec("Container", "ADD", 1), rec("Container", "ADD", 2), rec("Container", "ADD", 3))
	deliveryStats.capture.Store(lc)
	deliveryStats.consecutiveFailures.Store(3)
	deliveryStats.poisonedTotal.Store(2)
	deliveryStats.lastSuccessUnix.Store(1_700_000_000)

	body, err := buildHeartbeatBody("test-cluster", "v", "c")
	if err != nil {
		t.Fatal(err)
	}
	var got map[string]any
	if err := json.Unmarshal(body, &got); err != nil {
		t.Fatal(err)
	}
	want := map[string]float64{
		"push_buffer_records":       2,
		"push_dropped_total":        1,
		"push_rejected_total":       2,
		"push_consecutive_failures": 3,
		"last_push_success_unix":    1_700_000_000,
	}
	for k, v := range want {
		if got[k] != v {
			t.Errorf("%s = %v, want %v", k, got[k], v)
		}
	}
	if got["push_buffer_bytes"].(float64) <= 0 {
		t.Error("push_buffer_bytes should be set")
	}
	if got["cluster_id"] != "test-cluster" {
		t.Error("existing fields must be unchanged")
	}
}

type discardWriter struct{}

func (d *discardWriter) Write(p []byte) (int, error) { return len(p), nil }

// overlapDetector fails if two Writes are ever in flight at once.
type overlapDetector struct {
	inFlight atomic.Int32
	overlaps atomic.Int32
	lines    atomic.Int32
}

func (o *overlapDetector) Write(p []byte) (int, error) {
	if o.inFlight.Add(1) > 1 {
		o.overlaps.Add(1)
	}
	time.Sleep(10 * time.Microsecond) // widen the window
	o.lines.Add(1)
	o.inFlight.Add(-1)
	return len(p), nil
}

func TestStdoutWritesSerialised(t *testing.T) {
	out := &overlapDetector{}
	lc := &LineCapture{Stdout: out}
	direct := lc.Direct()
	big := []byte(`{"pad":"` + strings.Repeat("x", 8192) + `"}` + "\n") // > PIPE_BUF

	const writers, each = 8, 50
	var wg sync.WaitGroup
	for w := range writers {
		wg.Add(1)
		go func() {
			defer wg.Done()
			for range each {
				if w%2 == 0 {
					_, _ = lc.Write(big) // Log path: buffered + stdout
				} else {
					_, _ = direct.Write(big) // LogLocal path: stdout only
				}
			}
		}()
	}
	wg.Wait()
	if n := out.overlaps.Load(); n != 0 {
		t.Errorf("%d overlapping stdout writes", n)
	}
	if got := out.lines.Load(); got != writers*each {
		t.Errorf("stdout lines = %d, want %d", got, writers*each)
	}
	if n, _, _ := lc.Stats(); n != writers/2*each {
		t.Errorf("buffered %d records, want only the Write path's %d", n, writers/2*each)
	}
}

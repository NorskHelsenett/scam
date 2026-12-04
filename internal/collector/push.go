package collector

import (
	"bytes"
	"context"
	"encoding/json"
	"fmt"
	"net/http"
	"os"
	"slices"
	"strings"
	"sync/atomic"
	"time"
)

const (
	PushInterval             = 30 * time.Second
	defaultHeartbeatInterval = 5 * time.Minute
	maxHeartbeatBackoff      = 15 * time.Minute
	heartbeatTimeout         = 3 * time.Second
	heartbeatReminderAfter   = 1 * time.Hour
	maxBackoff               = 5 * time.Minute
	pushBatchLimit           = 2_000
	// pushBatchMaxBytes keeps one push body well under SPAM's 10 MiB
	// request cap. Records now carry verbatim policy CRD specs (Antrea,
	// Cilium), which can be large, so the record count alone no longer
	// bounds the body size.
	pushBatchMaxBytes = 4 << 20
	// ShutdownFlushTimeout bounds the final best-effort flush on
	// shutdown. Without it, an unreachable SPAM holds the process for
	// the full 30s client timeout per batch (up to 5 batches), eating
	// the pod's termination grace.
	ShutdownFlushTimeout = 10 * time.Second
	// snapshotCooldown caps how often an ACK-mismatch triggers a
	// reconcile snapshot. Without it, a persistent SPAM-side gap
	// (e.g. broken persistence) would fire a snapshot every push tick.
	snapshotCooldown = 5 * time.Minute
)

// pushAck is the SPAM response body. last_seen_event_id is the highest
// event_id SPAM has persisted for this cluster; the push loop compares
// it against the local "highest pushed" and triggers a reconcile
// snapshot on mismatch. SPAM that hasn't implemented the contract
// returns nothing — last_seen_event_id is then 0 and we skip the
// comparison entirely until SPAM speaks the protocol.
type pushAck struct {
	LastSeenEventID uint64 `json:"last_seen_event_id"`
}

// pushResult classifies one POST.
type pushResult int

const (
	pushOK pushResult = iota
	// pushRetry: transport error or a status worth retrying (5xx, 429,
	// anything unexpected). The batch is rebuffered and the loop backs off.
	pushRetry
	// pushRejected: 400 or 413. SPAM refuses this body and will refuse
	// it again, so retrying would block the queue forever. The batch is
	// bisected to isolate the bad record, which is then dropped.
	pushRejected
)

// deliveryStats is read by the heartbeat (see health.go). Written only
// by the push loop; atomics because the heartbeat runs elsewhere.
var deliveryStats struct {
	capture             atomic.Pointer[LineCapture]
	consecutiveFailures atomic.Int64
	lastSuccessUnix     atomic.Int64
	poisonedTotal       atomic.Uint64
}

// pusher is the push loop's state. One tick is one call to tick, so the
// loop can be driven step by step with a fake clock in tests.
type pusher struct {
	endpoint string
	client   *http.Client
	cap      *LineCapture
	// trigger fires a reconcile snapshot. It is called on its own
	// goroutine: a snapshot paces itself on this loop draining the
	// buffer, so running it inline would stall both. May be nil.
	trigger  func()
	now      func() time.Time
	cooldown time.Duration

	level             time.Duration // current backoff; 0 = healthy
	retryAt           time.Time     // no push before this
	lastPushedEventID uint64
	lastSnapshotAt    time.Time
	needReconcile     bool // records were dropped; reconcile once drained
}

func newPusher(endpoint string, cap *LineCapture, trigger func()) *pusher {
	return &pusher{
		endpoint: endpoint,
		client:   &http.Client{Timeout: 30 * time.Second},
		cap:      cap,
		trigger:  trigger,
		now:      time.Now,
		cooldown: snapshotCooldown,
	}
}

// PushLoop periodically flushes captured records to the SPAM callcenter
// endpoint, advances the local "last pushed" event_id after each
// success, and fires triggerSnapshot when SPAM's reported last_seen
// drifts from our last_pushed (with snapshotCooldown to avoid loops).
// triggerSnapshot may be nil; when it is, the ACK path is disabled.
//
// Besides the PushInterval ticker, a full batch in the buffer wakes the
// loop at once (LineCapture.Kick), so a snapshot burst drains while it
// is being written.
//
// On ctx cancellation it makes one last flush, bounded by
// ShutdownFlushTimeout, and returns; callers wait for it to return
// before exiting the process.
func PushLoop(ctx context.Context, endpoint string, cap *LineCapture, triggerSnapshot func()) {
	p := newPusher(endpoint, cap, triggerSnapshot)
	deliveryStats.capture.Store(cap)
	ticker := time.NewTicker(PushInterval)
	defer ticker.Stop()
	kick := cap.Kick()

	for {
		select {
		case <-ctx.Done():
			p.finalFlush()
			return
		case <-ticker.C:
		case <-kick:
		}
		p.tick(ctx)
	}
}

func (p *pusher) finalFlush() {
	flushCtx, cancel := context.WithTimeout(context.Background(), ShutdownFlushTimeout)
	defer cancel()
	records := p.cap.Flush()
	if len(records) == 0 {
		return
	}
	if _, unsent, ok := p.pushAll(flushCtx, records); !ok {
		LogLocal.Warn("push: shutdown flush incomplete", "unsent", len(unsent))
	}
}

// tick is one push attempt: honour the backoff, account for drops,
// push everything buffered, then run the ACK and drop-recovery checks.
func (p *pusher) tick(ctx context.Context) {
	now := p.now()
	if now.Before(p.retryAt) {
		return
	}
	if n := p.cap.TakeDropped(); n > 0 {
		// LogLocal: buffering this warning would queue the push loop's
		// own reports for redelivery to SPAM.
		LogLocal.Warn("push buffer overflow: oldest records dropped; reconcile snapshot scheduled",
			"dropped", n)
		p.needReconcile = true
	}
	records := p.cap.Flush()
	if len(records) == 0 {
		p.maybeReconcileAfterDrop(now)
		return
	}
	lastSeen, unsent, ok := p.pushAll(ctx, records)
	if !ok {
		p.cap.Rebuffer(unsent)
		p.level = NextBackoff(p.level)
		p.retryAt = now.Add(p.level)
		p.cap.SetStalled(true)
		deliveryStats.consecutiveFailures.Add(1)
		LogLocal.Warn("push failed, backing off", "retry_in", p.level, "unsent", len(unsent), "endpoint", p.endpoint)
		return
	}
	if p.level > 0 {
		LogLocal.Info("push restored", "endpoint", p.endpoint)
	}
	p.level = 0
	p.retryAt = time.Time{}
	p.cap.SetStalled(false)
	deliveryStats.consecutiveFailures.Store(0)
	deliveryStats.lastSuccessUnix.Store(now.Unix())

	if batchHigh := scanMaxEventID(records); batchHigh > p.lastPushedEventID {
		p.lastPushedEventID = batchHigh
	}
	if p.trigger != nil && lastSeen != 0 &&
		lastSeen != p.lastPushedEventID &&
		now.Sub(p.lastSnapshotAt) >= p.cooldown {
		Log.Info("snapshot: ACK mismatch, firing reconcile",
			"last_pushed", p.lastPushedEventID,
			"spam_last_seen", lastSeen)
		p.fire(now)
		return
	}
	p.maybeReconcileAfterDrop(now)
}

// maybeReconcileAfterDrop fires the reconcile owed for dropped records
// once the buffer is empty: firing earlier would only queue the
// snapshot behind a backlog that may overflow again.
func (p *pusher) maybeReconcileAfterDrop(now time.Time) {
	if !p.needReconcile || p.trigger == nil {
		return
	}
	if n, _, _ := p.cap.Stats(); n > 0 {
		return
	}
	if now.Sub(p.lastSnapshotAt) < p.cooldown {
		return
	}
	Log.Info("snapshot: records were dropped, firing reconcile")
	p.fire(now)
}

func (p *pusher) fire(now time.Time) {
	p.lastSnapshotAt = now
	p.needReconcile = false
	go p.trigger()
}

// scanMaxEventID returns the highest event_id field across records.
// Records without event_id (e.g. operational logs) contribute 0 and
// don't perturb the comparison; SPAM ignores them on its side too.
func scanMaxEventID(records []json.RawMessage) uint64 {
	type extract struct {
		EventID uint64 `json:"event_id"`
	}
	var maxID uint64
	for _, r := range records {
		var e extract
		if err := json.Unmarshal(r, &e); err != nil {
			continue
		}
		if e.EventID > maxID {
			maxID = e.EventID
		}
	}
	return maxID
}

// pushAll sends records in batches (see batchEnd). On a retryable
// failure it returns the undelivered tail (the failed batch and
// everything after) so the caller can rebuffer exactly that: batches
// already ACKed by SPAM must not be resent.
func (p *pusher) pushAll(ctx context.Context, records []json.RawMessage) (uint64, []json.RawMessage, bool) {
	var lastSeen uint64
	for len(records) > 0 {
		n := batchEnd(records)
		seen, unsent, ok := p.sendBatch(ctx, records[:n])
		lastSeen = max(lastSeen, seen)
		if !ok {
			return lastSeen, slices.Concat(unsent, records[n:]), false
		}
		records = records[n:]
	}
	return lastSeen, nil, true
}

// sendBatch posts one batch. A rejected (400/413) batch is split in
// half and each half retried, down to the single record SPAM refuses,
// which is dropped with an error log. Every good record in a rejected
// batch is still delivered, in order.
func (p *pusher) sendBatch(ctx context.Context, batch []json.RawMessage) (uint64, []json.RawMessage, bool) {
	seen, res := p.post(ctx, batch)
	switch res {
	case pushOK:
		return seen, nil, true
	case pushRetry:
		return 0, batch, false
	}
	if len(batch) == 1 {
		deliveryStats.poisonedTotal.Add(1)
		LogLocal.Error("push: SPAM rejected a record; dropping it",
			"bytes", len(batch[0]), "record", recordSummary(batch[0]))
		return 0, nil, true
	}
	mid := len(batch) / 2
	s1, u1, ok := p.sendBatch(ctx, batch[:mid])
	if !ok {
		return s1, slices.Concat(u1, batch[mid:]), false
	}
	s2, u2, ok := p.sendBatch(ctx, batch[mid:])
	return max(s1, s2), u2, ok
}

// recordSummary identifies a dropped record for the log without
// copying its (possibly huge) body.
func recordSummary(r json.RawMessage) string {
	var id struct {
		Msg       string `json:"msg"`
		Kind      string `json:"kind"`
		Namespace string `json:"namespace"`
		Name      string `json:"name"`
		UID       string `json:"uid"`
		EventID   uint64 `json:"event_id"`
	}
	if err := json.Unmarshal(r, &id); err != nil {
		return "unparseable"
	}
	return fmt.Sprintf("%s %s %s/%s uid=%s event_id=%d", id.Msg, id.Kind, id.Namespace, id.Name, id.UID, id.EventID)
}

// batchEnd returns how many leading records fit in one push: at most
// pushBatchLimit records and pushBatchMaxBytes of JSON. Always at least
// one, so a single oversized record still goes out on its own.
func batchEnd(records []json.RawMessage) int {
	size := 2 // the enclosing []
	for i, r := range records {
		if i == pushBatchLimit {
			return i
		}
		size += len(r) + 1 // record + comma
		if i > 0 && size > pushBatchMaxBytes {
			return i
		}
	}
	return len(records)
}

func (p *pusher) post(ctx context.Context, records []json.RawMessage) (uint64, pushResult) {
	if len(records) == 0 {
		return 0, pushOK
	}
	body, err := json.Marshal(records)
	if err != nil {
		// A RawMessage that isn't valid JSON: SPAM can't take it either.
		LogLocal.Error("push: marshal", "err", err)
		return 0, pushRejected
	}
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, p.endpoint, bytes.NewReader(body))
	if err != nil {
		LogLocal.Error("push: build request", "err", err)
		return 0, pushRetry
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := p.client.Do(req)
	if err != nil {
		LogLocal.Error("push: post", "err", err)
		return 0, pushRetry
	}
	defer resp.Body.Close()
	switch resp.StatusCode {
	case http.StatusOK:
	case http.StatusBadRequest, http.StatusRequestEntityTooLarge:
		LogLocal.Warn("push: SPAM rejected batch", "status", resp.StatusCode, "records", len(records))
		return 0, pushRejected
	default:
		LogLocal.Error("push: unexpected status", "status", resp.StatusCode)
		return 0, pushRetry
	}
	var ack pushAck
	_ = json.NewDecoder(resp.Body).Decode(&ack)
	return ack.LastSeenEventID, pushOK
}

// resolveHeartbeatInterval reads HEARTBEAT_INTERVAL (Go duration) and
// falls back to the default. Invalid values are logged and the default
// used so a typo doesn't silently disable heartbeats.
func resolveHeartbeatInterval() time.Duration {
	raw := strings.TrimSpace(os.Getenv("HEARTBEAT_INTERVAL"))
	if raw == "" {
		return defaultHeartbeatInterval
	}
	d, err := time.ParseDuration(raw)
	if err != nil || d <= 0 {
		Log.Warn("heartbeat: invalid HEARTBEAT_INTERVAL, using default",
			"value", raw, "default", defaultHeartbeatInterval)
		return defaultHeartbeatInterval
	}
	return d
}

// HeartbeatLoop posts a liveness ping to SPAM periodically so the
// server's live-state filter keeps the cluster visible even when
// there's no resource churn to push.
//
// Design for large fleets:
//
//  1. Fire-and-forget with a short (heartbeatTimeout) request timeout —
//     a slow SPAM won't wedge the goroutine.
//  2. Exponential backoff on sustained failures (e.g. firewall closed)
//     caps at maxHeartbeatBackoff so we don't hammer the endpoint while
//     it's unreachable.
//  3. Logging is deliberately sparse: the first failure logs ERROR
//     (catches misconfiguration on first deploy), subsequent failures
//     in the same outage are silent, and every heartbeatReminderAfter
//     of continuous failure a fresh ERROR fires so alerting picks it
//     up. Recovery logs INFO exactly once.
//  4. Single Timer (not a Ticker) so variable intervals are clean;
//     body + http.Client reused across the loop.
//
// Failures never affect anything outside this goroutine — the cluster
// the agent is running in is unaffected by an unreachable SPAM.
func HeartbeatLoop(ctx context.Context, endpoint, clusterID, version, commit string) {
	if clusterID == "" {
		Log.Warn("heartbeat: cluster_id empty, skipping loop")
		return
	}
	client := &http.Client{Timeout: heartbeatTimeout}
	interval := resolveHeartbeatInterval()

	var (
		consecutiveFailures int
		lastErrorLog        time.Time
		firstTick           = true
	)

	// First heartbeat fires immediately so liveness is established at
	// startup rather than after a full interval.
	timer := time.NewTimer(0)
	defer timer.Stop()

	for {
		select {
		case <-ctx.Done():
			return
		case <-timer.C:
		}

		// Rebuild each tick so the metrics snapshot is current.
		body, err := buildHeartbeatBody(clusterID, version, commit)
		if err != nil {
			Log.Error("heartbeat: marshal body", "err", err)
			timer.Reset(interval)
			continue
		}

		if err := sendHeartbeat(ctx, client, endpoint, body); err != nil {
			consecutiveFailures++
			// First failure always logs (catches firewall/DNS issues on
			// first deploy); subsequent failures log only every hour so
			// a long outage stays visible without flooding.
			if consecutiveFailures == 1 || time.Since(lastErrorLog) >= heartbeatReminderAfter {
				Log.Error("heartbeat: unable to contact callcenter",
					"endpoint", endpoint,
					"err", err,
					"consecutive_failures", consecutiveFailures)
				lastErrorLog = time.Now()
			}
			timer.Reset(nextHeartbeatBackoff(interval, consecutiveFailures))
			firstTick = false
			continue
		}

		if consecutiveFailures > 0 {
			Log.Info("heartbeat: restored",
				"endpoint", endpoint,
				"after_failures", consecutiveFailures)
			consecutiveFailures = 0
			lastErrorLog = time.Time{}
		} else if firstTick {
			// One INFO on first successful ping so operators can see
			// liveness got through on startup.
			Log.Info("heartbeat: ok", "endpoint", endpoint, "interval", interval)
			firstTick = false
		}
		timer.Reset(interval)
	}
}

// sendHeartbeat returns an error for transport failures or non-2xx
// responses. The request is cancelable via ctx so shutdown isn't
// blocked by the request timeout.
func sendHeartbeat(ctx context.Context, client *http.Client, endpoint string, body []byte) error {
	req, err := http.NewRequestWithContext(ctx, http.MethodPost, endpoint, bytes.NewReader(body))
	if err != nil {
		return err
	}
	req.Header.Set("Content-Type", "application/json")
	resp, err := client.Do(req)
	if err != nil {
		return err
	}
	defer resp.Body.Close()
	if resp.StatusCode < 200 || resp.StatusCode >= 300 {
		return fmt.Errorf("unexpected status %d", resp.StatusCode)
	}
	return nil
}

// nextHeartbeatBackoff doubles the interval for each consecutive
// failure, capped at maxHeartbeatBackoff.
func nextHeartbeatBackoff(base time.Duration, consecutiveFailures int) time.Duration {
	d := base
	for i := 1; i < consecutiveFailures; i++ {
		d *= 2
		if d >= maxHeartbeatBackoff {
			return maxHeartbeatBackoff
		}
	}
	return d
}

func NextBackoff(current time.Duration) time.Duration {
	if current == 0 {
		return PushInterval
	}
	next := current * 2
	if next > maxBackoff {
		return maxBackoff
	}
	return next
}

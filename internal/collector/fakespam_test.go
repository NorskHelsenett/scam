package collector

import (
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"sync"
	"testing"
)

// fakeSPAM mirrors the SPAM callcenter ingest rules that matter to the
// push loop (api/internal/scam/handler.go):
//
//   - the body is read through a 10 MiB MaxBytesReader; over that, or a
//     body that isn't a JSON array, is a 400;
//   - each record is validated on its own: unknown kind, unknown msg or
//     missing cluster_id is counted as rejected and skipped, the batch
//     still succeeds;
//   - last_seen_event_id advances with GREATEST over accepted records.
//
// newRules switches on the server-side ACK fixes SPAM is making, so the
// same suite checks SCAM against both servers:
//
//   - old (SPAM before #183/#184): Snapshot records are stored but don't
//     advance last_seen, last_seen survives an agent restart, and the
//     0.4.0 kinds are unknown (rejected).
//   - new (SPAM #184): Snapshot records count towards the batch max; a
//     batch holding an init SNAPSHOT_BEGIN SETS last_seen to that batch's
//     max (skipped when the max is 0) instead of GREATEST, because a
//     restarted agent's event ids start again at 1; every other batch
//     uses GREATEST.
type fakeSPAM struct {
	newRules bool

	mu       sync.Mutex
	lastSeen uint64
	posts    int
	rejected int
	accepted []json.RawMessage
	// status, when set, can answer a batch with a non-200 before any
	// record is applied (0 = handle normally).
	status func(batch []json.RawMessage) int

	srv *httptest.Server
}

// spamOldKinds mirrors validKinds in SPAM's models.go before #183;
// spamNewKinds adds the 0.4.0 kinds.
var spamOldKinds = map[string]bool{
	"Container": true, "Service": true, "Ingress": true, "IngressClass": true,
	"Gateway": true, "GatewayClass": true, "HTTPRoute": true, "GRPCRoute": true,
	"TLSRoute": true, "TCPRoute": true, "IngressRoute": true, "IngressRouteTCP": true,
	"IngressRouteUDP": true, "EndpointSlice": true, "Snapshot": true,
}

var spamNewKinds = func() map[string]bool {
	m := map[string]bool{
		"Namespace": true, "NetworkPolicy": true, "AntreaNetworkPolicy": true,
		"AntreaClusterNetworkPolicy": true, "CiliumNetworkPolicy": true,
		"CiliumClusterwideNetworkPolicy": true, "HostRule": true, "HTTPRule": true,
		"L4Rule": true, "SecurityPolicy": true, "ClientTrafficPolicy": true,
		"BackendTLSPolicy": true,
	}
	for k := range spamOldKinds {
		m[k] = true
	}
	return m
}()

var spamValidEvents = map[string]bool{
	"INITIAL": true, "ADD": true, "UPDATE": true, "DELETE": true, "EXPOSURE": true,
	"SNAPSHOT": true, "SNAPSHOT_BEGIN": true, "SNAPSHOT_END": true,
}

const spamMaxBody = 10 << 20

func newFakeSPAM(t *testing.T, newRules bool) *fakeSPAM {
	t.Helper()
	f := &fakeSPAM{newRules: newRules}
	f.srv = httptest.NewServer(http.HandlerFunc(f.handle))
	t.Cleanup(f.srv.Close)
	return f
}

func (f *fakeSPAM) setStatus(fn func(batch []json.RawMessage) int) {
	f.mu.Lock()
	f.status = fn
	f.mu.Unlock()
}

func (f *fakeSPAM) url() string { return f.srv.URL + "/api/scam/callcenter" }

func (f *fakeSPAM) handle(w http.ResponseWriter, r *http.Request) {
	data, err := io.ReadAll(http.MaxBytesReader(w, r.Body, spamMaxBody))
	f.mu.Lock()
	defer f.mu.Unlock()
	f.posts++
	if err != nil {
		http.Error(w, "body too large", http.StatusBadRequest)
		return
	}
	var batch []json.RawMessage
	if err := json.Unmarshal(data, &batch); err != nil {
		http.Error(w, "bad json", http.StatusBadRequest)
		return
	}
	if f.status != nil {
		if code := f.status(batch); code != 0 {
			w.WriteHeader(code)
			return
		}
	}
	kinds := spamOldKinds
	if f.newRules {
		kinds = spamNewKinds
	}
	var batchMax uint64
	initBegin := false
	for _, raw := range batch {
		var in struct {
			Kind         string `json:"kind"`
			Msg          string `json:"msg"`
			ClusterID    string `json:"cluster_id"`
			EventID      uint64 `json:"event_id"`
			SnapshotType string `json:"snapshot_type"`
		}
		if json.Unmarshal(raw, &in) != nil || !kinds[in.Kind] ||
			!spamValidEvents[in.Msg] || in.ClusterID == "" {
			f.rejected++
			continue
		}
		f.accepted = append(f.accepted, raw)
		if in.Kind == "Snapshot" {
			if !f.newRules {
				continue
			}
			if in.Msg == "SNAPSHOT_BEGIN" && in.SnapshotType == "init" {
				initBegin = true
			}
		}
		batchMax = max(batchMax, in.EventID)
	}
	if initBegin && batchMax > 0 {
		f.lastSeen = batchMax
	} else {
		f.lastSeen = max(f.lastSeen, batchMax)
	}
	w.Header().Set("Content-Type", "application/json")
	_ = json.NewEncoder(w).Encode(pushAck{LastSeenEventID: f.lastSeen})
}

// acceptedIDs returns the event_ids of accepted records in arrival order.
func (f *fakeSPAM) acceptedIDs() []uint64 {
	f.mu.Lock()
	defer f.mu.Unlock()
	out := make([]uint64, 0, len(f.accepted))
	for _, r := range f.accepted {
		var e struct {
			EventID uint64 `json:"event_id"`
		}
		_ = json.Unmarshal(r, &e)
		out = append(out, e.EventID)
	}
	return out
}

func (f *fakeSPAM) postCount() int {
	f.mu.Lock()
	defer f.mu.Unlock()
	return f.posts
}

// rec builds a record line as SCAM would emit it. Placeholder identity
// only: no real cluster ids.
func rec(kind, msg string, eventID uint64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"msg":%q,"kind":%q,"event_id":%d,"cluster_id":"test-cluster","uid":"uid-%d"}`,
		msg, kind, eventID, eventID))
}

func snapRec(msg, snapshotType string, eventID uint64) json.RawMessage {
	return json.RawMessage(fmt.Sprintf(
		`{"msg":%q,"kind":"Snapshot","event_id":%d,"cluster_id":"test-cluster","snapshot_id":"s1","snapshot_type":%q,"target_kind":"Container","resource_keys":[]}`,
		msg, eventID, snapshotType))
}

// writeLines feeds records through LineCapture.Write the way the slog
// handler does (one line, newline-terminated).
func writeLines(lc *LineCapture, recs ...json.RawMessage) {
	for _, r := range recs {
		_, _ = lc.Write(append(append([]byte(nil), r...), '\n'))
	}
}

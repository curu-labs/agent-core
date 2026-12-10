package cluster

import (
	"context"
	"encoding/json"
	"sync"
	"sync/atomic"
	"time"

	"github.com/curu-labs/agent-core/protocol"
)

// ── Distributed Runner Directory (Cross-Pod Routing + Ownership Binding) ─────

type RunnerRoute struct {
	RunnerID    string              `json:"runner_id"`
	OrgID       string              `json:"org_id"`
	OwnerUserID string              `json:"owner_user_id"`
	Mode        protocol.RunnerMode `json:"mode"`
	PodID       string              `json:"pod_id"`
	LeaseID     string              `json:"lease_id"`
	PodPeerURL  string              `json:"pod_peer_url"`
	ExpiresAtMs int64               `json:"expires_at_ms"`
	// Negotiated at registration so any pod can filter tools for a remote runner.
	Capabilities    []string `json:"capabilities,omitempty"`
	ProtocolVersion string   `json:"protocol_version,omitempty"`
	Sandboxed       bool     `json:"sandboxed,omitempty"`
}

type RunnerDirectory interface {
	PutRoute(ctx context.Context, route RunnerRoute, ttl time.Duration) error
	GetRoute(ctx context.Context, runnerID string) (RunnerRoute, bool, error)
	RefreshRoute(ctx context.Context, route RunnerRoute, ttl time.Duration) error
	DeleteRoute(ctx context.Context, runnerID string, podID string, leaseID string) error
}

// MemoryRunnerDirectory can be shared across in-process test pods or used in single-node deployments.
type MemoryRunnerDirectory struct {
	mu     sync.RWMutex
	routes map[string]RunnerRoute
}

func NewMemoryRunnerDirectory() *MemoryRunnerDirectory {
	return &MemoryRunnerDirectory{routes: make(map[string]RunnerRoute)}
}

func (d *MemoryRunnerDirectory) PutRoute(_ context.Context, route RunnerRoute, ttl time.Duration) error {
	route.ExpiresAtMs = time.Now().Add(ttl).UnixMilli()
	d.mu.Lock()
	d.routes[route.RunnerID] = route
	d.mu.Unlock()
	return nil
}

// A stale heartbeat cannot reclaim a newer connection's route.
func (d *MemoryRunnerDirectory) RefreshRoute(_ context.Context, route RunnerRoute, ttl time.Duration) error {
	d.mu.Lock()
	defer d.mu.Unlock()
	if current, ok := d.routes[route.RunnerID]; ok && (current.PodID != route.PodID || current.LeaseID != route.LeaseID) {
		return nil
	}
	route.ExpiresAtMs = time.Now().Add(ttl).UnixMilli()
	d.routes[route.RunnerID] = route
	return nil
}

func (d *MemoryRunnerDirectory) GetRoute(_ context.Context, runnerID string) (RunnerRoute, bool, error) {
	d.mu.RLock()
	r, ok := d.routes[runnerID]
	d.mu.RUnlock()
	if !ok || time.Now().UnixMilli() > r.ExpiresAtMs {
		return RunnerRoute{}, false, nil
	}
	return r, true, nil
}

func (d *MemoryRunnerDirectory) DeleteRoute(_ context.Context, runnerID, podID, leaseID string) error {
	d.mu.Lock()
	if r, ok := d.routes[runnerID]; ok && (r.PodID == podID && r.LeaseID == leaseID) {
		delete(d.routes, runnerID)
	}
	d.mu.Unlock()
	return nil
}

// ── Hot Event Stream Bus (Separates High-Frequency Token Deltas from DB) ─────

type EventBus interface {
	Publish(ctx context.Context, sessionID, turnID, kind string, payload any) (protocol.SessionEventParams, error)
	ReplaySince(ctx context.Context, sessionID string, afterSeq uint64) ([]protocol.SessionEventParams, error)
	LatestSequence(context.Context, string) (uint64, error)
	Subscribe(sessionID string) (<-chan protocol.SessionEventParams, func())
}

// SequenceAdvancer is optionally implemented by in-memory EventBus instances so
// durable SQL stores can seed the counter past historical sequence numbers on restart.
type SequenceAdvancer interface {
	EnsureMinSequence(sessionID string, minSeq uint64)
}

type sessionStream struct {
	mu     sync.RWMutex
	seq    uint64
	ring   []protocol.SessionEventParams
	maxCap int
	subs   map[uint64]chan protocol.SessionEventParams
}

// MemoryEventBus keeps bounded per-session ring buffers and fan-out channels in memory
// (0 disk I/O for `text_delta` / `tool_stream` hot-path frames).
type MemoryEventBus struct {
	mu       sync.Mutex
	sessions map[string]*sessionStream
	nextSub  atomic.Uint64
	ringCap  int
}

func NewMemoryEventBus(ringCapPerSession int) *MemoryEventBus {
	if ringCapPerSession <= 0 {
		ringCapPerSession = 2048
	}
	return &MemoryEventBus{
		sessions: make(map[string]*sessionStream),
		ringCap:  ringCapPerSession,
	}
}

func (b *MemoryEventBus) getStream(sessionID string) *sessionStream {
	b.mu.Lock()
	defer b.mu.Unlock()
	st, ok := b.sessions[sessionID]
	if !ok {
		st = &sessionStream{
			maxCap: b.ringCap,
			subs:   make(map[uint64]chan protocol.SessionEventParams),
		}
		b.sessions[sessionID] = st
	}
	return st
}

func (b *MemoryEventBus) Publish(_ context.Context, sessionID, turnID, kind string, payload any) (protocol.SessionEventParams, error) {
	raw, err := json.Marshal(payload)
	if err != nil {
		return protocol.SessionEventParams{}, err
	}
	st := b.getStream(sessionID)
	st.mu.Lock()
	st.seq++
	evt := protocol.SessionEventParams{
		SessionID:   sessionID,
		TurnID:      turnID,
		Seq:         st.seq,
		TimestampMs: uint64(time.Now().UnixMilli()),
		Kind:        kind,
		Payload:     raw,
	}
	st.ring = append(st.ring, evt)
	if len(st.ring) > st.maxCap {
		st.ring = st.ring[len(st.ring)-st.maxCap:]
	}
	for _, ch := range st.subs {
		select {
		case ch <- evt:
		default:
		}
	}
	st.mu.Unlock()
	return evt, nil
}

func (b *MemoryEventBus) ReplaySince(_ context.Context, sessionID string, afterSeq uint64) ([]protocol.SessionEventParams, error) {
	st := b.getStream(sessionID)
	st.mu.RLock()
	defer st.mu.RUnlock()
	var out []protocol.SessionEventParams
	for _, evt := range st.ring {
		if evt.Seq > afterSeq {
			out = append(out, evt)
		}
	}
	return out, nil
}

func (b *MemoryEventBus) LatestSequence(_ context.Context, sessionID string) (uint64, error) {
	st := b.getStream(sessionID)
	st.mu.RLock()
	defer st.mu.RUnlock()
	return st.seq, nil
}

// EnsureMinSequence advances an in-memory session stream counter to at least `minSeq`
// so process restarts backed by SQLite/PostgreSQL never reuse historical event sequence numbers.
func (b *MemoryEventBus) EnsureMinSequence(sessionID string, minSeq uint64) {
	if minSeq == 0 {
		return
	}
	st := b.getStream(sessionID)
	st.mu.Lock()
	if st.seq < minSeq {
		st.seq = minSeq
	}
	st.mu.Unlock()
}

func (b *MemoryEventBus) Subscribe(sessionID string) (<-chan protocol.SessionEventParams, func()) {
	st := b.getStream(sessionID)
	id := b.nextSub.Add(1)
	ch := make(chan protocol.SessionEventParams, 512)

	st.mu.Lock()
	st.subs[id] = ch
	st.mu.Unlock()

	return ch, func() {
		st.mu.Lock()
		delete(st.subs, id)
		st.mu.Unlock()
	}
}

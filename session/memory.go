package session

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"
	"sort"
	"strings"
	"sync"
	"time"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/queue"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
)

type memSessionRecord struct {
	meta          SessionMeta
	leaseUntilMs  int64
	todos         []TodoItem
	entries       []Entry
	rules         map[string]bool
	pending       []memQueuedMessage
	nextPendingID uint64
	cancelled     map[string]bool
	events        []protocol.SessionEventParams
	nextSeq       uint64
}

type memQueuedMessage struct {
	seqOrder uint64
	item     queue.QueuedItem
}

// MemoryStore is a pure-Go, zero-CGO, zero-SQL-driver in-memory Store for unit
// tests, embedded single-process engines, and lightweight hosts.
type MemoryStore struct {
	mu          sync.Mutex
	sessions    map[string]*memSessionRecord
	checkpoints map[string]TurnCheckpoint
	waits       map[string]SessionWait

	subsMu sync.RWMutex
	subs   map[string]map[uint64]chan protocol.SessionEventParams
	subSeq uint64
}

func NewMemoryStore() *MemoryStore {
	return &MemoryStore{
		sessions:    make(map[string]*memSessionRecord),
		checkpoints: make(map[string]TurnCheckpoint),
		waits:       make(map[string]SessionWait),
		subs:        make(map[string]map[uint64]chan protocol.SessionEventParams),
	}
}

func (m *MemoryStore) Close() error { return nil }

func (m *MemoryStore) CreateSession(ctx context.Context, meta SessionMeta) (SessionMeta, error) {
	caller := tenant.FromContext(ctx)
	if meta.OrgID == "" {
		meta.OrgID = caller.OrgID
	}
	if meta.UserID == "" {
		meta.UserID = caller.UserID
	}
	if meta.SessionID == "" {
		meta.SessionID = "sess_" + uuid.NewString()
	}
	if meta.PermissionMode == "" {
		meta.PermissionMode = protocol.PermissionModeDefault
	}
	if meta.TurnStatus == "" {
		meta.TurnStatus = TurnIdle
	}
	if meta.CreatedAtMs == 0 {
		meta.CreatedAtMs = time.Now().UnixMilli()
	}

	m.mu.Lock()
	defer m.mu.Unlock()
	if _, exists := m.sessions[meta.SessionID]; exists {
		return SessionMeta{}, fmt.Errorf("session %s already exists", meta.SessionID)
	}
	m.sessions[meta.SessionID] = &memSessionRecord{
		meta:      meta,
		rules:     make(map[string]bool),
		cancelled: make(map[string]bool),
		nextSeq:   1,
	}
	return meta, nil
}

func (m *MemoryStore) GetSession(_ context.Context, sessionID string) (SessionMeta, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return SessionMeta{}, ErrSessionNotFound
	}
	return rec.meta, nil
}

func (m *MemoryStore) GetSessionAuthorized(ctx context.Context, p tenant.Principal, sessionID string) (SessionMeta, error) {
	meta, err := m.GetSession(ctx, sessionID)
	if err != nil {
		return SessionMeta{}, err
	}
	if meta.OrgID != p.OrgID || meta.UserID != p.UserID {
		return SessionMeta{}, tenant.ErrForbidden
	}
	return meta, nil
}

func (m *MemoryStore) UpdatePermissionMode(_ context.Context, sessionID string, mode protocol.PermissionMode) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	rec.meta.PermissionMode = mode
	return nil
}

func (m *MemoryStore) UpdateModel(_ context.Context, sessionID, model string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	rec.meta.Model = model
	return nil
}

func (m *MemoryStore) UpdateRunnerID(_ context.Context, sessionID, runnerID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	rec.meta.RunnerID = runnerID
	return nil
}

func (m *MemoryStore) UpdateTurnState(_ context.Context, sessionID, turnID string, status TurnStatus) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	rec.meta.ActiveTurnID = turnID
	rec.meta.TurnStatus = status
	return nil
}

func (m *MemoryStore) ListSessions(_ context.Context, p tenant.Principal, limit int) ([]SessionSummary, error) {
	if limit <= 0 || limit > 200 {
		limit = 50
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var list []SessionSummary
	for _, rec := range m.sessions {
		if rec.meta.OrgID != p.OrgID || rec.meta.UserID != p.UserID || rec.meta.IsSidechain {
			continue
		}
		sum := SessionSummary{
			SessionID:      rec.meta.SessionID,
			Title:          "New Chat",
			RunnerID:       rec.meta.RunnerID,
			Model:          rec.meta.Model,
			PermissionMode: rec.meta.PermissionMode,
			TurnStatus:     rec.meta.TurnStatus,
			CreatedAtMs:    rec.meta.CreatedAtMs,
			UpdatedAtMs:    rec.meta.CreatedAtMs,
		}
		foundTitle := false
		for _, e := range rec.entries {
			if e.CreatedAtMs > sum.UpdatedAtMs {
				sum.UpdatedAtMs = e.CreatedAtMs
			}
			if !foundTitle && e.Role == RoleUser && e.Subtype == "" {
				for _, b := range e.Blocks {
					if b.Type == "text" && strings.TrimSpace(b.Text) != "" {
						title := strings.TrimSpace(b.Text)
						if nl := strings.IndexByte(title, '\n'); nl > 0 {
							title = strings.TrimSpace(title[:nl])
						}
						if r := []rune(title); len(r) > 56 {
							title = string(r[:56]) + "..."
						}
						sum.Title = title
						foundTitle = true
						break
					}
				}
			}
		}
		list = append(list, sum)
	}
	sort.Slice(list, func(i, j int) bool { return list[i].CreatedAtMs > list[j].CreatedAtMs })
	if len(list) > limit {
		list = list[:limit]
	}
	return list, nil
}

func (m *MemoryStore) DeleteSession(_ context.Context, p tenant.Principal, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if rec.meta.OrgID != p.OrgID || rec.meta.UserID != p.UserID {
		return tenant.ErrForbidden
	}
	delete(m.sessions, sessionID)
	for gid, cp := range m.checkpoints {
		if cp.SessionID == sessionID {
			delete(m.checkpoints, gid)
		}
	}
	for wid, w := range m.waits {
		if w.SessionID == sessionID {
			delete(m.waits, wid)
		}
	}
	return nil
}

func cloneEntry(e Entry) Entry {
	e.Blocks = append([]ContentBlock(nil), e.Blocks...)
	e.StreamedThinking = append([]StreamedThinkingPart(nil), e.StreamedThinking...)
	if e.PreservedSegment != nil {
		seg := *e.PreservedSegment
		e.PreservedSegment = &seg
	}
	return e
}

func (m *MemoryStore) AppendEntry(_ context.Context, entry Entry) (Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[entry.SessionID]
	if !ok {
		return Entry{}, ErrSessionNotFound
	}
	if entry.ID == "" {
		entry.ID = "msg_" + uuid.NewString()
	}
	if entry.ParentID == "" && entry.Subtype != "compact_boundary" {
		entry.ParentID = rec.meta.ActiveLeafID
	}
	if entry.CreatedAtMs == 0 {
		entry.CreatedAtMs = time.Now().UnixMilli()
	}
	rec.entries = append(rec.entries, cloneEntry(entry))
	rec.meta.ActiveLeafID = entry.ID
	return cloneEntry(entry), nil
}

func (m *MemoryStore) ProjectActiveChain(_ context.Context, sessionID string) ([]Entry, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrSessionNotFound
	}
	if rec.meta.ActiveLeafID == "" {
		return nil, nil
	}
	return ProjectChainFromEntries(rec.entries, rec.meta.ActiveLeafID), nil
}

func (m *MemoryStore) ReadHistorySnapshot(_ context.Context, caller tenant.Principal, sessionID string) (ConsistentHistorySnapshot, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ConsistentHistorySnapshot{}, ErrSessionNotFound
	}
	if rec.meta.OrgID != caller.OrgID || rec.meta.UserID != caller.UserID {
		return ConsistentHistorySnapshot{}, tenant.ErrForbidden
	}

	var entries []Entry
	if rec.meta.ActiveLeafID != "" {
		entries = ProjectChainFromEntries(rec.entries, rec.meta.ActiveLeafID)
	}
	var entryMaxSeq uint64
	for _, e := range entries {
		if e.EventSeq > entryMaxSeq {
			entryMaxSeq = e.EventSeq
		}
	}

	var activeCP *TurnCheckpoint
	if rec.meta.ActiveTurnID != "" && (rec.meta.TurnStatus == TurnAwaitingApproval || rec.meta.TurnStatus == TurnAwaitingQuestion) {
		for _, cp := range m.checkpoints {
			if cp.SessionID == sessionID && cp.TurnID == rec.meta.ActiveTurnID {
				if activeCP == nil || cp.CreatedAtMs >= activeCP.CreatedAtMs {
					cpCopy := cp
					activeCP = &cpCopy
				}
			}
		}
	}

	queueItems := sortedPendingItems(rec.pending)
	eventsCopy := make([]protocol.SessionEventParams, len(rec.events))
	copy(eventsCopy, rec.events)

	lastSeq := entryMaxSeq
	var inflight []protocol.SessionEventParams
	for _, ev := range eventsCopy {
		if ev.Seq > lastSeq {
			lastSeq = ev.Seq
		}
		if ev.Seq > entryMaxSeq {
			inflight = append(inflight, ev)
		}
	}
	SortEventsBySeq(inflight)

	return ConsistentHistorySnapshot{
		Meta:             rec.meta,
		Entries:          entries,
		Todos:            append([]TodoItem(nil), rec.todos...),
		LastSeq:          lastSeq,
		ActiveCheckpoint: activeCP,
		Queue:            queueItems,
		MilestoneEvents:  eventsCopy,
		InflightEvents:   inflight,
	}, nil
}

func (m *MemoryStore) ForkSession(ctx context.Context, sourceSessionID, fromEntryID string) (SessionMeta, error) {
	m.mu.Lock()
	srcRec, ok := m.sessions[sourceSessionID]
	if !ok {
		m.mu.Unlock()
		return SessionMeta{}, ErrSessionNotFound
	}
	src := srcRec.meta
	all := make([]Entry, len(srcRec.entries))
	copy(all, srcRec.entries)
	m.mu.Unlock()

	targetLeaf := fromEntryID
	if targetLeaf == "" {
		targetLeaf = src.ActiveLeafID
	}
	byID := make(map[string]Entry, len(all))
	for _, e := range all {
		byID[e.ID] = e
	}
	if targetLeaf != "" {
		if _, exists := byID[targetLeaf]; !exists {
			return SessionMeta{}, ErrEntryNotFound
		}
	}

	var rev []Entry
	curr := targetLeaf
	seen := map[string]bool{}
	for curr != "" && !seen[curr] {
		seen[curr] = true
		e, exists := byID[curr]
		if !exists {
			break
		}
		rev = append(rev, e)
		if e.Subtype == "compact_boundary" && e.PreservedSegment != nil && e.PreservedSegment.TailID != "" {
			pCurr := e.PreservedSegment.TailID
			for pCurr != "" && !seen[pCurr] {
				seen[pCurr] = true
				pe, pOk := byID[pCurr]
				if !pOk {
					break
				}
				rev = append(rev, pe)
				if pCurr == e.PreservedSegment.HeadID {
					break
				}
				pCurr = pe.ParentID
			}
			break
		}
		curr = e.ParentID
	}

	newSession, err := m.CreateSession(ctx, SessionMeta{
		OrgID:          src.OrgID,
		UserID:         src.UserID,
		RunnerID:       src.RunnerID,
		Model:          src.Model,
		PermissionMode: src.PermissionMode,
		SystemPrompt:   src.SystemPrompt,
	})
	if err != nil {
		return SessionMeta{}, err
	}

	idRemap := make(map[string]string, len(rev))
	for i := len(rev) - 1; i >= 0; i-- {
		orig := rev[i]
		newID := "msg_" + uuid.NewString()
		idRemap[orig.ID] = newID
		var clonedSeg *PreservedSegment
		if orig.PreservedSegment != nil {
			clonedSeg = &PreservedSegment{
				HeadID:   idRemap[orig.PreservedSegment.HeadID],
				TailID:   idRemap[orig.PreservedSegment.TailID],
				AnchorID: idRemap[orig.PreservedSegment.AnchorID],
			}
		}
		if _, err := m.AppendEntry(ctx, Entry{
			ID:               newID,
			SessionID:        newSession.SessionID,
			TurnID:           orig.TurnID,
			ParentID:         idRemap[orig.ParentID],
			Role:             orig.Role,
			Subtype:          orig.Subtype,
			Blocks:           orig.Blocks,
			StreamedThinking: orig.StreamedThinking,
			PreservedSegment: clonedSeg,
		}); err != nil {
			return SessionMeta{}, err
		}
	}
	return m.GetSession(ctx, newSession.SessionID)
}

func (m *MemoryStore) RewindSession(_ context.Context, sessionID, toEntryID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if TurnBusy(rec.meta.TurnStatus) {
		return ErrTurnNotActive
	}
	if toEntryID != "" && !hasEntry(rec.entries, toEntryID) {
		return ErrEntryNotFound
	}
	m.deleteCheckpointsLocked(sessionID, "")
	rec.pending = nil
	rec.meta.ActiveLeafID = toEntryID
	rec.meta.TurnStatus = TurnIdle
	rec.meta.ActiveTurnID = ""
	return nil
}

func (m *MemoryStore) BeginRewind(_ context.Context, sessionID, toEntryID string, rewindConversation bool) (string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return "", ErrSessionNotFound
	}
	nowMs := time.Now().UnixMilli()
	if TurnBusy(rec.meta.TurnStatus) || (rec.meta.TurnStatus == TurnRewinding && !RewindLeaseExpired(rec.meta.ActiveTurnID, nowMs)) {
		return "", ErrTurnNotActive
	}
	if rewindConversation && toEntryID != "" && !hasEntry(rec.entries, toEntryID) {
		return "", ErrEntryNotFound
	}
	rewindID := fmt.Sprintf("rewind_%d_%s", nowMs, uuid.NewString()[:8])
	rec.meta.ActiveTurnID = rewindID
	rec.meta.TurnStatus = TurnRewinding
	return rewindID, nil
}

func (m *MemoryStore) CompleteRewind(_ context.Context, sessionID, rewindID, toEntryID string, rewindConversation bool) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if rec.meta.TurnStatus != TurnRewinding || rec.meta.ActiveTurnID != rewindID {
		return ErrTurnNotActive
	}
	if rewindConversation {
		if toEntryID != "" && !hasEntry(rec.entries, toEntryID) {
			return ErrEntryNotFound
		}
		m.deleteCheckpointsLocked(sessionID, "")
		rec.pending = nil
		rec.meta.ActiveLeafID = toEntryID
	}
	rec.meta.TurnStatus = TurnIdle
	rec.meta.ActiveTurnID = ""
	return nil
}

func (m *MemoryStore) AbortRewind(_ context.Context, sessionID, rewindID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if rec.meta.TurnStatus != TurnRewinding || rec.meta.ActiveTurnID != rewindID {
		return nil
	}
	rec.meta.TurnStatus = TurnIdle
	rec.meta.ActiveTurnID = ""
	return nil
}

func (m *MemoryStore) CompactSession(ctx context.Context, sessionID, summaryText string, keepRecent int) (Entry, error) {
	chain, err := m.ProjectActiveChain(ctx, sessionID)
	if err != nil {
		return Entry{}, err
	}
	latestSeq, _ := m.LatestEventSeq(ctx, sessionID)
	var seg *PreservedSegment
	if keepRecent > 0 && len(chain) > keepRecent {
		slice := chain[len(chain)-keepRecent:]
		seg = &PreservedSegment{
			HeadID:   slice[0].ID,
			TailID:   slice[len(slice)-1].ID,
			AnchorID: slice[0].ParentID,
		}
	}
	return m.AppendEntry(ctx, Entry{
		SessionID:        sessionID,
		EventSeq:         latestSeq,
		Role:             RoleUser,
		Subtype:          "compact_boundary",
		Blocks:           []ContentBlock{{Type: "text", Text: summaryText}},
		PreservedSegment: seg,
	})
}

func (m *MemoryStore) SetTodos(_ context.Context, sessionID string, todos []TodoItem) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil
	}
	rec.todos = append([]TodoItem(nil), todos...)
	return nil
}

func (m *MemoryStore) GetTodos(_ context.Context, sessionID string) ([]TodoItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrSessionNotFound
	}
	return append([]TodoItem(nil), rec.todos...), nil
}

func (m *MemoryStore) SaveSessionRule(_ context.Context, sessionID, ruleKey string) error {
	if sessionID == "" || ruleKey == "" {
		return nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.sessions[sessionID]; ok {
		rec.rules[ruleKey] = true
	}
	return nil
}

func (m *MemoryStore) HasSessionRule(_ context.Context, sessionID, ruleKey string) (bool, error) {
	if sessionID == "" || ruleKey == "" {
		return false, nil
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return false, nil
	}
	return rec.rules[ruleKey], nil
}

func (m *MemoryStore) SaveWait(_ context.Context, w SessionWait) error {
	if w.WaitID == "" || w.SessionID == "" || w.Kind == "" {
		return errors.New("session wait needs an id, a session and a kind")
	}
	if w.CreatedAtMs == 0 {
		w.CreatedAtMs = time.Now().UnixMilli()
	}
	w.Arrived = false
	w.Payload = nil

	m.mu.Lock()
	defer m.mu.Unlock()
	for id, existing := range m.waits {
		if existing.SessionID == w.SessionID && existing.Kind == w.Kind && existing.Key == w.Key {
			delete(m.waits, id)
		}
	}
	m.waits[w.WaitID] = w
	return nil
}

func (m *MemoryStore) SessionWaits(_ context.Context, sessionID string) ([]SessionWait, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SessionWait
	for _, w := range m.waits {
		if w.SessionID == sessionID {
			out = append(out, cloneWait(w))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAtMs < out[j].CreatedAtMs })
	return out, nil
}

func (m *MemoryStore) MatchWaits(_ context.Context, kind, key, sessionID string) ([]SessionWait, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SessionWait
	for _, w := range m.waits {
		if w.Arrived || w.Kind != kind {
			continue
		}
		if w.Key != "" && w.Key != key {
			continue
		}
		if sessionID != "" && w.SessionID != sessionID {
			continue
		}
		out = append(out, cloneWait(w))
	}
	sort.Slice(out, func(i, j int) bool { return out[i].CreatedAtMs < out[j].CreatedAtMs })
	return out, nil
}

func (m *MemoryStore) DueWaits(_ context.Context, nowMs int64, limit int) ([]SessionWait, error) {
	if limit <= 0 {
		limit = 100
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	var out []SessionWait
	for _, w := range m.waits {
		if w.DeadlineMs <= nowMs {
			out = append(out, cloneWait(w))
		}
	}
	sort.Slice(out, func(i, j int) bool { return out[i].DeadlineMs < out[j].DeadlineMs })
	if len(out) > limit {
		out = out[:limit]
	}
	return out, nil
}

func (m *MemoryStore) MarkWaitArrived(_ context.Context, waitID string, payload json.RawMessage, nowMs int64) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.waits[waitID]
	if !ok || w.Arrived {
		return false, nil
	}
	w.Arrived = true
	w.Payload = append(json.RawMessage(nil), payload...)
	w.DeadlineMs = nowMs
	m.waits[waitID] = w
	return true, nil
}

func (m *MemoryStore) ClaimWait(_ context.Context, waitID, turnID string) (SessionWait, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	w, ok := m.waits[waitID]
	if !ok {
		return SessionWait{}, ErrWaitNotFound
	}
	rec, ok := m.sessions[w.SessionID]
	if !ok {
		return SessionWait{}, ErrSessionNotFound
	}
	if TurnBusy(rec.meta.TurnStatus) || rec.meta.TurnStatus == TurnRewinding {
		return SessionWait{}, ErrTurnNotActive
	}
	delete(m.waits, waitID)
	rec.meta.ActiveTurnID = turnID
	rec.meta.TurnStatus = TurnRunning
	rec.leaseUntilMs = time.Now().UnixMilli() + DefaultTurnLeaseMs
	return cloneWait(w), nil
}

func (m *MemoryStore) SaveCheckpoint(_ context.Context, cp TurnCheckpoint) error {
	if cp.CreatedAtMs == 0 {
		cp.CreatedAtMs = time.Now().UnixMilli()
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[cp.SessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if rec.meta.ActiveTurnID != cp.TurnID || rec.meta.TurnStatus != TurnRunning {
		return ErrTurnNotActive
	}
	if rec.cancelled[cp.TurnID] {
		return context.Canceled
	}
	m.checkpoints[cp.GateID] = cloneCheckpoint(cp)
	next := TurnAwaitingApproval
	if cp.GateKind == "question" {
		next = TurnAwaitingQuestion
	}
	rec.meta.TurnStatus = next
	rec.leaseUntilMs = 0
	return nil
}

func (m *MemoryStore) Checkpoint(ctx context.Context, gateID string) (TurnCheckpoint, error) {
	caller := tenant.FromContext(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	cp, ok := m.checkpoints[gateID]
	if !ok {
		return TurnCheckpoint{}, ErrCheckpointNotFound
	}
	if caller.OrgID != cp.OrgID || caller.UserID != cp.UserID {
		return TurnCheckpoint{}, tenant.ErrForbidden
	}
	rec, ok := m.sessions[cp.SessionID]
	if !ok {
		return TurnCheckpoint{}, ErrSessionNotFound
	}
	if rec.meta.ActiveTurnID != cp.TurnID || (rec.meta.TurnStatus != TurnAwaitingApproval && rec.meta.TurnStatus != TurnAwaitingQuestion) {
		return TurnCheckpoint{}, ErrTurnNotActive
	}
	return cloneCheckpoint(cp), nil
}

func (m *MemoryStore) ClaimCheckpoint(ctx context.Context, gateID string) (TurnCheckpoint, error) {
	caller := tenant.FromContext(ctx)
	m.mu.Lock()
	defer m.mu.Unlock()
	cp, ok := m.checkpoints[gateID]
	if !ok {
		return TurnCheckpoint{}, ErrCheckpointNotFound
	}
	if caller.OrgID != cp.OrgID || caller.UserID != cp.UserID {
		return TurnCheckpoint{}, tenant.ErrForbidden
	}
	rec, ok := m.sessions[cp.SessionID]
	if !ok {
		return TurnCheckpoint{}, ErrSessionNotFound
	}
	if rec.meta.ActiveTurnID != cp.TurnID || (rec.meta.TurnStatus != TurnAwaitingApproval && rec.meta.TurnStatus != TurnAwaitingQuestion) {
		return TurnCheckpoint{}, ErrTurnNotActive
	}
	delete(m.checkpoints, gateID)
	rec.meta.TurnStatus = TurnRunning
	rec.leaseUntilMs = time.Now().UnixMilli() + DefaultTurnLeaseMs
	return cloneCheckpoint(cp), nil
}

func (m *MemoryStore) ActiveCheckpoint(_ context.Context, sessionID string) (*TurnCheckpoint, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrSessionNotFound
	}
	if rec.meta.ActiveTurnID == "" || (rec.meta.TurnStatus != TurnAwaitingApproval && rec.meta.TurnStatus != TurnAwaitingQuestion) {
		return nil, nil
	}
	var best *TurnCheckpoint
	for _, cp := range m.checkpoints {
		if cp.SessionID == sessionID && cp.TurnID == rec.meta.ActiveTurnID {
			if best == nil || cp.CreatedAtMs >= best.CreatedAtMs {
				c := cloneCheckpoint(cp)
				best = &c
			}
		}
	}
	return best, nil
}

func (m *MemoryStore) ListQueuedMessages(_ context.Context, sessionID string) ([]queue.QueuedItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil, nil
	}
	return sortedPendingItems(rec.pending), nil
}

func (m *MemoryStore) RemoveQueuedMessage(_ context.Context, sessionID, messageID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return false, nil
	}
	for i, pm := range rec.pending {
		if pm.item.UUID == messageID {
			rec.pending = append(rec.pending[:i], rec.pending[i+1:]...)
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryStore) ClearQueuedMessages(_ context.Context, sessionID string) ([]string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok || len(rec.pending) == 0 {
		return nil, nil
	}
	ids := make([]string, len(rec.pending))
	for i, pm := range rec.pending {
		ids[i] = pm.item.UUID
	}
	rec.pending = nil
	return ids, nil
}

func (m *MemoryStore) SteerQueuedMessage(_ context.Context, sessionID, messageID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return false, nil
	}
	for i := range rec.pending {
		if rec.pending[i].item.UUID == messageID {
			rec.pending[i].item.Priority = protocol.PriorityNow
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryStore) UpdateQueuedMessage(_ context.Context, sessionID, messageID, prompt string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return false, nil
	}
	for i := range rec.pending {
		if rec.pending[i].item.UUID == messageID {
			rec.pending[i].item.Prompt = prompt
			return true, nil
		}
	}
	return false, nil
}

func (m *MemoryStore) EnsureTurnIdle(_ context.Context, sessionID string) error {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return ErrSessionNotFound
	}
	if TurnBusy(rec.meta.TurnStatus) || (rec.meta.TurnStatus == TurnRewinding && !RewindLeaseExpired(rec.meta.ActiveTurnID, time.Now().UnixMilli())) {
		return ErrTurnNotActive
	}
	return nil
}

func (m *MemoryStore) QueueIfBusy(_ context.Context, sessionID string, item queue.QueuedItem) (string, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return "", false, ErrSessionNotFound
	}
	if rec.meta.TurnStatus == TurnRewinding {
		if !RewindLeaseExpired(rec.meta.ActiveTurnID, time.Now().UnixMilli()) {
			return "", false, ErrTurnNotActive
		}
		rec.meta.TurnStatus = TurnIdle
		rec.meta.ActiveTurnID = ""
		return "", false, nil
	}
	if !TurnBusy(rec.meta.TurnStatus) {
		return "", false, nil
	}
	if item.UUID == "" {
		item.UUID = uuid.NewString()
	}
	if item.Priority == "" {
		item.Priority = protocol.PriorityNext
	}
	rec.nextPendingID++
	rec.pending = append(rec.pending, memQueuedMessage{seqOrder: rec.nextPendingID, item: item})
	return rec.meta.ActiveTurnID, true, nil
}

func (m *MemoryStore) TryStartTurn(_ context.Context, sessionID, turnID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return false, nil
	}
	if TurnBusy(rec.meta.TurnStatus) || rec.meta.TurnStatus == TurnRewinding {
		return false, nil
	}
	rec.meta.ActiveTurnID = turnID
	rec.meta.TurnStatus = TurnRunning
	rec.leaseUntilMs = time.Now().UnixMilli() + DefaultTurnLeaseMs
	return true, nil
}

func (m *MemoryStore) RenewTurnLease(_ context.Context, sessionID, turnID string, leaseUntilMs int64) error {
	if leaseUntilMs <= 0 {
		leaseUntilMs = time.Now().UnixMilli() + DefaultTurnLeaseMs
	}
	m.mu.Lock()
	defer m.mu.Unlock()
	if rec, ok := m.sessions[sessionID]; ok && rec.meta.ActiveTurnID == turnID && rec.meta.TurnStatus == TurnRunning {
		rec.leaseUntilMs = leaseUntilMs
	}
	return nil
}

func (m *MemoryStore) RequestCancel(_ context.Context, sessionID string) (string, bool, []string, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return "", false, nil, ErrSessionNotFound
	}
	turnID := rec.meta.ActiveTurnID
	status := rec.meta.TurnStatus
	if !TurnBusy(status) {
		return turnID, false, nil, nil
	}
	rec.cancelled[turnID] = true
	deadRunningLease := status == TurnRunning && rec.leaseUntilMs > 0 && rec.leaseUntilMs <= time.Now().UnixMilli()
	if status != TurnRunning || deadRunningLease {
		m.deleteCheckpointsLocked(sessionID, turnID)
		repairDanglingToolUsesMem(rec, turnID, "[Tool execution cancelled by user]")
		rec.meta.TurnStatus = TurnCancelled
		rec.leaseUntilMs = 0
	}
	var removed []string
	for _, pm := range rec.pending {
		removed = append(removed, pm.item.UUID)
	}
	rec.pending = nil
	return turnID, true, removed, nil
}

func (m *MemoryStore) TurnCancelled(_ context.Context, sessionID, turnID string) (bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return true, ErrSessionNotFound
	}
	return rec.meta.ActiveTurnID != turnID || rec.cancelled[turnID], nil
}

func (m *MemoryStore) FinishTurn(_ context.Context, sessionID, turnID string, status TurnStatus) (TurnStatus, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return status, false, ErrSessionNotFound
	}
	if rec.meta.ActiveTurnID != turnID || rec.meta.TurnStatus != TurnRunning {
		return rec.meta.TurnStatus, false, nil
	}
	if rec.cancelled[turnID] {
		status = TurnCancelled
	}
	if status == TurnCancelled || status == TurnFailed {
		repairDanglingToolUsesMem(rec, turnID, "[Tool execution interrupted before completion]")
	}
	rec.meta.TurnStatus = status
	rec.leaseUntilMs = 0
	return status, true, nil
}

func (m *MemoryStore) TakeSteering(_ context.Context, sessionID, turnID string) ([]queue.QueuedItem, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil, ErrSessionNotFound
	}
	if rec.meta.ActiveTurnID != turnID || rec.meta.TurnStatus != TurnRunning {
		return nil, ErrTurnNotActive
	}
	if rec.cancelled[turnID] {
		return nil, context.Canceled
	}
	return takeQueuedMem(rec, true), nil
}

func (m *MemoryStore) StartQueuedTurn(_ context.Context, sessionID, turnID string) (queue.QueuedItem, bool, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return queue.QueuedItem{}, false, ErrSessionNotFound
	}
	if TurnBusy(rec.meta.TurnStatus) || rec.meta.TurnStatus == TurnRewinding {
		return queue.QueuedItem{}, false, nil
	}
	items := takeQueuedMem(rec, false)
	if len(items) == 0 {
		return queue.QueuedItem{}, false, nil
	}
	rec.meta.ActiveTurnID = turnID
	rec.meta.TurnStatus = TurnRunning
	rec.leaseUntilMs = time.Now().UnixMilli() + DefaultTurnLeaseMs
	return items[0], true, nil
}

func (m *MemoryStore) AppendEvent(_ context.Context, sessionID, turnID, kind string, payload any) (protocol.SessionEventParams, error) {
	rawPayload, err := json.Marshal(payload)
	if err != nil {
		return protocol.SessionEventParams{}, err
	}
	nowMs := time.Now().UnixMilli()

	m.mu.Lock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		m.mu.Unlock()
		return protocol.SessionEventParams{}, ErrSessionNotFound
	}
	seq := rec.nextSeq
	rec.nextSeq++
	evt := protocol.SessionEventParams{
		SessionID:   sessionID,
		TurnID:      turnID,
		Seq:         seq,
		TimestampMs: uint64(nowMs),
		Kind:        kind,
		Payload:     rawPayload,
	}
	rec.events = append(rec.events, evt)
	m.mu.Unlock()

	m.subsMu.RLock()
	for _, ch := range m.subs[sessionID] {
		select {
		case ch <- evt:
		default:
		}
	}
	m.subsMu.RUnlock()
	return evt, nil
}

func (m *MemoryStore) ListEventsSince(_ context.Context, sessionID string, afterSeq uint64) ([]protocol.SessionEventParams, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil, nil
	}
	var out []protocol.SessionEventParams
	for _, ev := range rec.events {
		if ev.Seq > afterSeq {
			out = append(out, ev)
		}
	}
	return out, nil
}

func (m *MemoryStore) ListMilestoneEvents(_ context.Context, sessionID string, upToSeq uint64) ([]protocol.SessionEventParams, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok {
		return nil, nil
	}
	var out []protocol.SessionEventParams
	for _, ev := range rec.events {
		if upToSeq > 0 && ev.Seq > upToSeq {
			continue
		}
		out = append(out, ev)
	}
	return out, nil
}

func (m *MemoryStore) LatestEventSeq(_ context.Context, sessionID string) (uint64, error) {
	m.mu.Lock()
	defer m.mu.Unlock()
	rec, ok := m.sessions[sessionID]
	if !ok || len(rec.events) == 0 {
		return 0, nil
	}
	return rec.events[len(rec.events)-1].Seq, nil
}

func (m *MemoryStore) SubscribeEvents(sessionID string) (<-chan protocol.SessionEventParams, func()) {
	ch := make(chan protocol.SessionEventParams, 256)
	m.subsMu.Lock()
	m.subSeq++
	id := m.subSeq
	if m.subs[sessionID] == nil {
		m.subs[sessionID] = make(map[uint64]chan protocol.SessionEventParams)
	}
	m.subs[sessionID][id] = ch
	m.subsMu.Unlock()

	return ch, func() {
		m.subsMu.Lock()
		if subs := m.subs[sessionID]; subs != nil {
			delete(subs, id)
		}
		m.subsMu.Unlock()
	}
}

func (m *MemoryStore) deleteCheckpointsLocked(sessionID, turnID string) {
	for gid, cp := range m.checkpoints {
		if cp.SessionID == sessionID && (turnID == "" || cp.TurnID == turnID) {
			delete(m.checkpoints, gid)
		}
	}
}

func hasEntry(entries []Entry, id string) bool {
	for _, e := range entries {
		if e.ID == id {
			return true
		}
	}
	return false
}

func priorityRank(p protocol.TurnPriority) int {
	switch p {
	case protocol.PriorityNow:
		return 0
	case protocol.PriorityLater:
		return 2
	default:
		return 1
	}
}

func sortedPendingRecords(pending []memQueuedMessage) []memQueuedMessage {
	cp := append([]memQueuedMessage(nil), pending...)
	sort.Slice(cp, func(i, j int) bool {
		ri, rj := priorityRank(cp[i].item.Priority), priorityRank(cp[j].item.Priority)
		if ri != rj {
			return ri < rj
		}
		return cp[i].seqOrder < cp[j].seqOrder
	})
	return cp
}

func sortedPendingItems(pending []memQueuedMessage) []queue.QueuedItem {
	ordered := sortedPendingRecords(pending)
	out := make([]queue.QueuedItem, len(ordered))
	for i, pm := range ordered {
		out[i] = pm.item
	}
	return out
}

func takeQueuedMem(rec *memSessionRecord, steering bool) []queue.QueuedItem {
	ordered := sortedPendingRecords(rec.pending)
	var chosen []queue.QueuedItem
	taken := make(map[string]bool)
	for _, pm := range ordered {
		if steering && pm.item.Priority == protocol.PriorityLater {
			continue
		}
		chosen = append(chosen, pm.item)
		taken[pm.item.UUID] = true
		if !steering {
			break
		}
	}
	if len(taken) > 0 {
		next := rec.pending[:0]
		for _, pm := range rec.pending {
			if !taken[pm.item.UUID] {
				next = append(next, pm)
			}
		}
		rec.pending = next
	}
	return chosen
}

func repairDanglingToolUsesMem(rec *memSessionRecord, turnID, reason string) {
	leafID := rec.meta.ActiveLeafID
	if leafID == "" {
		return
	}
	var leaf *Entry
	for i := len(rec.entries) - 1; i >= 0; i-- {
		if rec.entries[i].ID == leafID {
			leaf = &rec.entries[i]
			break
		}
	}
	if leaf == nil || leaf.Role != RoleAssistant {
		return
	}
	var repairBlocks []ContentBlock
	for _, b := range leaf.Blocks {
		if b.Type == "tool_use" && b.ToolCallID != "" {
			repairBlocks = append(repairBlocks, ContentBlock{
				Type:       "tool_result",
				ToolCallID: b.ToolCallID,
				Content:    reason,
				IsError:    true,
			})
		}
	}
	if len(repairBlocks) == 0 {
		return
	}
	var latestSeq uint64
	if n := len(rec.events); n > 0 {
		latestSeq = rec.events[n-1].Seq
	}
	repairID := "msg_" + uuid.NewString()
	rec.entries = append(rec.entries, Entry{
		ID:          repairID,
		SessionID:   rec.meta.SessionID,
		TurnID:      turnID,
		EventSeq:    latestSeq,
		ParentID:    leafID,
		Role:        RoleUser,
		Blocks:      repairBlocks,
		CreatedAtMs: time.Now().UnixMilli(),
	})
	rec.meta.ActiveLeafID = repairID
}

func cloneCheckpoint(cp TurnCheckpoint) TurnCheckpoint {
	cp.OutboundRequest = append(json.RawMessage(nil), cp.OutboundRequest...)
	cp.CompletedResults = append([]ContentBlock(nil), cp.CompletedResults...)
	cp.RemainingCalls = append([]PendingToolCall(nil), cp.RemainingCalls...)
	return cp
}

func cloneWait(w SessionWait) SessionWait {
	w.Payload = append(json.RawMessage(nil), w.Payload...)
	return w
}

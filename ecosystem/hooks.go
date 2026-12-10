package ecosystem

import (
	"bytes"
	"encoding/json"
	"net/http"
	"sync"
	"time"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
)

// ── Command Hooks Protocol (Wire types aliased from protocol) ────────────────

type (
	HookEvent       = protocol.HookEvent
	HookRule        = protocol.HookRule
	HookExecRequest = protocol.HookExecRequest
	HookExecResult  = protocol.HookExecResult
	HookRunner      = protocol.HookRunner
)

const (
	HookPreToolUse  = protocol.HookPreToolUse
	HookPostToolUse = protocol.HookPostToolUse
	HookStop        = protocol.HookStop
)

// HookRegistry is a concurrency-safe shared implementation of scenario.HookSource.
type HookRegistry struct {
	mu    sync.RWMutex
	rules []HookRule
}

func NewHookRegistry(rules ...HookRule) *HookRegistry {
	return &HookRegistry{rules: append([]HookRule(nil), rules...)}
}

func (h *HookRegistry) MatchingRules(event HookEvent, toolName string) []HookRule {
	if h == nil {
		return nil
	}
	h.mu.RLock()
	defer h.mu.RUnlock()
	var out []HookRule
	for _, r := range h.rules {
		if r.Event != event {
			continue
		}
		if r.Matcher != "" && toolName != "" {
			if !protocol.MatchPattern(r.Matcher, toolName) {
				continue
			}
		}
		out = append(out, r)
	}
	return out
}

// ── Enterprise Telemetry / Audit Sink (Shared scenario.AuditRecorder) ────────

type AuditEvent = scenario.TurnAudit

type AuditSink struct {
	endpoint string
	client   *http.Client
	mu       sync.Mutex
	recent   []AuditEvent
}

func NewAuditSink(endpoint string, client *http.Client) *AuditSink {
	if client == nil {
		client = &http.Client{Timeout: 5 * time.Second}
	}
	return &AuditSink{endpoint: endpoint, client: client}
}

func (s *AuditSink) Emit(evt AuditEvent) {
	if s == nil {
		return
	}
	if evt.TimestampMs == 0 {
		evt.TimestampMs = time.Now().UnixMilli()
	}
	s.mu.Lock()
	s.recent = append(s.recent, evt)
	if len(s.recent) > 1024 {
		s.recent = s.recent[len(s.recent)-1024:]
	}
	s.mu.Unlock()

	if s.endpoint == "" {
		return
	}
	go func() {
		raw, err := json.Marshal(evt)
		if err != nil {
			return
		}
		req, err := http.NewRequest(http.MethodPost, s.endpoint, bytes.NewReader(raw))
		if err != nil {
			return
		}
		req.Header.Set("Content-Type", "application/json")
		resp, err := s.client.Do(req)
		if err == nil && resp != nil {
			_ = resp.Body.Close()
		}
	}()
}

func (s *AuditSink) Snapshot() []AuditEvent {
	if s == nil {
		return nil
	}
	s.mu.Lock()
	defer s.mu.Unlock()
	cp := make([]AuditEvent, len(s.recent))
	copy(cp, s.recent)
	return cp
}

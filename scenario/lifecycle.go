package scenario

import (
	"context"
	"encoding/json"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/session"
)

// Lifecycle observes a session's turns. It replaces the turn-related methods of the
// old loop.BotHooks.
type Lifecycle interface {
	// BeforeTurn runs before the first model call of a turn (budget checks, waking
	// a stopped VM). An error fails the turn.
	BeforeTurn(ctx context.Context, t TurnInfo) error
	// OnUsage reports every model call: the main loop, compaction and subagents.
	OnUsage(ctx context.Context, u UsageInfo)
	// OnGate reports a new pending item (approval, takeover, question, ...).
	OnGate(ctx context.Context, g GateInfo)
	// OnTurnEnd reports how a turn ended, whether it completed, failed or was cancelled.
	OnTurnEnd(ctx context.Context, t TurnEnd)
}

// TurnInfo identifies a turn.
type TurnInfo struct {
	Session SessionRef
	TurnID  string
}

// Usage purposes.
const (
	PurposeMain     = "main"
	PurposeCompact  = "compact"
	PurposeSubagent = "subagent"
)

// UsageInfo describes one model call.
type UsageInfo struct {
	Session SessionRef
	TurnID  string
	Model   string
	Purpose string // PurposeMain, PurposeCompact or PurposeSubagent
	Tier    string // subagent tier chosen by the SubagentRouter, if any
	Reason  string // routing reason, if any
	Usage   llm.Usage
}

// GateInfo describes a pending item that waits on the user or an external result.
type GateInfo struct {
	Session   SessionRef
	TurnID    string
	GateID    string
	Kind      string // "approval", "takeover", "question" or a Suspend kind
	ToolName  string
	Reason    string
	Arguments json.RawMessage
	Tainted   bool
}

// TurnEnd describes how a turn ended.
type TurnEnd struct {
	Session SessionRef
	TurnID  string
	Status  session.TurnStatus
	// Seq is the event sequence of the turn's final event, when there is one.
	Seq uint64
	// Quiet is set when the turn asked not to raise an unread notification.
	Quiet bool
}

// NopLifecycle implements Lifecycle with no-ops; embed it to implement only the
// methods you need.
type NopLifecycle struct{}

func (NopLifecycle) BeforeTurn(context.Context, TurnInfo) error { return nil }
func (NopLifecycle) OnUsage(context.Context, UsageInfo)         {}
func (NopLifecycle) OnGate(context.Context, GateInfo)           {}
func (NopLifecycle) OnTurnEnd(context.Context, TurnEnd)         {}

// HookSource matches runner command hooks for a tool event (implemented by
// *ecosystem.HookRegistry or custom control-plane hook stores).
type HookSource interface {
	MatchingRules(event protocol.HookEvent, toolName string) []protocol.HookRule
}

// TurnAudit summarizes one completed turn for telemetry/audit pipelines.
type TurnAudit struct {
	TimestampMs  int64  `json:"timestamp_ms"`
	OrgID        string `json:"org_id"`
	UserID       string `json:"user_id"`
	SessionID    string `json:"session_id"`
	TurnID       string `json:"turn_id"`
	Model        string `json:"model"`
	Status       string `json:"status"`
	InputTokens  int    `json:"input_tokens"`
	OutputTokens int    `json:"output_tokens"`
	ToolCalls    int    `json:"tool_calls"`
	DurationMs   int64  `json:"duration_ms"`
}

// AuditRecorder receives TurnAudit records (implemented by *ecosystem.AuditSink
// or custom telemetry sinks).
type AuditRecorder interface {
	Emit(evt TurnAudit)
}

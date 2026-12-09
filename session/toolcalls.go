package session

import (
	"context"
	"encoding/json"

	"github.com/curu-labs/agent-core/protocol"
)

// EventLister is the part of Store that TurnToolCalls reads.
type EventLister interface {
	ListEventsSince(ctx context.Context, sessionID string, afterSeq uint64) ([]protocol.SessionEventParams, error)
}

// Tool call states reported by TurnToolCalls, besides the runner's own
// statuses (ok, error, denied, cancelled, preempted).
const (
	ToolCallRunning          = "running"           // started, no result yet
	ToolCallAwaitingApproval = "awaiting_approval" // waiting on an approval or takeover card
	ToolCallRejected         = "rejected"          // the user declined it
	ToolCallBlocked          = "blocked"           // a PreToolUse hook blocked it
)

// ToolCallRecord is one tool call of a turn, rebuilt from its tool_* events.
type ToolCallRecord struct {
	ToolCallID string          `json:"tool_call_id"`
	ToolName   string          `json:"tool_name"`
	Arguments  json.RawMessage `json:"arguments,omitempty"`
	// Status is the last known state: a runner status (ok, error, ...) or one of
	// the ToolCall* states.
	Status string `json:"status"`
	// Output is the tool output, the error, or the reason it was denied or blocked.
	Output      string `json:"output,omitempty"`
	ExitCode    *int   `json:"exit_code,omitempty"`
	UnifiedDiff string `json:"unified_diff,omitempty"`
	FilePath    string `json:"file_path,omitempty"`
	// ApprovalID is set when the call needed a confirmation.
	ApprovalID string `json:"approval_id,omitempty"`
	StartedMs  uint64 `json:"started_ms,omitempty"`
	FinishedMs uint64 `json:"finished_ms,omitempty"`
}

// TurnToolCalls lists the tool calls of one turn in the order they were first
// seen, for clients that show the turn's activity and fetch its details on
// demand. It reads the event log: calls the engine handles without tool_*
// events (todo updates, questions) are not included.
func TurnToolCalls(ctx context.Context, events EventLister, sessionID, turnID string) ([]ToolCallRecord, error) {
	evts, err := events.ListEventsSince(ctx, sessionID, 0)
	if err != nil {
		return nil, err
	}
	var order []string
	byID := map[string]*ToolCallRecord{}
	record := func(id string) *ToolCallRecord {
		r, ok := byID[id]
		if !ok {
			r = &ToolCallRecord{ToolCallID: id}
			byID[id] = r
			order = append(order, id)
		}
		return r
	}
	for _, evt := range evts {
		if evt.TurnID != turnID {
			continue
		}
		var p struct {
			ToolCallID  string          `json:"tool_call_id"`
			ToolName    string          `json:"tool_name"`
			Arguments   json.RawMessage `json:"arguments"`
			Status      string          `json:"status"`
			Output      string          `json:"output"`
			Error       string          `json:"error"`
			Reason      string          `json:"reason"`
			ExitCode    *int            `json:"exit_code"`
			UnifiedDiff string          `json:"unified_diff"`
			FilePath    string          `json:"file_path"`
			ApprovalID  string          `json:"approval_id"`
			Decision    string          `json:"decision"`
		}
		switch evt.Kind {
		case "tool_started", "tool_finished", "tool_denied", "hook_blocked", "approval_requested", "approval_resolved":
		default:
			continue
		}
		if json.Unmarshal(evt.Payload, &p) != nil || p.ToolCallID == "" {
			continue
		}
		r := record(p.ToolCallID)
		if p.ToolName != "" {
			r.ToolName = p.ToolName
		}
		if len(p.Arguments) > 0 && string(p.Arguments) != "null" {
			r.Arguments = p.Arguments
		}
		switch evt.Kind {
		case "approval_requested":
			r.Status, r.ApprovalID, r.Output = ToolCallAwaitingApproval, p.ApprovalID, p.Reason
		case "approval_resolved":
			if p.Decision == string(protocol.ApprovalDeny) {
				r.Status, r.FinishedMs = ToolCallRejected, evt.TimestampMs
			}
		case "tool_started":
			r.Status, r.Output, r.StartedMs = ToolCallRunning, "", evt.TimestampMs
		case "tool_finished":
			r.Status, r.FinishedMs = p.Status, evt.TimestampMs
			r.Output = firstSet(p.Output, p.Error)
			r.ExitCode, r.UnifiedDiff, r.FilePath = p.ExitCode, p.UnifiedDiff, p.FilePath
		case "tool_denied":
			r.Status, r.Output, r.FinishedMs = string(protocol.ToolStatusDenied), p.Reason, evt.TimestampMs
		case "hook_blocked":
			r.Status, r.Output, r.FinishedMs = ToolCallBlocked, p.Reason, evt.TimestampMs
		}
	}
	out := make([]ToolCallRecord, 0, len(order))
	for _, id := range order {
		out = append(out, *byID[id])
	}
	return out, nil
}

func firstSet(a, b string) string {
	if a != "" {
		return a
	}
	return b
}

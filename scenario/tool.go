package scenario

import (
	"context"
	"encoding/json"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
)

// Target says which computer a runner tool runs on.
type Target string

const (
	// TargetPrimary is the session's own sandboxed computer (SessionRef.PrimaryRunnerID).
	TargetPrimary Target = "primary"
	// TargetDevice is the user's own computer (Profile.Device.RunnerID).
	TargetDevice Target = "device"
)

// Tool is one tool offered to the model. The engine routes on Op, Target and
// Handler, never on the model-facing name:
//
//   - Op naming a runner operation: sent to the runner chosen by Target;
//   - Op naming an engine operation (todo.write, user.ask, agent.spawn, ...): run by
//     the engine itself;
//   - Handler set: a service tool, prepared and executed by the scenario.
type Tool struct {
	// Spec is what the model sees; its name and description are the scenario's choice.
	Spec llm.ToolSpec
	// Op is the canonical operation in the tool catalogue (e.g. "fs.read"); empty
	// for service tools outside the catalogue.
	Op string
	// Target is required for runner operations and must be empty otherwise.
	Target Target
	// Handler implements a service tool. Set exactly one of Op (runner or engine
	// operation) and Handler, except for catalogue operations whose executor is
	// "service", which name their Op and carry a Handler.
	Handler ToolHandler
	// Effect is the default effect of a service tool; Preflight.Effect overrides it
	// per call. Empty means external, so an undeclared tool fails closed.
	Effect protocol.ToolEffect
}

// ToolCall is one model tool call as seen by a ToolHandler.
type ToolCall struct {
	ID        string
	Name      string // model-facing name
	Arguments json.RawMessage
	Session   SessionRef
	TurnID    string
	// Tainted is set once the turn has ingested untrusted external content.
	Tainted bool
	// OriginPrompt is the prompt that started the turn (the user's message, or the
	// hidden prompt of a bootstrap or wakeup turn). It may be empty after the turn
	// was resumed from a checkpoint on another pod.
	OriginPrompt string
}

// ToolHandler implements a service tool.
type ToolHandler interface {
	// Prepare validates the call and reports its effect and the outbound preview
	// shown on an approval card. It must not have side effects.
	Prepare(ctx context.Context, call ToolCall) (Preflight, error)
	// Execute runs the call once it has passed the gate.
	Execute(ctx context.Context, call ToolCall) (ToolResult, error)
}

// DeniedError is returned by Prepare when policy refuses the call; the engine
// records it as a denial rather than a tool failure.
type DeniedError struct {
	Reason string
}

func (e *DeniedError) Error() string { return "Permission denied: " + e.Reason }

// Preflight is the result of ToolHandler.Prepare.
type Preflight struct {
	// Effect of this call; empty means Tool.Effect.
	Effect protocol.ToolEffect
	// Preview is the outbound content shown on the pending item.
	Preview any
	// GateKind of the pending item if confirmation is needed: "approval" by
	// default, "takeover" for a hand-over to the user.
	GateKind string
	// Reason shown on the pending item: the approval card, or the item that waits
	// on a Suspend returned by Execute.
	Reason string
	// AlwaysConfirm keeps the role's allow rules from waiving the confirmation of
	// an external call, e.g. opening a pull request.
	AlwaysConfirm bool
}

// ToolResult is what a service tool returns.
type ToolResult struct {
	Output  string
	IsError bool
	// Taint marks the turn as having ingested untrusted external content.
	Taint bool
	// EndTurn finishes the turn after this result is recorded.
	EndTurn bool
	// Quiet marks the turn as quiet: when it ends it raises no unread notification.
	// It does not end the turn by itself.
	Quiet bool
	// Suspend parks the turn until Engine.ResumeGate delivers the result.
	Suspend *Suspend
}

// Suspend parks a turn on an external result, e.g. a delegation to another Bot.
// The pending item carries the Reason and Preview of the call's Preflight.
type Suspend struct {
	// Kind of the pending item, e.g. "delegation".
	Kind string
	// Dispatch is called asynchronously after the checkpoint is persisted. If it
	// fails, the turn resumes with the error as the tool result.
	Dispatch func(ctx context.Context, gateID string) error
}

// HandlerFuncs adapts two functions to ToolHandler.
type HandlerFuncs struct {
	PrepareFunc func(ctx context.Context, call ToolCall) (Preflight, error)
	ExecuteFunc func(ctx context.Context, call ToolCall) (ToolResult, error)
}

func (h HandlerFuncs) Prepare(ctx context.Context, call ToolCall) (Preflight, error) {
	if h.PrepareFunc == nil {
		return Preflight{}, nil
	}
	return h.PrepareFunc(ctx, call)
}

func (h HandlerFuncs) Execute(ctx context.Context, call ToolCall) (ToolResult, error) {
	return h.ExecuteFunc(ctx, call)
}

package scenario

import (
	"context"

	"github.com/curu-labs/agent-core/llm"
)

// ModelResolver picks the fixed model for a session's main loop and compaction.
// The model never changes within a turn.
type ModelResolver interface {
	Main(ctx context.Context, s SessionRef) (llm.Provider, string, error)
	Compact(ctx context.Context, s SessionRef) (llm.Provider, string, error)
}

// Subagent difficulty hints the model may pass to agent.spawn.
const (
	DifficultyLight    = "light"
	DifficultyStandard = "standard"
	DifficultyHeavy    = "heavy"
)

// SubagentRouter picks a model once, when a subagent starts.
type SubagentRouter interface {
	Route(ctx context.Context, r SubagentRequest) (Route, error)
}

// SubagentRequest is what the router decides on.
type SubagentRequest struct {
	Session    SessionRef
	AgentType  string
	Difficulty string // one of the Difficulty* constants, or empty
	// ParentStuck is set when the stuck detector has flagged the parent turn.
	ParentStuck bool
}

// Route is the router's decision.
type Route struct {
	Provider llm.Provider
	Model    string
	Tier     string
	Reason   string
}

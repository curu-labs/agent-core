package scenario

import (
	"context"

	"github.com/curu-labs/agent-core/llm"
)

// ModelResolver picks the model for a session's main loop and for compaction.
// The engine asks once per turn (again when a turn resumes on another pod), so
// the model never changes within a turn. A nil provider means the engine's
// default provider; an empty model falls back to SessionRef.Model, then
// Engine Config.DefaultModel. An error fails the turn (Main) or compaction
// (Compact).
type ModelResolver interface {
	Main(ctx context.Context, s SessionRef) (llm.Provider, string, error)
	Compact(ctx context.Context, s SessionRef) (llm.Provider, string, error)
}

// Subagent difficulty hints the model may pass to agent.spawn; they match the
// catalogue tiers (llm.Model.Tier).
const (
	DifficultyLight    = "light"
	DifficultyStandard = "standard"
	DifficultyHeavy    = "heavy"
)

// ValidDifficulty reports whether d is one of the Difficulty* constants.
func ValidDifficulty(d string) bool {
	return d == DifficultyLight || d == DifficultyStandard || d == DifficultyHeavy
}

// SubagentRouter picks a subagent's model once, when it starts; the subagent
// keeps it to the end. A nil Route.Provider or empty Route.Model falls back to
// the parent turn's provider or model. An error fails the agent.spawn call, and
// the parent agent sees it as the tool result.
type SubagentRouter interface {
	Route(ctx context.Context, r SubagentRequest) (Route, error)
}

// SubagentRouterFunc adapts a function to SubagentRouter.
type SubagentRouterFunc func(ctx context.Context, r SubagentRequest) (Route, error)

func (f SubagentRouterFunc) Route(ctx context.Context, r SubagentRequest) (Route, error) {
	return f(ctx, r)
}

// SubagentRequest is what the router decides on.
type SubagentRequest struct {
	Session    SessionRef
	AgentType  string
	Difficulty string // one of the Difficulty* constants, or empty
	// ParentStuck is set when the stuck detector has flagged the parent turn.
	ParentStuck bool
	// ParentModel is the parent turn's model.
	ParentModel string
	// UserProvider is set when the parent runs on a provider the ModelResolver
	// supplied (e.g. the user's own key) rather than the engine's default one.
	UserProvider bool
}

// Route is the router's decision. Tier and Reason are reported with the
// subagent's usage.
type Route struct {
	Provider llm.Provider
	Model    string
	Tier     string
	Reason   string
}

// TierRouter routes subagents to models in an injected ModelCatalog by
// difficulty tier (light, standard, heavy). A stuck parent moves the subagent up
// one tier. A parent on a user's own provider keeps its model, since that
// provider may not serve the deployment's catalogue.
type TierRouter struct {
	Catalog *llm.ModelCatalog
	// DefaultDifficulty optionally chooses the baseline tier for an AgentType
	// when the model passes no difficulty hint (e.g. Explore -> light, others ->
	// standard). When nil, an unspecified difficulty defaults to DifficultyLight.
	DefaultDifficulty func(agentType string) string
}

// NewTierRouter constructs a TierRouter backed by catalog.
func NewTierRouter(catalog *llm.ModelCatalog) TierRouter {
	return TierRouter{Catalog: catalog}
}

func (tr TierRouter) Route(_ context.Context, r SubagentRequest) (Route, error) {
	if r.UserProvider {
		return Route{Reason: "parent runs on the user's own provider"}, nil
	}
	if tr.Catalog == nil {
		return Route{Reason: "inherited parent model"}, nil
	}
	tier, reason := r.Difficulty, "difficulty "+r.Difficulty
	if !ValidDifficulty(tier) {
		tier = DifficultyLight
		if tr.DefaultDifficulty != nil {
			if candidate := tr.DefaultDifficulty(r.AgentType); ValidDifficulty(candidate) {
				tier = candidate
			}
		}
		reason = "no difficulty given"
	}
	if r.ParentStuck {
		switch tier {
		case DifficultyLight:
			tier = DifficultyStandard
		case DifficultyStandard:
			tier = DifficultyHeavy
		}
		reason += ", raised for a stuck parent"
	}
	m, ok := tr.Catalog.ForTier(tier)
	if !ok {
		return Route{Reason: "no catalogue model for tier " + tier}, nil
	}
	return Route{Model: m.ID, Tier: tier, Reason: reason}, nil
}

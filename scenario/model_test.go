package scenario

import (
	"context"
	"testing"

	"github.com/curu-labs/agent-core/llm"
)

func TestTierRouter(t *testing.T) {
	// Without a catalogue, TierRouter cleanly falls back to inheriting the parent model.
	if r, err := (TierRouter{}).Route(context.Background(), SubagentRequest{Difficulty: DifficultyHeavy}); err != nil || r.Model != "" || r.Reason != "inherited parent model" {
		t.Fatalf("nil-catalogue TierRouter = %+v, %v", r, err)
	}

	cat := llm.NewModelCatalog(
		llm.Model{ID: "pool-light", Tier: DifficultyLight},
		llm.Model{ID: "pool-standard", Tier: DifficultyStandard},
		llm.Model{ID: "pool-heavy", Tier: DifficultyHeavy},
	)
	router := NewTierRouter(cat)

	cases := []struct {
		req        SubagentRequest
		model      string
		tier       string
		wantReason string
	}{
		{SubagentRequest{}, "pool-light", DifficultyLight, "no difficulty given"},
		{SubagentRequest{Difficulty: "extreme"}, "pool-light", DifficultyLight, "no difficulty given"},
		{SubagentRequest{Difficulty: DifficultyLight}, "pool-light", DifficultyLight, "difficulty light"},
		{SubagentRequest{Difficulty: DifficultyStandard}, "pool-standard", DifficultyStandard, "difficulty standard"},
		{SubagentRequest{Difficulty: DifficultyHeavy}, "pool-heavy", DifficultyHeavy, "difficulty heavy"},
		{SubagentRequest{ParentStuck: true}, "pool-standard", DifficultyStandard, "no difficulty given, raised for a stuck parent"},
		{SubagentRequest{Difficulty: DifficultyHeavy, ParentStuck: true}, "pool-heavy", DifficultyHeavy, "difficulty heavy, raised for a stuck parent"},
		{SubagentRequest{Difficulty: DifficultyHeavy, UserProvider: true, ParentModel: "my-model"}, "", "", "parent runs on the user's own provider"},
	}
	for _, tc := range cases {
		r, err := router.Route(context.Background(), tc.req)
		if err != nil || r.Provider != nil || r.Model != tc.model || r.Tier != tc.tier || r.Reason != tc.wantReason {
			t.Errorf("Route(%+v) = %+v, %v", tc.req, r, err)
		}
	}

	// Custom DefaultDifficulty by AgentType (Explore -> light, Plan -> standard).
	router.DefaultDifficulty = func(agentType string) string {
		if agentType == "Explore" {
			return DifficultyLight
		}
		return DifficultyStandard
	}
	if r, _ := router.Route(context.Background(), SubagentRequest{AgentType: "Plan"}); r.Model != "pool-standard" || r.Tier != DifficultyStandard {
		t.Fatalf("AgentType default difficulty failed: %+v", r)
	}
	if r, _ := router.Route(context.Background(), SubagentRequest{AgentType: "Explore"}); r.Model != "pool-light" || r.Tier != DifficultyLight {
		t.Fatalf("Explore default difficulty failed: %+v", r)
	}
}

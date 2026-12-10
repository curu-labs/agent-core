package scenario

import (
	"context"
	"testing"

	"github.com/curu-labs/agent-core/llm"
)

func TestTierRouter(t *testing.T) {
	cases := []struct {
		req        SubagentRequest
		model      string
		tier       string
		wantReason string
	}{
		{SubagentRequest{}, "claude-haiku-5.5", DifficultyLight, "no difficulty given"},
		{SubagentRequest{Difficulty: "extreme"}, "claude-haiku-5.5", DifficultyLight, "no difficulty given"},
		{SubagentRequest{Difficulty: DifficultyLight}, "claude-haiku-5.5", DifficultyLight, "difficulty light"},
		{SubagentRequest{Difficulty: DifficultyStandard}, "claude-sonnet-5.5", DifficultyStandard, "difficulty standard"},
		{SubagentRequest{Difficulty: DifficultyHeavy}, "claude-opus-5.5", DifficultyHeavy, "difficulty heavy"},
		{SubagentRequest{ParentStuck: true}, "claude-sonnet-5.5", DifficultyStandard, "no difficulty given, raised for a stuck parent"},
		{SubagentRequest{Difficulty: DifficultyHeavy, ParentStuck: true}, "claude-opus-5.5", DifficultyHeavy, "difficulty heavy, raised for a stuck parent"},
		{SubagentRequest{Difficulty: DifficultyHeavy, UserProvider: true, ParentModel: "my-model"}, "", "", "parent runs on the user's own provider"},
	}
	for _, tc := range cases {
		r, err := TierRouter{}.Route(context.Background(), tc.req)
		if err != nil || r.Provider != nil || r.Model != tc.model || r.Tier != tc.tier || r.Reason != tc.wantReason {
			t.Errorf("Route(%+v) = %+v, %v", tc.req, r, err)
		}
	}
	// The difficulty constants are the catalogue tiers.
	for _, d := range []string{DifficultyLight, DifficultyStandard, DifficultyHeavy} {
		if _, ok := llm.ModelForTier(d); !ok {
			t.Errorf("no catalogue model for difficulty %s", d)
		}
	}
}

package llm

import "strings"

// Model is one entry of the model catalogue: the Claude 5.5 models served by
// the platform gateway, with the metadata VCoder uses for them
// (VCoder packages/agent-core/src/providers/registry.ts, models/outputTokens.ts,
// models/cost.ts).
type Model struct {
	// ID is the gateway model ID sent in requests, e.g. "claude-haiku-5.5".
	ID   string
	Name string
	// Tier is the subagent difficulty the model serves: light, standard or heavy.
	Tier          string
	ContextWindow int
	// MaxOutputTokens is VCoder's starting output budget at medium effort.
	MaxOutputTokens int
	// Gateway list price in CNY per million tokens.
	InputPriceCNY, OutputPriceCNY float64
}

// DefaultModel is used when a session names no model, and serves the light tier.
const DefaultModel = "claude-haiku-5.5"

var models = []Model{
	{ID: "claude-haiku-5.5", Name: "Claude Haiku 5.5", Tier: "light", ContextWindow: 936_000, MaxOutputTokens: 32_000, InputPriceCNY: 0.68, OutputPriceCNY: 3.4},
	{ID: "claude-sonnet-5.5", Name: "Claude Sonnet 5.5", Tier: "standard", ContextWindow: 328_000, MaxOutputTokens: 128_000, InputPriceCNY: 13.6, OutputPriceCNY: 68},
	{ID: "claude-opus-5.5", Name: "Claude Opus 5.5", Tier: "heavy", ContextWindow: 328_000, MaxOutputTokens: 64_000, InputPriceCNY: 27.2, OutputPriceCNY: 136},
}

// Models returns the catalogue, lightest first.
func Models() []Model {
	return append([]Model(nil), models...)
}

// LookupModel finds a catalogue model by ID, ignoring case, a "[1m]"-style
// context suffix and dots versus dashes ("claude-haiku-5-5").
func LookupModel(id string) (Model, bool) {
	key := modelKey(id)
	for _, m := range models {
		if modelKey(m.ID) == key {
			return m, true
		}
	}
	return Model{}, false
}

// ModelForTier returns the catalogue model serving a subagent tier.
func ModelForTier(tier string) (Model, bool) {
	for _, m := range models {
		if m.Tier == tier {
			return m, true
		}
	}
	return Model{}, false
}

func modelKey(id string) string {
	id = strings.ToLower(strings.TrimSpace(id))
	if i := strings.IndexByte(id, '['); i >= 0 {
		id = id[:i]
	}
	return strings.ReplaceAll(id, ".", "-")
}

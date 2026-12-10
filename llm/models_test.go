package llm

import "testing"

func TestModelCatalogLookupTierAndHotReload(t *testing.T) {
	var nilCat *ModelCatalog
	if _, ok := nilCat.Lookup("gpt-4o"); ok {
		t.Fatal("nil catalogue must not match")
	}
	if _, ok := nilCat.ForTier("light"); ok {
		t.Fatal("nil catalogue must not resolve tier")
	}

	cat := NewModelCatalog(
		Model{ID: "qwen-turbo", Name: "Qwen Turbo", Tier: "light", ContextWindow: 131_072, MaxOutputTokens: 16_384},
		Model{ID: "deepseek-v3.2", Name: "DeepSeek V3.2", Tier: "standard", ContextWindow: 128_000, MaxOutputTokens: 32_768},
		Model{ID: "claude-opus-5.5", Name: "Claude Opus 5.5", Tier: "heavy", ContextWindow: 328_000, MaxOutputTokens: 64_000},
	)

	for _, id := range []string{"claude-opus-5.5", "Claude-Opus-5-5", "claude-opus-5.5[1m]"} {
		if m, ok := cat.Lookup(id); !ok || m.ID != "claude-opus-5.5" {
			t.Errorf("Lookup(%q) = %+v, %v", id, m, ok)
		}
	}
	if m, ok := cat.Lookup("deepseek-v3-2"); !ok || m.MaxOutputTokens != 32_768 {
		t.Errorf("Lookup(deepseek-v3-2) = %+v, %v", m, ok)
	}
	if _, ok := cat.Lookup("unregistered"); ok {
		t.Error("unexpected match for unregistered model")
	}

	if m, ok := cat.ForTier("standard"); !ok || m.ID != "deepseek-v3.2" {
		t.Errorf("ForTier(standard) = %+v, %v", m, ok)
	}

	cat.Register(Model{ID: "deepseek-v3-2", Name: "DeepSeek V3.2 Updated", Tier: "standard", ContextWindow: 256_000, MaxOutputTokens: 65_536})
	if got := len(cat.Models()); got != 3 {
		t.Fatalf("Register upsert should keep 3 entries, got %d", got)
	}
	if m, _ := cat.Lookup("deepseek-v3.2"); m.MaxOutputTokens != 65_536 {
		t.Fatalf("Register should update budget, got %+v", m)
	}

	cat.Replace(Model{ID: "gpt-5-mini", Tier: "light", MaxOutputTokens: 16_000})
	if got := len(cat.Models()); got != 1 {
		t.Fatalf("Replace should swap entries, got %d", got)
	}
	if _, ok := cat.Lookup("claude-opus-5.5"); ok {
		t.Fatal("old entry survived Replace")
	}
}

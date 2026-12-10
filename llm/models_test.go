package llm

import "testing"

func TestModelCatalogue(t *testing.T) {
	if m, ok := LookupModel(DefaultModel); !ok || m.Tier != "light" {
		t.Fatalf("default model %s = %+v, want the light tier", DefaultModel, m)
	}
	for _, id := range []string{"claude-opus-5.5", "Claude-Opus-5-5", "claude-opus-5.5[1m]"} {
		if m, ok := LookupModel(id); !ok || m.ID != "claude-opus-5.5" {
			t.Errorf("LookupModel(%q) = %+v %v", id, m, ok)
		}
	}
	if _, ok := LookupModel("kimi-k3"); ok {
		t.Error("kimi-k3 is not in the catalogue")
	}
	for tier, want := range map[string]string{"light": "claude-haiku-5.5", "standard": "claude-sonnet-5.5", "heavy": "claude-opus-5.5"} {
		if m, ok := ModelForTier(tier); !ok || m.ID != want {
			t.Errorf("ModelForTier(%s) = %+v", tier, m)
		}
	}
	all := Models()
	all[0].ID = "changed"
	if Models()[0].ID != DefaultModel {
		t.Error("Models returned the catalogue itself")
	}
}

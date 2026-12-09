package policy

import (
	"encoding/json"
	"testing"

	"github.com/curu-labs/agent-core/protocol"
)

func TestEffectGate(t *testing.T) {
	ext, sb, none := protocol.EffectExternal, protocol.EffectSandbox, protocol.EffectNone
	for _, tc := range []struct {
		name string
		in   EffectGateInput
		want Verdict
	}{
		{"read-only never asks", EffectGateInput{Effect: none, Tainted: true}, VerdictAllow},
		{"sandbox write in a sandbox", EffectGateInput{Effect: sb, Sandboxed: true, Tainted: true}, VerdictAllow},
		{"sandbox write on the user's machine", EffectGateInput{Effect: sb}, VerdictAsk},
		{"external asks", EffectGateInput{Effect: ext, Sandboxed: true}, VerdictAsk},
		{"allow rule waives external", EffectGateInput{Effect: ext, Sandboxed: true, AllowRuleMatched: true}, VerdictAllow},
		{"taint overrides the allow rule", EffectGateInput{Effect: ext, Sandboxed: true, AllowRuleMatched: true, Tainted: true}, VerdictAsk},
		{"unknown effect fails closed", EffectGateInput{Effect: "", Sandboxed: true}, VerdictAsk},
	} {
		if got := EffectGate(tc.in); got.Verdict != tc.want {
			t.Errorf("%s: %s want %s", tc.name, got.Verdict, tc.want)
		}
	}
}

// bash.exec is sandbox-effect unless the role's require_rules mark the command external.
func TestEffectGateWithCatalogBash(t *testing.T) {
	bash, _ := protocol.Tools().Lookup("Bash")
	rules := []string{`git\s+push`}
	gate := func(cmd string) Verdict {
		args, _ := json.Marshal(map[string]string{"command": cmd})
		return EffectGate(EffectGateInput{Effect: bash.EffectFor(args, rules), Sandboxed: true}).Verdict
	}
	if gate("go test ./...") != VerdictAllow {
		t.Error("plain command in a sandbox should not ask")
	}
	if gate("git push origin feature") != VerdictAsk {
		t.Error("require_rules match should ask")
	}
}

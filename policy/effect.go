package policy

import "github.com/curu-labs/agent-core/protocol"

// EffectGateInput is everything the effect-based approval rule looks at.
type EffectGateInput struct {
	// Effect of this concrete call (protocol.ToolContract.EffectFor, which already
	// escalates bash.exec to external when it matches the role's require_rules).
	Effect protocol.ToolEffect
	// Sandboxed is the runner's negotiated sandbox flag; a desktop runner works on
	// the user's own machine, so its sandbox-effect calls are confirmed too.
	Sandboxed bool
	// Tainted is set once the turn has ingested untrusted external content.
	Tainted bool
	// AllowRuleMatched is true when one of the role's allow_rules matches the call.
	AllowRuleMatched bool
}

// EffectGate is the agent-rpc approval rule (specs/agent-rpc/README.md):
//
//   - effect none never asks;
//   - effect sandbox asks only when the runner is not sandboxed;
//   - effect external always asks, and a role allow rule may waive that unless the
//     turn is tainted.
//
// Hard safety denials (Broker.Evaluate's destructive-command and protected-push
// checks) apply before this rule. In the v0.3 gate (docs/design/v0.3-engine.md §4)
// this is the whole rule for a session's primary (sandboxed) computer and for
// service tools; the user's own computer is a device connector governed by the
// user's device grant instead.
func EffectGate(in EffectGateInput) Evaluation {
	switch in.Effect {
	case protocol.EffectNone:
		return Evaluation{Verdict: VerdictAllow}
	case protocol.EffectSandbox:
		if in.Sandboxed {
			return Evaluation{Verdict: VerdictAllow}
		}
		return Evaluation{Verdict: VerdictAsk, Reason: "runner works directly on the user's machine (not sandboxed); changes require confirmation"}
	default: // external, or anything unknown: fail closed
		if in.AllowRuleMatched && !in.Tainted {
			return Evaluation{Verdict: VerdictAllow}
		}
		if in.Tainted {
			return Evaluation{Verdict: VerdictAsk, Reason: "turn ingested untrusted external content (tainted); actions outside the sandbox require confirmation"}
		}
		return Evaluation{Verdict: VerdictAsk, Reason: "action reaches outside the sandbox and requires confirmation"}
	}
}

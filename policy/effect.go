package policy

import "github.com/curu-labs/agent-core/protocol"

// EffectGateInput is everything the effect-based approval rule looks at.
type EffectGateInput struct {
	// Effect of this concrete call (protocol.ToolContract.EffectFor, which already
	// escalates bash.exec to external when it matches the role's require_rules).
	Effect protocol.ToolEffect
	// Sandboxed is the runner's negotiated sandbox flag. A session's primary
	// computer is a sandbox; a runner that reports otherwise has its
	// sandbox-effect calls confirmed.
	Sandboxed bool
	// Tainted is set once the turn has ingested untrusted external content.
	Tainted bool
	// AllowRuleMatched is true when one of the role's allow_rules matches the call.
	AllowRuleMatched bool
	// ConfirmSandboxWhenTainted also confirms sandbox-effect calls in a tainted
	// turn (scenario.Rules.ConfirmWhenTainted).
	ConfirmSandboxWhenTainted bool
}

// EffectGate is the agent-rpc approval rule (specs/agent-rpc/README.md):
//
//   - effect none never asks;
//   - effect sandbox asks only when the runner is not sandboxed, or in a tainted
//     turn when ConfirmSandboxWhenTainted is set;
//   - effect external always asks, and a role allow rule may waive that unless the
//     turn is tainted.
//
// It is the rule for a session's primary computer and for service tools; Gate
// applies hard blocks and plan mode before it.
func EffectGate(in EffectGateInput) Evaluation {
	switch in.Effect {
	case protocol.EffectNone:
		return Evaluation{Verdict: VerdictAllow}
	case protocol.EffectSandbox:
		if !in.Sandboxed {
			return Evaluation{Verdict: VerdictAsk, Reason: "runner works directly on the user's machine (not sandboxed); changes require confirmation"}
		}
		if in.Tainted && in.ConfirmSandboxWhenTainted {
			return Evaluation{Verdict: VerdictAsk, Reason: taintedReason}
		}
		return Evaluation{Verdict: VerdictAllow}
	default: // external, or anything unknown: fail closed
		if in.AllowRuleMatched && !in.Tainted {
			return Evaluation{Verdict: VerdictAllow}
		}
		if in.Tainted {
			return Evaluation{Verdict: VerdictAsk, Reason: taintedReason}
		}
		return Evaluation{Verdict: VerdictAsk, Reason: "action reaches outside the sandbox and requires confirmation"}
	}
}

const taintedReason = "Turn ingested external untrusted content (tainted); write/exec requires explicit confirmation"

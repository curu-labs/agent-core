package policy

import (
	"encoding/json"

	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
)

// GateInput is one tool call as Gate sees it.
type GateInput struct {
	// Name is the model-facing name; role and device rules match
	// "<Name> <arguments>".
	Name string
	// Op is the catalogue operation; empty for service and MCP tools.
	Op   string
	Args json.RawMessage
	// Effect, when set, replaces the catalogue effect: a service tool's
	// Preflight.Effect, or agent.spawn's (none for a read-only subagent). A call
	// with neither Op nor Effect (an MCP tool) is external.
	Effect protocol.ToolEffect
	// Reason explains why a call is external by itself (Preflight.Reason).
	Reason string
	// AlwaysConfirm stops allow rules from waiving the confirmation
	// (Preflight.AlwaysConfirm).
	AlwaysConfirm bool
	// Device is set when the call runs on the user's own computer.
	Device *scenario.Device
	// Unsandboxed is set when the primary computer this call runs on reported
	// sandboxed=false, so that its sandbox-effect calls are confirmed.
	Unsandboxed bool
	// Rules are the role's approval rules.
	Rules scenario.Rules
	// Plan is set in plan mode (and for read-only subagents).
	Plan bool
	// Tainted is set once the turn has ingested untrusted external content.
	Tainted bool
	// SavedRule reports whether the user answered an earlier confirmation of
	// ruleKey with "always allow" on the device.
	SavedRule func(ruleKey string) bool
}

const opPlanExit = "plan.exit"

// Gate decides a tool call (docs/design/v0.3-engine.md §4):
//
//  1. hard blocks (destructive commands, protected-branch pushes) deny anywhere;
//  2. plan.exit asks; in plan mode only effect-none calls run, the rest are denied;
//  3. on the user's device, DeviceGate decides by the grant and the category;
//  4. everywhere else (the primary computer, service and MCP tools), EffectGate
//     decides by the effect.
//
// A call matching one of the role's require_rules is external, and allow rules
// never waive it.
func Gate(in GateInput) Evaluation {
	if ev, blocked := hardBlock(in.Op, in.Args, in.Rules); blocked {
		return ev
	}
	haystack := in.Name + " " + string(in.Args)
	if denied, isDenied := in.Rules.Denies(haystack); isDenied {
		return Evaluation{Verdict: VerdictDeny, Reason: "blocked by scenario deny rule: " + denied}
	}
	if in.Op == opPlanExit {
		return Evaluation{Verdict: VerdictAsk, Reason: "implementation plan ready for user sign-off"}
	}

	c, inCatalog := protocol.Tools().Lookup(in.Op)
	inCatalog = inCatalog && in.Op != ""
	effect := in.Effect
	if effect == "" {
		effect = protocol.EffectExternal
		if inCatalog {
			effect = c.EffectFor(in.Args, in.Rules.RequireRules)
		}
	}
	required, isRequired := in.Rules.Requires(haystack)
	if !isRequired && inCatalog && c.EffectEscalation == protocol.EscalateRequireRules {
		required, isRequired = protocol.MatchRequireRule(in.Args, in.Rules.RequireRules)
	}
	var sensitive string
	var isSensitive bool
	if inCatalog && c.EffectEscalation == protocol.EscalateSensitivePaths {
		sensitive, isSensitive = protocol.SensitivePath(in.Args)
		if !isSensitive && len(in.Rules.SensitivePaths) > 0 {
			if p := filePathOf(in.Args); p != "" {
				if _, ok := protocol.MatchAnyPattern(in.Rules.SensitivePaths, p); ok {
					sensitive, isSensitive = p, true
				}
			}
		}
	}
	if isRequired || isSensitive {
		effect = protocol.EffectExternal
	}

	if in.Plan && effect != protocol.EffectNone {
		return Evaluation{Verdict: VerdictDeny, Reason: "plan mode forbids mutating or shell tool execution"}
	}

	var ev Evaluation
	if in.Device != nil {
		ev = gateDevice(in, c, effect, haystack)
	} else {
		allow := false
		if !isRequired && !in.AlwaysConfirm {
			_, allow = in.Rules.Allows(haystack)
		}
		ev = EffectGate(EffectGateInput{
			Effect:                    effect,
			Sandboxed:                 !in.Unsandboxed,
			Tainted:                   in.Tainted,
			AllowRuleMatched:          allow,
			ConfirmSandboxWhenTainted: in.Rules.ConfirmWhenTainted,
		})
		if ev.Verdict == VerdictAsk && !in.Tainted && effect == protocol.EffectExternal {
			ev.Reason = in.Name + " reaches outside the sandbox and requires confirmation"
			if in.Reason != "" {
				ev.Reason = in.Reason
			}
		}
	}
	if ev.Verdict == VerdictAsk {
		switch {
		case isRequired:
			ev.Reason = "Matched role approval rule: " + required
		case isSensitive:
			ev.Reason = "modifying sensitive configuration file requires confirmation: " + sensitive
		}
	}
	return ev
}

func gateDevice(in GateInput, c protocol.ToolContract, effect protocol.ToolEffect, haystack string) Evaluation {
	hard := effect == protocol.EffectExternal
	category := c.Category
	if category == "" {
		category = protocol.CategoryExec
	}
	key := ""
	if !hard && category != protocol.CategoryRead {
		key = deviceRuleKey(in.Op, in.Name, in.Args)
	}
	matched := false
	if !hard && !in.Tainted {
		_, matched = scenario.Rules{AllowRules: in.Device.AllowRules}.Allows(haystack)
		if !matched && key != "" && in.SavedRule != nil {
			matched = in.SavedRule(key)
		}
	}
	ev := DeviceGate(DeviceGateInput{
		Grant:       in.Device.Grant,
		Category:    category,
		Tainted:     in.Tainted,
		RuleMatched: matched,
		Hard:        hard,
	})
	if ev.Verdict == VerdictAsk && !in.Tainted {
		ev.RuleKey = key
	}
	if ev.Verdict == VerdictAsk && !hard && !in.Tainted && in.Op == "bash.exec" {
		ev.Reason = "shell command on the user's computer requires confirmation: " + truncateStr(commandOf(in.Args), 80)
	}
	return ev
}

// deviceRuleKey names the kind of action an "always allow" answer covers: a
// shell command family ("bash:git status") or an operation ("tool:Write").
func deviceRuleKey(op, name string, args json.RawMessage) string {
	if op == "bash.exec" {
		return "bash:" + extractCommandFamily(commandOf(args))
	}
	if op != "" {
		return "tool:" + ruleName(op)
	}
	return "tool:" + name
}

// DeviceGateInput is everything the device grant rule looks at.
type DeviceGateInput struct {
	Grant    scenario.DeviceGrant
	Category protocol.ToolCategory
	Tainted  bool
	// RuleMatched is true when one of the user's "always allow this kind of
	// action" rules for the device matches the call.
	RuleMatched bool
	// Hard is set for calls that always need confirmation on the device: writes to
	// sensitive paths and commands matching the role's require_rules.
	Hard bool
}

// DeviceGate is the rule for the user's own computer (docs/design/v0.3-engine.md
// §4.3):
//
//	grant   read   edit     exec
//	never   deny   deny     deny
//	ask     allow  confirm  confirm
//	edit    allow  allow    confirm
//	all     allow  allow    allow
//
// Hard calls are confirmed at every grant. In a tainted turn every edit and exec
// is confirmed and saved rules do not apply.
func DeviceGate(in DeviceGateInput) Evaluation {
	switch {
	case in.Grant == "" || in.Grant == scenario.GrantNever:
		return Evaluation{Verdict: VerdictDeny, Reason: "the user's computer is not granted for this session"}
	case in.Hard:
		return Evaluation{Verdict: VerdictAsk, Reason: "this action on the user's computer always requires confirmation"}
	case in.Category == protocol.CategoryRead:
		return Evaluation{Verdict: VerdictAllow}
	case in.Tainted:
		return Evaluation{Verdict: VerdictAsk, Reason: taintedReason}
	case in.RuleMatched:
		return Evaluation{Verdict: VerdictAllow}
	case in.Grant == scenario.GrantAll:
		return Evaluation{Verdict: VerdictAllow}
	case in.Grant == scenario.GrantEdit && in.Category == protocol.CategoryEdit:
		return Evaluation{Verdict: VerdictAllow}
	case in.Category == protocol.CategoryEdit:
		return Evaluation{Verdict: VerdictAsk, Reason: "file modification on the user's computer requires confirmation"}
	default:
		return Evaluation{Verdict: VerdictAsk, Reason: "running commands on the user's computer requires confirmation"}
	}
}

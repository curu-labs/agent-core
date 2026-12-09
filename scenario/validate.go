package scenario

import (
	"errors"
	"fmt"

	"github.com/curu-labs/agent-core/protocol"
)

// Validate checks a profile against the tool catalogue: model-facing names are
// unique, every Op is a catalogue operation, runner operations name a Target,
// engine operations carry neither Target nor Handler, service tools carry a
// Handler, and subagents never get device tools (read-only ones only get
// effect-none tools).
func (p *Profile) Validate() error {
	if p == nil {
		return errors.New("nil profile")
	}
	if p.SystemPrompt == nil {
		return fmt.Errorf("profile %q: SystemPrompt is required", p.Name)
	}
	if err := validateTools(p.Tools); err != nil {
		return fmt.Errorf("profile %q: %w", p.Name, err)
	}
	for typ, sa := range p.Subagents {
		if err := validateTools(sa.Tools); err != nil {
			return fmt.Errorf("profile %q subagent %q: %w", p.Name, typ, err)
		}
		for _, t := range sa.Tools {
			if t.Target == TargetDevice {
				return fmt.Errorf("profile %q subagent %q: %s targets the user's device; subagents run on the primary computer only", p.Name, typ, t.Spec.Name)
			}
			if sa.ReadOnly && ToolEffect(t) != protocol.EffectNone {
				return fmt.Errorf("profile %q subagent %q is read-only but offers %s", p.Name, typ, t.Spec.Name)
			}
		}
	}
	return nil
}

func validateTools(tools []Tool) error {
	seen := make(map[string]bool, len(tools))
	cat := protocol.Tools()
	for _, t := range tools {
		name := t.Spec.Name
		if name == "" {
			return errors.New("tool with empty name")
		}
		if seen[name] {
			return fmt.Errorf("duplicate tool name %q", name)
		}
		seen[name] = true
		if t.Op == "" {
			if t.Handler == nil {
				return fmt.Errorf("%s: a tool needs an Op or a Handler", name)
			}
			if t.Target != "" {
				return fmt.Errorf("%s: only runner operations have a Target", name)
			}
			continue
		}
		c, ok := cat.Lookup(t.Op)
		if !ok || c.Name != t.Op {
			return fmt.Errorf("%s: %q is not a canonical catalogue operation", name, t.Op)
		}
		switch c.Executor {
		case protocol.ExecutorRunner:
			if t.Target != TargetPrimary && t.Target != TargetDevice {
				return fmt.Errorf("%s: runner operation %s needs Target primary or device", name, t.Op)
			}
			if t.Handler != nil {
				return fmt.Errorf("%s: runner operation %s must not have a Handler", name, t.Op)
			}
		case protocol.ExecutorEngine:
			if t.Target != "" || t.Handler != nil {
				return fmt.Errorf("%s: engine operation %s takes neither Target nor Handler", name, t.Op)
			}
		case protocol.ExecutorService:
			if t.Handler == nil {
				return fmt.Errorf("%s: service operation %s needs a Handler", name, t.Op)
			}
			if t.Target != "" {
				return fmt.Errorf("%s: only runner operations have a Target", name)
			}
		}
	}
	return nil
}

// ToolEffect is the declared effect of a tool before per-call escalation: the
// catalogue effect for catalogue operations, Tool.Effect for service tools, and
// external when nothing is declared.
func ToolEffect(t Tool) protocol.ToolEffect {
	if t.Op != "" {
		if c, ok := protocol.Tools().Lookup(t.Op); ok {
			return c.Effect
		}
	}
	if t.Effect != "" {
		return t.Effect
	}
	return protocol.EffectExternal
}

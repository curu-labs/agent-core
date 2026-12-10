package loop

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/policy"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
)

// spawnEffect is the effect of an agent.spawn call: none for a read-only
// subagent, sandbox for one that may change the primary computer.
func spawnEffect(prof *scenario.Profile, args json.RawMessage) protocol.ToolEffect {
	var p struct {
		SubagentType string `json:"subagent_type"`
	}
	_ = json.Unmarshal(args, &p)
	if sa, ok := lookupSubagent(prof.Subagents, p.SubagentType); ok && sa.ReadOnly {
		return protocol.EffectNone
	}
	return protocol.EffectSandbox
}

// lookupSubagent finds an agent type by name, case-insensitively, and falls back
// to general-purpose.
func lookupSubagent(subagents map[string]scenario.Subagent, typ string) (scenario.Subagent, bool) {
	typ = strings.TrimSpace(typ)
	if sa, ok := subagents[typ]; ok {
		return sa, true
	}
	for k, sa := range subagents {
		if strings.EqualFold(k, typ) {
			return sa, true
		}
	}
	sa, ok := subagents["general-purpose"]
	return sa, ok
}

// runSubagentSync runs one of the profile's subagents in an isolated sidechain
// session on the parent's primary computer, offering only the subagent's tools.
func (e *Engine) runSubagentSync(ctx context.Context, prof *scenario.Profile, parentMeta session.SessionMeta, parentTurnID, parentCallID string, rawArgs json.RawMessage) session.ContentBlock {
	bg := context.Background()
	var args struct {
		SubagentType string `json:"subagent_type"`
		Description  string `json:"description"`
		Prompt       string `json:"prompt"`
		Difficulty   string `json:"difficulty"`
	}
	if err := json.Unmarshal(rawArgs, &args); err != nil || strings.TrimSpace(args.Prompt) == "" {
		return errBlock(parentCallID, "invalid Agent arguments: prompt is required")
	}

	def, ok := lookupSubagent(prof.Subagents, args.SubagentType)
	if !ok {
		return errBlock(parentCallID, fmt.Sprintf("subagent type %q is not available in this session", args.SubagentType))
	}
	route, err := e.routeSubagent(ctx, prof, parentMeta, parentTurnID, def.Type, args.Difficulty)
	if err != nil {
		return errBlock(parentCallID, err.Error())
	}
	subMode := parentMeta.PermissionMode
	if def.ReadOnly {
		subMode = protocol.PermissionModePlan
	}

	subCtx := tenant.WithPrincipal(ctx, tenant.Principal{OrgID: parentMeta.OrgID, UserID: parentMeta.UserID})
	subSess, err := e.store.CreateSession(subCtx, session.SessionMeta{
		OrgID:          parentMeta.OrgID,
		UserID:         parentMeta.UserID,
		RunnerID:       parentMeta.RunnerID,
		Model:          route.model.model,
		PermissionMode: subMode,
		SystemPrompt:   def.SystemPrompt,
		IsSidechain:    true,
	})
	if err != nil {
		return errBlock(parentCallID, "failed to create subagent session: "+err.Error())
	}

	started := map[string]any{
		"tool_call_id":     parentCallID,
		"subagent_session": subSess.SessionID,
		"subagent_type":    def.Type,
		"description":      args.Description,
		"model":            route.model.model,
	}
	if route.tier != "" {
		started["tier"] = route.tier
	}
	if route.reason != "" {
		started["reason"] = route.reason
	}
	_, _ = e.store.AppendEvent(bg, parentMeta.SessionID, parentTurnID, "subagent_started", started)

	_, _ = e.store.AppendEntry(bg, session.Entry{
		SessionID: subSess.SessionID,
		Role:      session.RoleUser,
		Blocks:    []session.ContentBlock{{Type: "text", Text: args.Prompt}},
	})

	allowedTools := toolSpecs(e.offeredTools(bg, def.Tools, parentMeta.RunnerID, nil))
	var finalReport string

	for step := 0; step < e.cfg.MaxSubagentSteps; step++ {
		if ctx.Err() != nil {
			return errBlock(parentCallID, "subagent cancelled")
		}
		subChain, err := e.store.ProjectActiveChain(bg, subSess.SessionID)
		if err != nil {
			return errBlock(parentCallID, err.Error())
		}
		res, err := e.streamModel(ctx, scenario.PurposeSubagent, route.model, llm.StreamRequest{
			SystemPrompt: def.SystemPrompt,
			Messages:     subChain,
			Tools:        allowedTools,
		}, llm.StreamCallbacks{}, func(r modelRetry) {
			e.modelRetryEvent(parentMeta.SessionID, parentTurnID, scenario.PurposeSubagent, r, 0)
		})
		if err != nil {
			return errBlock(parentCallID, "subagent "+err.Error())
		}

		e.limiter.RecordTokens(
			tenant.Principal{OrgID: parentMeta.OrgID, UserID: parentMeta.UserID},
			res.Usage.InputTokens+res.Usage.OutputTokens,
		)
		if prof.Lifecycle != nil {
			prof.Lifecycle.OnUsage(bg, scenario.UsageInfo{
				Session: e.sessionRef(parentMeta), TurnID: parentTurnID, Model: route.model.model,
				Purpose: scenario.PurposeSubagent, Tier: route.tier, Reason: route.reason, Usage: res.Usage,
			})
		}

		var aBlocks []session.ContentBlock
		if res.Text != "" {
			aBlocks = append(aBlocks, session.ContentBlock{Type: "text", Text: res.Text})
		}
		for i := range res.ToolCalls {
			if res.ToolCalls[i].ID == "" {
				res.ToolCalls[i].ID = "subcall_" + uuid.NewString()
			}
			tc := res.ToolCalls[i]
			aBlocks = append(aBlocks, session.ContentBlock{
				Type:       "tool_use",
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Input:      tc.Arguments,
			})
		}
		if len(aBlocks) > 0 {
			_, _ = e.store.AppendEntry(bg, session.Entry{
				SessionID: subSess.SessionID,
				Role:      session.RoleAssistant,
				Blocks:    aBlocks,
			})
		}

		if len(res.ToolCalls) == 0 {
			finalReport = res.Text
			break
		}

		var subResults []session.ContentBlock
		for _, tc := range res.ToolCalls {
			t, ok := lookupTool(def.Tools, tc.Name)
			if !ok || t.Handler != nil || t.Target != scenario.TargetPrimary {
				subResults = append(subResults, errBlock(tc.ID, "tool "+tc.Name+" is not available in "+def.Type+" subagent"))
				continue
			}
			ev := policy.Gate(policy.GateInput{
				Name:        tc.Name,
				Op:          t.Op,
				Args:        tc.Arguments,
				Rules:       prof.Rules,
				Plan:        def.ReadOnly || parentMeta.PermissionMode == protocol.PermissionModePlan,
				Tainted:     e.isTainted(parentMeta.SessionID),
				Unsandboxed: e.runnerUnsandboxed(bg, parentMeta.RunnerID),
			})
			switch ev.Verdict {
			case policy.VerdictDeny:
				subResults = append(subResults, errBlock(tc.ID, "Permission denied: "+ev.Reason))
				continue
			case policy.VerdictAsk:
				subResults = append(subResults, errBlock(tc.ID, "This step needs the user's confirmation ("+ev.Reason+"). Do not retry it here; report it so the main agent can run it."))
				continue
			}
			subResults = append(subResults, e.dispatchApprovedRunnerTool(ctx, subSess, parentTurnID, tc, parentMeta.RunnerID, t.Op))
		}
		_, _ = e.store.AppendEntry(bg, session.Entry{
			SessionID: subSess.SessionID,
			Role:      session.RoleUser,
			Blocks:    subResults,
		})
	}

	_, _ = e.store.AppendEvent(bg, parentMeta.SessionID, parentTurnID, "subagent_completed", map[string]any{
		"tool_call_id":     parentCallID,
		"subagent_session": subSess.SessionID,
		"subagent_type":    def.Type,
	})
	if strings.TrimSpace(finalReport) == "" {
		finalReport = "(subagent finished with empty report)"
	}
	return session.ContentBlock{
		Type:       "tool_result",
		ToolCallID: parentCallID,
		Content:    finalReport,
	}
}

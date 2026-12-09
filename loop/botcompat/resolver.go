package botcompat

import (
	"context"
	"encoding/json"
	"fmt"
	"strings"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/policy"
	"github.com/curu-labs/agent-core/profiles/coding"
	"github.com/curu-labs/agent-core/prompt"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
)

// Profile names reported for Bot sessions.
const (
	ProfileOffice = "office"
	ProfileSWE    = "swe"
)

// GateKindDelegation is the pending-item kind of a send_message delegation.
const GateKindDelegation = "delegation"

// TakeoverHandedBack is the tool result once the user hands the desktop back.
const TakeoverHandedBack = "User completed manual desktop operation and handed back control; you may take a fresh browser_snapshot and continue."

// Options configure the profiles the compat resolvers build.
type Options struct {
	// WebSearch returns the web search tool spec when a trusted backend is
	// configured, or nil.
	WebSearch func() *llm.ToolSpec
}

func (o Options) webSearch() *llm.ToolSpec {
	if o.WebSearch == nil {
		return nil
	}
	return o.WebSearch()
}

// CodingResolver gives every session the coding profile. It is the engine's
// default when no resolver is configured.
func CodingResolver(opts Options) scenario.ProfileResolver {
	return scenario.ProfileResolverFunc(func(context.Context, scenario.SessionRef) (*scenario.Profile, error) {
		return codingProfile(opts, nil), nil
	})
}

// codingProfile keeps the v0.2 behaviour of always offering the coding tools on
// the session's runner, even when it has none (the runner call then fails, as
// before). Step 3 separates the primary computer from the user's device.
func codingProfile(opts Options, extra []scenario.Tool) *scenario.Profile {
	return coding.Profile(coding.Options{HasPrimary: true, WebSearch: opts.webSearch(), Extra: extra})
}

// Resolver adapts v0.2 BotHooks to a ProfileResolver:
//
//   - sessions that are not a Bot's get the coding profile;
//   - office Bots get the office tools, prompt and compaction, plus the Bot's
//     service tools;
//   - SWE Bots get the coding profile plus the Bot's service tools.
//
// Bot tools are cut to the role's allowlist when the profile is built. Service
// tools apply the role's approval overlay in Prepare and report the result as
// their effect, so the engine does not apply Rules to them a second time.
func Resolver(h BotHooks, opts Options) scenario.ProfileResolver {
	return scenario.ProfileResolverFunc(func(ctx context.Context, s scenario.SessionRef) (*scenario.Profile, error) {
		prof, isBot := h.ResolveSessionBot(ctx, s.SessionID)
		if !isBot {
			p := codingProfile(opts, nil)
			p.Lifecycle = sessionLifecycle{h: h}
			return p, nil
		}
		return botProfile(ctx, h, opts, s, prof), nil
	})
}

func botProfile(ctx context.Context, h BotHooks, opts Options, s scenario.SessionRef, prof BotRuntimeProfile) *scenario.Profile {
	service := serviceTools(ctx, h, s, prof)
	var p *scenario.Profile
	if prof.EffectiveScenario() == ScenarioOffice {
		p = officeProfile(opts, prof, service)
	} else {
		p = codingProfile(opts, service)
		p.Name = ProfileSWE
		base := p.SystemPrompt
		p.SystemPrompt = func(pc scenario.PromptContext) string {
			pc.AppendSystemPrompt = withSection(pc.AppendSystemPrompt, prof.PromptSection)
			return base(pc)
		}
	}
	kept := p.Tools[:0:0]
	for _, t := range p.Tools {
		if IsToolPermittedForBot(t.Spec.Name, prof) {
			kept = append(kept, t)
		}
	}
	p.Tools = kept
	p.Rules = scenario.Rules{
		AllowRules:         prof.AllowRules,
		RequireRules:       prof.RequireRules,
		ConfirmWhenTainted: true,
	}
	p.Lifecycle = botLifecycle{sessionLifecycle: sessionLifecycle{h: h}, prof: prof}
	return p
}

func officeProfile(opts Options, prof BotRuntimeProfile, service []scenario.Tool) *scenario.Profile {
	explicitAllow := make(map[string]bool, len(prof.ToolsAllowlist))
	for _, name := range prof.ToolsAllowlist {
		explicitAllow[strings.TrimSpace(name)] = true
	}
	var tools []scenario.Tool
	for _, spec := range OfficeBotToolSpecs(explicitAllow) {
		c, ok := protocol.Tools().Lookup(spec.Name)
		if !ok {
			continue
		}
		t := scenario.Tool{Spec: spec, Op: c.Name}
		if c.Executor == protocol.ExecutorRunner {
			t.Target = scenario.TargetPrimary
		}
		tools = append(tools, t)
	}
	if ws := opts.webSearch(); ws != nil {
		tools = append(tools, scenario.Tool{Spec: *ws, Op: "web.search"})
	}
	tools = append(tools, service...)

	p := &scenario.Profile{
		Name:          ProfileOffice,
		CompactPrompt: GetOfficeCompactPrompt(""),
		Tools:         tools,
	}
	p.SystemPrompt = func(pc scenario.PromptContext) string {
		mode := protocol.PermissionModeDefault
		if pc.Plan {
			mode = protocol.PermissionModePlan
		}
		return BuildOfficeBotSystemPrompt(prompt.SystemPromptOptions{
			EnabledTools:       pc.EnabledTools,
			Snapshot:           pc.Snapshot,
			MCPInstructions:    pc.MCPInstructions,
			AppendSystemPrompt: withSection(pc.AppendSystemPrompt, prof.PromptSection),
			PermissionMode:     mode,
		})
	}
	// An office role that allowlists Agent keeps the coding subagents.
	if _, ok := p.Tool("Agent"); ok {
		p.Subagents = codingProfile(opts, nil).Subagents
	}
	return p
}

func withSection(appendSys, section string) string {
	if section == "" {
		return appendSys
	}
	return strings.TrimSpace(appendSys + "\n" + section)
}

// serviceTools wraps the Bot intrinsic tools and the tools ResolveBotCloudTools
// returns as service tools; the first spec of a name wins.
func serviceTools(ctx context.Context, h BotHooks, s scenario.SessionRef, prof BotRuntimeProfile) []scenario.Tool {
	specs := BotIntrinsicToolSpecs()
	specs = append(specs, h.ResolveBotCloudTools(ctx, principal(s), s.PrimaryRunnerID, prof)...)
	seen := make(map[string]bool, len(specs))
	out := make([]scenario.Tool, 0, len(specs))
	for _, spec := range specs {
		if spec.Name == "" || seen[spec.Name] {
			continue
		}
		seen[spec.Name] = true
		t := scenario.Tool{Spec: spec}
		switch spec.Name {
		case ToolMemorySave, ToolMemoryForget, ToolMemoryList, ToolMemoryRecall:
			t.Handler, t.Effect = memoryTool{h: h, prof: prof}, protocol.EffectNone
		case ToolWaitFor:
			t.Handler, t.Effect = waitTool{h: h}, protocol.EffectNone
		case ToolNoUpdate:
			t.Handler, t.Effect = noUpdateTool{}, protocol.EffectNone
		default:
			t.Handler = cloudTool{h: h, prof: prof}
		}
		out = append(out, t)
	}
	return out
}

func principal(s scenario.SessionRef) tenant.Principal {
	return tenant.Principal{OrgID: s.OrgID, UserID: s.UserID}
}

// noPrepare is embedded by tools that need no preflight.
type noPrepare struct{}

func (noPrepare) Prepare(context.Context, scenario.ToolCall) (scenario.Preflight, error) {
	return scenario.Preflight{}, nil
}

// memoryTool runs memory_save / memory_forget / memory_list / memory_recall,
// through ScopedMemoryHooks when the hooks implement it.
type memoryTool struct {
	noPrepare
	h    BotHooks
	prof BotRuntimeProfile
}

func (m memoryTool) Execute(ctx context.Context, call scenario.ToolCall) (scenario.ToolResult, error) {
	caller := principal(call.Session)
	if scoped, ok := m.h.(ScopedMemoryHooks); ok {
		out, err := scoped.ExecuteScopedMemoryTool(ctx, caller, call.Session.SessionID, call.TurnID, m.prof, call.Name, call.Arguments)
		if err != nil {
			return scenario.ToolResult{}, err
		}
		return scenario.ToolResult{Output: out}, nil
	}
	switch call.Name {
	case ToolMemorySave:
		var p struct {
			Content string `json:"content"`
		}
		if err := json.Unmarshal(call.Arguments, &p); err != nil {
			return scenario.ToolResult{}, fmt.Errorf("invalid memory_save arguments: %w", err)
		}
		memID, err := m.h.SaveMemory(ctx, caller, m.prof.BotID, p.Content)
		if err != nil {
			return scenario.ToolResult{}, err
		}
		return scenario.ToolResult{Output: fmt.Sprintf("Saved to long-term memory (%s).", memID)}, nil
	case ToolMemoryForget:
		var p struct {
			MemoryID string `json:"memory_id"`
			ID       string `json:"id"`
		}
		if err := json.Unmarshal(call.Arguments, &p); err != nil {
			return scenario.ToolResult{}, fmt.Errorf("invalid memory_forget arguments: %w", err)
		}
		mid := strings.TrimSpace(p.MemoryID)
		if mid == "" {
			mid = strings.TrimSpace(p.ID)
		}
		if err := m.h.ForgetMemory(ctx, caller, m.prof.BotID, mid); err != nil {
			return scenario.ToolResult{}, err
		}
		return scenario.ToolResult{Output: fmt.Sprintf("Forgot memory %s.", mid)}, nil
	}
	return scenario.ToolResult{}, fmt.Errorf("%s is unavailable", call.Name)
}

// waitTool registers a wakeup through the v0.2 RegisterWakeup hook.
type waitTool struct {
	noPrepare
	h BotHooks
}

func (w waitTool) Execute(ctx context.Context, call scenario.ToolCall) (scenario.ToolResult, error) {
	var p struct {
		Event     string `json:"event"`
		ProcessID string `json:"process_id"`
		Minutes   int    `json:"minutes"`
		Note      string `json:"note"`
	}
	if err := json.Unmarshal(call.Arguments, &p); err != nil {
		return scenario.ToolResult{}, fmt.Errorf("invalid wait_for arguments: %w", err)
	}
	wakeID, err := w.h.RegisterWakeup(ctx, call.Session.SessionID, p.Event, p.ProcessID, p.Minutes, p.Note, call.OriginPrompt)
	if err != nil {
		return scenario.ToolResult{}, err
	}
	return scenario.ToolResult{Output: fmt.Sprintf("Wakeup %s registered (%s, %d min). Conclude your current response now; you will be woken up automatically.", wakeID, p.Event, p.Minutes)}, nil
}

// noUpdateTool marks the turn quiet.
type noUpdateTool struct{ noPrepare }

func (noUpdateTool) Execute(context.Context, scenario.ToolCall) (scenario.ToolResult, error) {
	return scenario.ToolResult{
		Output: "Marked current turn as quiet (no_update); unread badge will stay suppressed.",
		Quiet:  true,
	}, nil
}

// cloudTool runs a Bot service tool through PrepareBotCloudTool and
// ExecuteBotCloudTool.
//
// Prepare folds the v0.2 verdict and the role overlay into the effect it
// reports: none = runs, read-only; sandbox = runs, but not in plan mode;
// external = needs confirmation. policy.Gate replaces this in step 3.
type cloudTool struct {
	h    BotHooks
	prof BotRuntimeProfile
}

func (c cloudTool) Prepare(ctx context.Context, call scenario.ToolCall) (scenario.Preflight, error) {
	handled, verdict, reason, preview, err := c.h.PrepareBotCloudTool(
		ctx, principal(call.Session), call.Session.SessionID, call.TurnID, call.Session.PrimaryRunnerID,
		c.prof, call.Name, call.Arguments,
	)
	if handled && err != nil {
		return scenario.Preflight{}, err
	}
	if !handled {
		// v0.2 sent service tools the hooks did not claim through the broker's
		// default rule, which asks.
		verdict, reason, preview = policy.VerdictAsk, "tool execution requires confirmation: "+call.Name, nil
	}

	// A delegation never asks the user: it parks the turn until the colleague
	// replies (Execute returns Suspend).
	if call.Name == ToolSendMessage {
		if verdict == policy.VerdictDeny {
			return scenario.Preflight{}, &scenario.DeniedError{Reason: reason}
		}
		return scenario.Preflight{Effect: protocol.EffectSandbox, Reason: reason, Preview: preview}, nil
	}

	eval := ApplyBotApprovalOverlay(policy.Evaluation{Verdict: verdict, Reason: reason}, c.prof, call.Name, call.Arguments, call.Tainted)
	switch eval.Verdict {
	case policy.VerdictDeny:
		return scenario.Preflight{}, &scenario.DeniedError{Reason: eval.Reason}
	case policy.VerdictAsk:
		pf := scenario.Preflight{Effect: protocol.EffectExternal, Reason: eval.Reason, Preview: preview}
		if call.Name == ToolRequestTakeover {
			pf.GateKind = "takeover"
		}
		return pf, nil
	}
	effect := protocol.EffectSandbox
	if policy.IsReadOnlyTool(call.Name) {
		effect = protocol.EffectNone
	}
	return scenario.Preflight{Effect: effect, Preview: preview}, nil
}

func (c cloudTool) Execute(ctx context.Context, call scenario.ToolCall) (scenario.ToolResult, error) {
	caller := principal(call.Session)
	switch call.Name {
	case ToolSendMessage:
		sessionID, turnID, args := call.Session.SessionID, call.TurnID, call.Arguments
		return scenario.ToolResult{Suspend: &scenario.Suspend{
			Kind: GateKindDelegation,
			Dispatch: func(ctx context.Context, gateID string) error {
				return c.h.DispatchCheckpointedDelegation(ctx, caller, sessionID, turnID, gateID, c.prof, args)
			},
		}}, nil
	case ToolRequestTakeover:
		// Only reached once the user has handed the desktop back.
		return scenario.ToolResult{Output: TakeoverHandedBack}, nil
	}
	out, isErr, taint, conclude, err := c.h.ExecuteBotCloudTool(
		ctx, caller, call.Session.SessionID, call.TurnID, call.Session.PrimaryRunnerID,
		c.prof, call.Name, call.Arguments,
	)
	return scenario.ToolResult{Output: out, IsError: isErr, Taint: taint, EndTurn: conclude}, err
}

// sessionLifecycle is what v0.2 ran for every session once BotHooks were set:
// wake the runner, and report how the turn ended.
type sessionLifecycle struct {
	scenario.NopLifecycle
	h BotHooks
}

func (l sessionLifecycle) BeforeTurn(ctx context.Context, t scenario.TurnInfo) error {
	if t.Session.PrimaryRunnerID == "" {
		return nil
	}
	return l.h.EnsureRunnerAwake(ctx, t.Session.SessionID, t.TurnID, t.Session.PrimaryRunnerID)
}

func (l sessionLifecycle) OnTurnEnd(ctx context.Context, t scenario.TurnEnd) {
	switch t.Status {
	case session.TurnCompleted:
		l.h.MarkBotTurnFinished(ctx, t.Session.SessionID, t.Seq, t.Quiet)
	case session.TurnFailed, session.TurnCancelled:
		l.h.OnBotTurnTerminated(ctx, t.Session.SessionID, t.TurnID, t.Status)
	}
}

// botLifecycle adds the Bot-only hooks: daily budget, usage and pending-item
// notifications.
type botLifecycle struct {
	sessionLifecycle
	prof BotRuntimeProfile
}

func (l botLifecycle) BeforeTurn(ctx context.Context, t scenario.TurnInfo) error {
	if err := l.sessionLifecycle.BeforeTurn(ctx, t); err != nil {
		return err
	}
	return l.h.CheckBotDailyBudget(ctx, t.Session.SessionID)
}

func (l botLifecycle) OnUsage(ctx context.Context, u scenario.UsageInfo) {
	l.h.RecordBotUsage(ctx, u.Session.SessionID, u.Model, u.Usage)
}

// OnGate forwards approvals, takeovers and questions; v0.2 raised no
// notification for a delegation.
func (l botLifecycle) OnGate(ctx context.Context, g scenario.GateInfo) {
	reason := g.Reason
	switch g.Kind {
	case "approval", "takeover":
	case "question":
		if reason == "" {
			reason = "需要你回答确认问题"
		}
	default:
		return
	}
	l.h.OnGateCreated(ctx, principal(g.Session), g.Session.SessionID, g.GateID, g.Kind, l.prof.Name, g.ToolName, reason, g.Arguments)
}

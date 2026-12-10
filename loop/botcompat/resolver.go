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
	// RunnerSandboxed reports whether an online runner is a sandbox; ok is false
	// when the runner is unknown (offline).
	RunnerSandboxed func(ctx context.Context, runnerID string) (sandboxed, ok bool)
	// PermissionMode returns a session's v0.2 permission mode.
	PermissionMode func(ctx context.Context, sessionID string) protocol.PermissionMode
}

func (o Options) webSearch() *llm.ToolSpec {
	if o.WebSearch == nil {
		return nil
	}
	return o.WebSearch()
}

// desktopDevice interprets a v0.2 session bound to a desktop runner
// (sandboxed=false) as a session without a primary computer whose tools run on
// the user's device, granted by the session's permission mode (see GrantForMode).
// It returns nil for a sandbox or a runner that is not online: a cloud VM that
// sleeps is woken only after the profile is resolved, and the engine still
// confirms sandbox-effect calls on a primary runner that turns out not to be a
// sandbox.
func (o Options) desktopDevice(ctx context.Context, s scenario.SessionRef) *scenario.Device {
	if s.PrimaryRunnerID == "" || o.RunnerSandboxed == nil {
		return nil
	}
	if sandboxed, ok := o.RunnerSandboxed(ctx, s.PrimaryRunnerID); !ok || sandboxed {
		return nil
	}
	mode := protocol.PermissionModeDefault
	if o.PermissionMode != nil {
		mode = o.PermissionMode(ctx, s.SessionID)
	}
	return &scenario.Device{RunnerID: s.PrimaryRunnerID, Grant: GrantForMode(mode)}
}

// GrantForMode converts a v0.2 session permission mode into a device grant:
// default → ask, auto_edit → edit, bypass → all. Plan mode keeps asking; it
// only allows reads anyway.
func GrantForMode(mode protocol.PermissionMode) scenario.DeviceGrant {
	switch mode {
	case protocol.PermissionModeAutoEdit:
		return scenario.GrantEdit
	case protocol.PermissionModeBypass:
		return scenario.GrantAll
	}
	return scenario.GrantAsk
}

// CodingResolver gives every session the coding profile. It is the engine's
// default when no resolver is configured.
func CodingResolver(opts Options) scenario.ProfileResolver {
	return scenario.ProfileResolverFunc(func(ctx context.Context, s scenario.SessionRef) (*scenario.Profile, error) {
		return codingProfile(opts, opts.desktopDevice(ctx, s), nil), nil
	})
}

// codingProfile offers the coding tools on the session's runner: its primary
// computer, or the user's device when the runner is a desktop one. A session
// without a runner keeps the v0.2 behaviour of being offered the primary tools
// (calls then fail).
func codingProfile(opts Options, device *scenario.Device, extra []scenario.Tool) *scenario.Profile {
	if device != nil {
		return coding.Profile(coding.Options{Device: device, WebSearch: opts.webSearch(), Extra: extra})
	}
	return coding.Profile(coding.Options{HasPrimary: true, WebSearch: opts.webSearch(), Extra: extra})
}

// onDevice moves a profile built for a primary computer onto the user's device:
// its runner tools target the device under the same names, and it loses its
// subagents, which only ever run on a primary computer.
func onDevice(p *scenario.Profile, d *scenario.Device) *scenario.Profile {
	tools := make([]scenario.Tool, 0, len(p.Tools))
	for _, t := range p.Tools {
		if t.Op == "agent.spawn" && t.Handler == nil {
			continue
		}
		if t.Target == scenario.TargetPrimary {
			t.Target = scenario.TargetDevice
		}
		tools = append(tools, t)
	}
	p.Tools, p.Subagents, p.Device = tools, nil, d
	return p
}

// Resolver adapts v0.2 BotHooks to a ProfileResolver:
//
//   - sessions that are not a Bot's get the coding profile;
//   - office Bots get the office tools, prompt and compaction, plus the Bot's
//     service tools;
//   - SWE Bots get the coding profile plus the Bot's service tools.
//
// Bot tools are cut to the role's allowlist when the profile is built, and the
// role's approval rules become the profile's Rules. A session on a desktop
// runner works on the user's device (see Options.desktopDevice).
func Resolver(h BotHooks, opts Options) scenario.ProfileResolver {
	var models scenario.ModelResolver
	if up, ok := h.(UserProviderResolver); ok {
		models = UserModels(up)
	}
	return scenario.ProfileResolverFunc(func(ctx context.Context, s scenario.SessionRef) (*scenario.Profile, error) {
		device := opts.desktopDevice(ctx, s)
		prof, isBot := h.ResolveSessionBot(ctx, s.SessionID)
		var p *scenario.Profile
		if isBot {
			p = botProfile(ctx, h, opts, s, prof, device)
		} else {
			p = codingProfile(opts, device, nil)
			p.Lifecycle = sessionLifecycle{h: h}
		}
		p.Models = models
		return p, nil
	})
}

// UserModels adapts a v0.2 UserProviderResolver: the user's own provider when
// they configured one, and their default model when the session names none.
// Compaction uses the same model.
func UserModels(up UserProviderResolver) scenario.ModelResolver { return userModels{up} }

type userModels struct{ up UserProviderResolver }

func (m userModels) Main(ctx context.Context, s scenario.SessionRef) (llm.Provider, string, error) {
	p, def := m.up.ResolveUserProvider(ctx, principal(s))
	if strings.TrimSpace(s.Model) != "" {
		return p, s.Model, nil
	}
	return p, strings.TrimSpace(def), nil
}

func (m userModels) Compact(ctx context.Context, s scenario.SessionRef) (llm.Provider, string, error) {
	return m.Main(ctx, s)
}

func botProfile(ctx context.Context, h BotHooks, opts Options, s scenario.SessionRef, prof BotRuntimeProfile, device *scenario.Device) *scenario.Profile {
	service := serviceTools(ctx, h, s, prof)
	var p *scenario.Profile
	if prof.EffectiveScenario() == ScenarioOffice {
		p = officeProfile(opts, prof, service)
		if device != nil {
			p = onDevice(p, device)
		}
	} else {
		p = codingProfile(opts, device, service)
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
	if p.Device != nil {
		// v0.2 let a role's allow rules waive confirmations on the desktop too.
		p.Device.AllowRules = append(p.Device.AllowRules, prof.AllowRules...)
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
		p.Subagents = codingProfile(opts, nil, nil).Subagents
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
// Prepare turns the v0.2 verdict into the effect policy.Gate decides on: allow
// runs (none for read-only tools, sandbox otherwise, which a tainted turn
// confirms), ask is external (the role's allow rules may waive it, except for
// alwaysConfirm tools), deny is refused.
type cloudTool struct {
	h    BotHooks
	prof BotRuntimeProfile
}

// readOnlyCloudTools never change anything, so they run in tainted turns and in
// plan mode.
var readOnlyCloudTools = map[string]bool{
	ToolRepoList: true, ToolPRList: true, ToolPRFetch: true,
	ToolSkillList: true, ToolSkillLoad: true, ToolCoderWorkspacesList: true, ToolVCoderTaskStatus: true,
}

// alwaysConfirm are the tools whose confirmation the role's allow rules never
// waive.
var alwaysConfirm = map[string]bool{
	ToolSWEProposePR: true, ToolPRComment: true, ToolRequestTakeover: true, ToolScheduleCreate: true,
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

	switch {
	case verdict == policy.VerdictDeny:
		return scenario.Preflight{}, &scenario.DeniedError{Reason: reason}
	case call.Name == ToolSendMessage:
		// A delegation never asks the user, even in a tainted turn: it parks the
		// turn until the colleague replies (Execute returns Suspend).
		return scenario.Preflight{Effect: protocol.EffectNone, Reason: reason, Preview: preview}, nil
	case verdict == policy.VerdictAsk:
		pf := scenario.Preflight{Effect: protocol.EffectExternal, Reason: reason, Preview: preview, AlwaysConfirm: alwaysConfirm[call.Name]}
		if call.Name == ToolRequestTakeover {
			pf.GateKind = "takeover"
		}
		return pf, nil
	case readOnlyCloudTools[call.Name]:
		return scenario.Preflight{Effect: protocol.EffectNone, Preview: preview}, nil
	}
	return scenario.Preflight{Effect: protocol.EffectSandbox, Preview: preview}, nil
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

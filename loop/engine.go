package loop

import (
	"context"
	"crypto/sha256"
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
	"sync"
	"time"

	"github.com/curu-labs/agent-core/ecosystem"
	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/loop/botcompat"
	"github.com/curu-labs/agent-core/policy"
	"github.com/curu-labs/agent-core/prompt"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/queue"
	"github.com/curu-labs/agent-core/runner"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
)

// Engine operations, the catalogue operations the engine runs itself.
const (
	opTodoWrite  = "todo.write"
	opPlanEnter  = "plan.enter"
	opPlanExit   = "plan.exit"
	opUserAsk    = "user.ask"
	opAgentSpawn = "agent.spawn"
	opWebSearch  = "web.search"
	opWaitFor    = "wait.for"
)

// Pending-item kinds the engine resolves itself; any other kind waits on ResumeGate.
const (
	gateApproval = "approval"
	gateTakeover = "takeover"
	gateQuestion = "question"
)

func isUserGate(kind string) bool {
	return kind == gateApproval || kind == gateTakeover || kind == gateQuestion
}

func gateIDFor(kind string) string {
	switch kind {
	case gateApproval:
		return "appr_" + uuid.NewString()
	case gateTakeover:
		return "take_" + uuid.NewString()
	case gateQuestion:
		return "q_" + uuid.NewString()
	}
	return "gate_" + uuid.NewString()
}

type RunnerClient interface {
	WorkspaceSnapshot(ctx context.Context, runnerID string, params protocol.WorkspaceSnapshotParams) (protocol.WorkspaceSnapshotResult, error)
	ExecuteTool(ctx context.Context, runnerID string, params protocol.ToolExecuteParams, onStream runner.StreamCallback) (protocol.ToolExecuteResult, error)
}

// RunnerInfoProvider is implemented by *runner.Hub. When the RunnerClient provides
// it, the engine hides tools the session's runner did not advertise.
type RunnerInfoProvider interface {
	RunnerInfo(ctx context.Context, runnerID string) (runner.RunnerInfo, bool)
}

// offeredTools drops runner tools whose target runner lacks the capability, and
// device tools when there is no usable device. Without runner information
// (offline, or a client without RunnerInfoProvider) runner tools are kept and the
// hub reports unsupported tools at call time.
func (e *Engine) offeredTools(ctx context.Context, tools []scenario.Tool, primaryRunnerID string, device *scenario.Device) []scenario.Tool {
	ip, _ := e.runners.(RunnerInfoProvider)
	type caps struct {
		list  []string
		known bool
	}
	byRunner := map[string]caps{}
	capsOf := func(runnerID string) caps {
		if c, ok := byRunner[runnerID]; ok {
			return c
		}
		var c caps
		if ip != nil && runnerID != "" {
			if info, ok := ip.RunnerInfo(ctx, runnerID); ok {
				c = caps{list: info.Capabilities, known: true}
			}
		}
		byRunner[runnerID] = c
		return c
	}
	catalog := protocol.Tools()
	out := make([]scenario.Tool, 0, len(tools))
	for _, t := range tools {
		if t.Op != "" && t.Target != "" {
			runnerID := primaryRunnerID
			if t.Target == scenario.TargetDevice {
				if !device.Usable() {
					continue
				}
				runnerID = device.RunnerID
			}
			if c := capsOf(runnerID); c.known && !catalog.Supports(t.Op, c.list) {
				continue
			}
		}
		out = append(out, t)
	}
	return out
}

// lookupTool finds the tool a model call names. A call may also use the canonical
// or legacy catalogue name of an operation ("fs.read", "bash.exec"); it then runs
// as the profile's tool for that operation on the primary computer, or on the
// user's device when the session has no primary computer.
func lookupTool(tools []scenario.Tool, name string) (scenario.Tool, bool) {
	for _, t := range tools {
		if t.Spec.Name == name {
			return t, true
		}
	}
	c, ok := protocol.Tools().Lookup(name)
	if !ok || (name != c.Name && name != c.LegacyName) {
		return scenario.Tool{}, false
	}
	var onDevice *scenario.Tool
	for i, t := range tools {
		if t.Op != c.Name || t.Handler != nil {
			continue
		}
		if t.Target != scenario.TargetDevice {
			return t, true
		}
		if onDevice == nil {
			onDevice = &tools[i]
		}
	}
	if onDevice != nil {
		return *onDevice, true
	}
	return scenario.Tool{}, false
}

func toolSpecs(tools []scenario.Tool) []llm.ToolSpec {
	out := make([]llm.ToolSpec, 0, len(tools))
	for _, t := range tools {
		out = append(out, t.Spec)
	}
	return out
}

type sessionRuntime struct {
	mu            sync.Mutex
	running       bool
	activeTurnID  string
	originPrompt  string
	quietTurn     bool
	concludeTurn  bool
	taintedTurn   bool
	cancelTurn    context.CancelFunc
	cancelStream  context.CancelCauseFunc
	cancelTool    context.CancelCauseFunc
	snapshotCache *protocol.WorkspaceSnapshotResult
	// profile is the session's profile resolved for profileTurnID, under the
	// permission mode profileMode.
	profile       *scenario.Profile
	profileRef    scenario.SessionRef
	profileTurnID string
	profileMode   protocol.PermissionMode
	// models are the turn's main and compaction models, fixed for the turn.
	models turnModels
	// stuckTurnID is the turn the stuck detector last warned about.
	stuckTurnID string
	// activity reports what the agent is doing; waitingEvent is set when the
	// turn registered a wait.for, so that it ends waiting rather than idle.
	activity     *activityTracker
	waitingEvent bool
}

type Config struct {
	MaxIterations       int
	MaxSubagentSteps    int
	AutoCompactTokenCap int
	MaxCompactFailures  int
	MaxToolResultChars  int
	Limiter             *tenant.Limiter
	MCP                 *ecosystem.McpManager
	WebSearch           *ecosystem.WebSearchManager
	Hooks               *ecosystem.HookRegistry
	Audit               *ecosystem.AuditSink
	// Profiles decides each session's scenario. When nil, Bots is adapted through
	// loop/botcompat, and without Bots every session gets the coding profile.
	Profiles scenario.ProfileResolver
	// Deprecated: set Profiles instead.
	Bots BotHooks
}

const DefaultMaxCompactFailures = 3

// Engine drives multi-tenant, checkpoint-resumable Cloud Agent Turns across stateless worker pods.
type Engine struct {
	store    session.Store
	runners  RunnerClient
	policy   *policy.Broker
	provider llm.Provider
	limiter  *tenant.Limiter
	cfg      Config

	mu           sync.Mutex
	profiles     scenario.ProfileResolver
	sessions     map[string]*sessionRuntime
	compactFails map[string]int
	// modelRetryDelays are the waits before each repeat of a failed model call.
	modelRetryDelays []time.Duration
}

func NewEngine(store session.Store, runners RunnerClient, broker *policy.Broker, provider llm.Provider, cfg Config) *Engine {
	if cfg.MaxIterations <= 0 {
		cfg.MaxIterations = 25
	}
	if cfg.MaxSubagentSteps <= 0 {
		cfg.MaxSubagentSteps = 12
	}
	if cfg.AutoCompactTokenCap <= 0 {
		cfg.AutoCompactTokenCap = 120_000
	}
	if cfg.MaxCompactFailures <= 0 {
		cfg.MaxCompactFailures = DefaultMaxCompactFailures
	}
	if cfg.MaxToolResultChars <= 0 {
		cfg.MaxToolResultChars = 32_000
	}
	lim := cfg.Limiter
	if lim == nil {
		lim = tenant.NewLimiter(tenant.QuotaConfig{})
	}
	e := &Engine{
		store:        store,
		runners:      runners,
		policy:       broker,
		provider:     provider,
		limiter:      lim,
		cfg:          cfg,
		sessions:     make(map[string]*sessionRuntime),
		compactFails: make(map[string]int),

		modelRetryDelays: defaultModelRetryDelays,
	}
	switch {
	case cfg.Profiles != nil:
		e.profiles = cfg.Profiles
	case cfg.Bots != nil:
		e.profiles = botcompat.Resolver(cfg.Bots, e.compatOptions())
	default:
		e.profiles = botcompat.CodingResolver(e.compatOptions())
	}
	return e
}

// SetProfiles sets the resolver that decides each session's scenario; nil
// restores the coding profile for every session.
func (e *Engine) SetProfiles(r scenario.ProfileResolver) {
	if r == nil {
		r = botcompat.CodingResolver(e.compatOptions())
	}
	e.mu.Lock()
	e.profiles = r
	e.mu.Unlock()
}

// SetBotHooks is SetProfiles(botcompat.Resolver(h, ...)); a hooks value that
// implements UserProviderResolver also picks each user's model provider.
//
// Deprecated: implement scenario.ProfileResolver and call SetProfiles.
func (e *Engine) SetBotHooks(h BotHooks) {
	var r scenario.ProfileResolver
	if h != nil {
		r = botcompat.Resolver(h, e.compatOptions())
	}
	e.SetProfiles(r)
}

// compatOptions let the built-in resolvers offer web search when a trusted
// backend is configured, and treat a session on a desktop runner as one without
// a primary computer that works on the user's device.
func (e *Engine) compatOptions() botcompat.Options {
	return botcompat.Options{
		WebSearch: func() *llm.ToolSpec {
			if ws := e.cfg.WebSearch; ws != nil && ws.Enabled() {
				spec := ws.ToolSpec(time.Now())
				return &spec
			}
			return nil
		},
		RunnerSandboxed: func(ctx context.Context, runnerID string) (bool, bool) {
			ip, ok := e.runners.(RunnerInfoProvider)
			if !ok {
				return false, false
			}
			info, ok := ip.RunnerInfo(ctx, runnerID)
			return info.Sandboxed, ok
		},
		PermissionMode: func(ctx context.Context, sessionID string) protocol.PermissionMode {
			meta, err := e.store.GetSession(ctx, sessionID)
			if err != nil {
				return protocol.PermissionModeDefault
			}
			return meta.PermissionMode
		},
	}
}

func (e *Engine) DefaultProvider() llm.Provider {
	return e.provider
}

func (e *Engine) sessionRef(meta session.SessionMeta) scenario.SessionRef {
	return scenario.SessionRef{
		SessionID:       meta.SessionID,
		OrgID:           meta.OrgID,
		UserID:          meta.UserID,
		PrimaryRunnerID: meta.RunnerID,
		IsSidechain:     meta.IsSidechain,
		Model:           meta.Model,
	}
}

func (e *Engine) resolveProfile(ctx context.Context, meta session.SessionMeta) (*scenario.Profile, scenario.SessionRef, error) {
	e.mu.Lock()
	r := e.profiles
	e.mu.Unlock()
	ref := e.sessionRef(meta)
	p, err := r.Resolve(ctx, ref)
	if err != nil {
		return nil, ref, fmt.Errorf("resolve session profile: %w", err)
	}
	if err := p.Validate(); err != nil {
		return nil, ref, err
	}
	return p, ref, nil
}

// beginProfile resolves the session's profile for a turn, or for a turn resuming
// from a checkpoint, and caches it for the rest of that turn.
func (e *Engine) beginProfile(ctx context.Context, meta session.SessionMeta, turnID string) (*scenario.Profile, error) {
	p, ref, err := e.resolveProfile(ctx, meta)
	if err != nil {
		return nil, err
	}
	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	rt.profile, rt.profileRef, rt.profileTurnID, rt.profileMode = p, ref, turnID, meta.PermissionMode
	rt.mu.Unlock()
	return p, nil
}

// turnProfile returns the profile cached for the turn, resolving it on first use
// and again when the session's permission mode changed since (a resolver may
// derive the device grant from it).
func (e *Engine) turnProfile(ctx context.Context, meta session.SessionMeta, turnID string) (*scenario.Profile, error) {
	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	p := rt.profile
	cached := p != nil && rt.profileTurnID == turnID && rt.profileMode == meta.PermissionMode
	rt.mu.Unlock()
	if cached {
		return p, nil
	}
	return e.beginProfile(ctx, meta, turnID)
}

// turnEnded reports the end of a turn to the profile's Lifecycle. A turn that
// ends on another pod, or before its profile was resolved, resolves it now.
func (e *Engine) turnEnded(ctx context.Context, sessionID, turnID string, status session.TurnStatus, seq uint64, quiet bool) {
	e.activityEnded(sessionID, turnID, status)
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	p, ref := rt.profile, rt.profileRef
	cached := p != nil && rt.profileTurnID == turnID
	rt.mu.Unlock()
	if !cached {
		meta, err := e.store.GetSession(context.Background(), sessionID)
		if err != nil {
			return
		}
		if p, ref, err = e.resolveProfile(context.Background(), meta); err != nil {
			return
		}
	}
	if p.Lifecycle != nil {
		p.Lifecycle.OnTurnEnd(ctx, scenario.TurnEnd{Session: ref, TurnID: turnID, Status: status, Seq: seq, Quiet: quiet})
	}
}

func (e *Engine) getRuntime(sessionID string) *sessionRuntime {
	e.mu.Lock()
	defer e.mu.Unlock()
	rt, ok := e.sessions[sessionID]
	if !ok {
		rt = &sessionRuntime{}
		e.sessions[sessionID] = rt
	}
	return rt
}

// Submit starts a Turn or enqueues the prompt if the session is actively running or awaiting a gate.
func (e *Engine) Submit(ctx context.Context, params protocol.TurnSubmitParams) (protocol.TurnSubmitResult, error) {
	meta, err := e.store.GetSession(ctx, params.SessionID)
	if err != nil {
		return protocol.TurnSubmitResult{}, err
	}
	item := queue.QueuedItem{UUID: params.MessageID, Prompt: params.Prompt, Priority: params.Priority}
	if item.UUID == "" {
		item.UUID = uuid.NewString()
	}
	if item.Priority == "" {
		item.Priority = protocol.PriorityNext
	}
	for {
		active, queued, err := e.store.QueueIfBusy(ctx, params.SessionID, item)
		if err != nil {
			return protocol.TurnSubmitResult{}, err
		}
		if queued {
			_, _ = e.store.AppendEvent(ctx, params.SessionID, active, "message_queued", map[string]any{"uuid": item.UUID, "message_id": item.UUID, "prompt": item.Prompt, "priority": item.Priority})
			if item.Priority == protocol.PriorityNow {
				e.preemptForUrgentSteering(params.SessionID)
			}
			return protocol.TurnSubmitResult{TurnID: active, Queued: true}, nil
		}
		releaseSlot, err := e.limiter.AcquireTurnSlot(tenant.Principal{OrgID: meta.OrgID, UserID: meta.UserID})
		if err != nil {
			return protocol.TurnSubmitResult{}, err
		}
		turnID := "turn_" + uuid.NewString()
		acquired, err := e.store.TryStartTurn(ctx, params.SessionID, turnID)
		if err != nil {
			releaseSlot()
			return protocol.TurnSubmitResult{}, err
		}
		if !acquired {
			releaseSlot()
			continue
		}
		entryID := params.MessageID
		e.launchTurn(meta.SessionID, turnID, releaseSlot, func(turnCtx context.Context) {
			e.startFreshTurn(turnCtx, meta.SessionID, turnID, entryID, params.Prompt)
		})
		return protocol.TurnSubmitResult{TurnID: turnID}, nil
	}
}

// SubmitBootstrap launches a one-time hidden onboarding turn (`subtype = "bootstrap"`, `hidden = true`, `quiet = true`)
// on an idle, empty session (`bot-lite` `StartBootstrap` / `StartFirstRun` parity).
// It never enqueues onto an active turn and never runs if the user has already started chatting in the session.
func (e *Engine) SubmitBootstrap(ctx context.Context, sessionID, hiddenPrompt string) (protocol.TurnSubmitResult, error) {
	meta, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return protocol.TurnSubmitResult{}, err
	}
	if meta.TurnStatus != session.TurnIdle {
		return protocol.TurnSubmitResult{}, session.ErrTurnNotActive
	}
	entries, err := e.store.ProjectActiveChain(ctx, sessionID)
	if err != nil {
		return protocol.TurnSubmitResult{}, err
	}
	if len(entries) > 0 {
		return protocol.TurnSubmitResult{}, session.ErrTurnNotActive
	}
	releaseSlot, err := e.limiter.AcquireTurnSlot(tenant.Principal{OrgID: meta.OrgID, UserID: meta.UserID})
	if err != nil {
		return protocol.TurnSubmitResult{}, err
	}
	turnID := "turn_" + uuid.NewString()
	acquired, err := e.store.TryStartTurn(ctx, sessionID, turnID)
	if err != nil {
		releaseSlot()
		return protocol.TurnSubmitResult{}, err
	}
	if !acquired {
		releaseSlot()
		return protocol.TurnSubmitResult{}, session.ErrTurnNotActive
	}
	e.launchTurn(meta.SessionID, turnID, releaseSlot, func(turnCtx context.Context) {
		e.startBootstrapTurn(turnCtx, meta.SessionID, turnID, hiddenPrompt)
	})
	return protocol.TurnSubmitResult{TurnID: turnID}, nil
}

func (e *Engine) Cancel(ctx context.Context, sessionID string) bool {
	turnID, requested, removed, err := e.store.RequestCancel(ctx, sessionID)
	if err != nil || !requested {
		return false
	}
	if len(removed) > 0 {
		_, _ = e.store.AppendEvent(ctx, sessionID, turnID, "messages_cancelled", map[string]any{"message_ids": removed})
	}
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	if rt.activeTurnID == turnID && rt.cancelTurn != nil {
		rt.cancelTurn()
	}
	rt.mu.Unlock()
	if meta, err := e.store.GetSession(ctx, sessionID); err == nil && meta.ActiveTurnID == turnID && meta.TurnStatus == session.TurnCancelled {
		_, _ = e.store.AppendEvent(ctx, sessionID, turnID, "turn_cancelled", map[string]any{})
		e.turnEnded(ctx, sessionID, turnID, session.TurnCancelled, 0, false)
	}
	return true
}

// RespondApproval rehydrates a suspended `TurnCheckpoint` from SQL on ANY Pod in the cluster
// (zero goroutines were held while waiting!) and resumes execution seamlessly.
func (e *Engine) RespondApproval(ctx context.Context, p protocol.ApprovalRespondParams) error {
	if p.Decision != protocol.ApprovalAllowOnce &&
		p.Decision != protocol.ApprovalAllowWithPatch &&
		p.Decision != protocol.ApprovalAllowSession &&
		p.Decision != protocol.ApprovalDeny {
		return errors.New("invalid approval decision")
	}
	cp, err := e.store.Checkpoint(ctx, p.ApprovalID)
	if err != nil {
		return err
	}
	if (cp.GateKind != "approval" && cp.GateKind != "takeover") || (p.SessionID != "" && p.SessionID != cp.SessionID) {
		return session.ErrTurnNotActive
	}
	releaseSlot, err := e.limiter.AcquireTurnSlot(tenant.Principal{OrgID: cp.OrgID, UserID: cp.UserID})
	if err != nil {
		return err
	}
	cp, err = e.store.ClaimCheckpoint(ctx, p.ApprovalID)
	if err != nil {
		releaseSlot()
		return err
	}
	if p.Decision == protocol.ApprovalAllowSession && cp.RuleKey != "" {
		rt := e.getRuntime(cp.SessionID)
		rt.mu.Lock()
		isTainted := cp.Tainted || rt.taintedTurn
		rt.mu.Unlock()
		if !isTainted {
			_ = e.store.SaveSessionRule(ctx, cp.SessionID, cp.RuleKey)
		}
	}

	effectiveArgs := cp.GatedCall.Arguments
	patched := false
	if len(p.ModifiedArguments) > 0 && json.Valid(p.ModifiedArguments) {
		effectiveArgs = p.ModifiedArguments
		patched = true
	}

	_, _ = e.store.AppendEvent(ctx, cp.SessionID, cp.TurnID, "approval_resolved", map[string]any{
		"approval_id":  p.ApprovalID,
		"tool_call_id": cp.GatedCall.ID,
		"decision":     p.Decision,
		"patched":      patched,
	})

	e.launchTurn(cp.SessionID, cp.TurnID, releaseSlot, func(turnCtx context.Context) {
		e.resumeCheckpoint(turnCtx, cp, func(prof *scenario.Profile, meta session.SessionMeta) (session.ContentBlock, bool) {
			if p.Decision == protocol.ApprovalDeny {
				msg := "User rejected tool execution"
				if p.Feedback != "" {
					msg += ": " + p.Feedback
				}
				return session.ContentBlock{
					Type:       "tool_result",
					ToolCallID: cp.GatedCall.ID,
					Content:    msg,
					IsError:    true,
				}, false
			}
			tc := llm.ToolCall{ID: cp.GatedCall.ID, Name: cp.GatedCall.Name, Arguments: effectiveArgs}
			tool, ok := lookupTool(prof.Tools, tc.Name)
			if !ok {
				if srvName, mcpTool, isMcp := ecosystem.ParseMcpToolName(tc.Name); isMcp {
					return e.runGlobalMCPTool(turnCtx, meta, tc.ID, srvName, mcpTool, tc.Arguments), false
				}
				return errBlock(tc.ID, fmt.Sprintf("Tool %q is not available in this session.", tc.Name)), false
			}
			if tool.Handler != nil {
				var preview any
				if len(cp.OutboundRequest) > 0 {
					preview = cp.OutboundRequest
				}
				return e.executeService(turnCtx, prof, meta, cp.TurnID, cp.Iteration, tool, tc, cp.Reason, preview, cp.CompletedResults, pendingCalls(cp.RemainingCalls))
			}
			return e.executeOp(turnCtx, prof, meta, cp.TurnID, tool, tc, true), false
		})
	})
	return nil
}

// RespondQuestion rehydrates an `AskUserQuestion` checkpoint from SQL and resumes the Turn.
func (e *Engine) RespondQuestion(ctx context.Context, p protocol.QuestionRespondParams) error {
	cp, err := e.store.Checkpoint(ctx, p.QuestionID)
	if err != nil {
		return err
	}
	if cp.GateKind != "question" || (p.SessionID != "" && p.SessionID != cp.SessionID) {
		return session.ErrTurnNotActive
	}
	releaseSlot, err := e.limiter.AcquireTurnSlot(tenant.Principal{OrgID: cp.OrgID, UserID: cp.UserID})
	if err != nil {
		return err
	}
	cp, err = e.store.ClaimCheckpoint(ctx, p.QuestionID)
	if err != nil {
		releaseSlot()
		return err
	}

	ansBytes, _ := json.Marshal(p.Answers)
	_, _ = e.store.AppendEvent(ctx, cp.SessionID, cp.TurnID, "question_answered", map[string]any{
		"question_id":  p.QuestionID,
		"tool_call_id": cp.GatedCall.ID,
		"answers":      p.Answers,
	})

	e.launchTurn(cp.SessionID, cp.TurnID, releaseSlot, func(turnCtx context.Context) {
		e.resumeCheckpoint(turnCtx, cp, func(*scenario.Profile, session.SessionMeta) (session.ContentBlock, bool) {
			return session.ContentBlock{
				Type:       "tool_result",
				ToolCallID: cp.GatedCall.ID,
				Content:    "User answers: " + string(ansBytes),
			}, false
		})
	})
	return nil
}

// ResumeGate delivers the result a suspended service tool was waiting for (see
// scenario.Suspend) and resumes the turn on this pod. It rejects the pending
// items the user resolves (approvals, takeovers, questions).
func (e *Engine) ResumeGate(ctx context.Context, gateID, sessionID string, res scenario.ToolResult) error {
	cp, err := e.store.Checkpoint(ctx, gateID)
	if err != nil {
		return err
	}
	if isUserGate(cp.GateKind) || (sessionID != "" && sessionID != cp.SessionID) {
		return session.ErrTurnNotActive
	}
	releaseSlot, err := e.limiter.AcquireTurnSlot(tenant.Principal{OrgID: cp.OrgID, UserID: cp.UserID})
	if err != nil {
		return err
	}
	cp, err = e.store.ClaimCheckpoint(ctx, gateID)
	if err != nil {
		releaseSlot()
		return err
	}
	e.launchTurn(cp.SessionID, cp.TurnID, releaseSlot, func(turnCtx context.Context) {
		e.resumeCheckpoint(turnCtx, cp, func(_ *scenario.Profile, meta session.SessionMeta) (session.ContentBlock, bool) {
			e.applyResultFlags(meta.SessionID, res)
			bounded := applyToolResultBudget(res.Output, e.cfg.MaxToolResultChars)
			status := protocol.ToolStatusOk
			if res.IsError {
				status = protocol.ToolStatusError
			}
			_, _ = e.store.AppendEvent(context.Background(), meta.SessionID, cp.TurnID, "tool_finished", map[string]any{
				"gate_id":      gateID,
				"tool_call_id": cp.GatedCall.ID,
				"tool_name":    cp.GatedCall.Name,
				"status":       status,
				"output":       bounded,
			})
			return session.ContentBlock{
				Type:       "tool_result",
				ToolCallID: cp.GatedCall.ID,
				Content:    bounded,
				IsError:    res.IsError,
			}, false
		})
	})
	return nil
}

// ResumeDelegation delivers a colleague Bot's reply to a parked send_message.
//
// Deprecated: use ResumeGate.
func (e *Engine) ResumeDelegation(ctx context.Context, gateID, sessionID, replyContent string, isErr bool) error {
	return e.ResumeGate(ctx, gateID, sessionID, scenario.ToolResult{Output: replyContent, IsError: isErr})
}

// NotifyUrgentSteering triggers immediate stream cut (`step_cut`) and 1s foreground tool grace preemption
// when a queued message is promoted to `now` via `queue.steer`.
func (e *Engine) NotifyUrgentSteering(sessionID string) {
	e.preemptForUrgentSteering(sessionID)
}

// preemptForUrgentSteering cuts an in-flight LLM stream immediately (`step_cut`) and gives any
// blocking foreground Runner tool a 1-second grace window before interrupting it (`G6`).
func (e *Engine) preemptForUrgentSteering(sessionID string) {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	streamCancel := rt.cancelStream
	toolCancel := rt.cancelTool
	rt.mu.Unlock()
	if streamCancel != nil {
		streamCancel(errUrgentSteering)
	}
	if toolCancel != nil {
		time.AfterFunc(1*time.Second, func() { toolCancel(errUrgentSteering) })
	}
}

func (e *Engine) startFreshTurn(ctx context.Context, sessionID, turnID, requestedEntryID, initialPrompt string) {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	rt.originPrompt = initialPrompt
	rt.quietTurn = false
	rt.concludeTurn = false
	rt.taintedTurn = false
	rt.mu.Unlock()

	bg := context.Background()
	entryID := strings.TrimSpace(requestedEntryID)
	if entryID == "" {
		entryID = "msg_" + uuid.NewString()
	}
	evt, _ := e.store.AppendEvent(bg, sessionID, turnID, "turn_started", map[string]any{
		"prompt":     initialPrompt,
		"entry_id":   entryID,
		"message_id": entryID,
	})

	if _, err := e.store.AppendEntry(bg, session.Entry{
		ID:        entryID,
		SessionID: sessionID,
		TurnID:    turnID,
		EventSeq:  evt.Seq,
		Role:      session.RoleUser,
		Blocks:    []session.ContentBlock{{Type: "text", Text: initialPrompt}},
	}); err != nil {
		e.finishTurn(sessionID, turnID, session.TurnFailed, err)
		return
	}

	e.runTurnFromIteration(ctx, sessionID, turnID, 0)
}

func (e *Engine) startBootstrapTurn(ctx context.Context, sessionID, turnID, hiddenPrompt string) {
	e.startHiddenTurn(ctx, sessionID, turnID, hiddenTurn{
		prompt:       hiddenPrompt,
		originPrompt: hiddenPrompt,
		origin:       "bootstrap",
		quiet:        true,
	})
}

// hiddenTurn is a turn started by the system rather than a user message: its
// prompt is recorded as a hidden user entry with Subtype origin.
type hiddenTurn struct {
	prompt       string
	originPrompt string
	origin       string
	quiet        bool
	// extra is merged into the turn_started event.
	extra map[string]any
}

func (e *Engine) startHiddenTurn(ctx context.Context, sessionID, turnID string, h hiddenTurn) {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	rt.originPrompt = h.originPrompt
	rt.quietTurn = h.quiet
	rt.concludeTurn = false
	rt.taintedTurn = false
	rt.mu.Unlock()

	bg := context.Background()
	entryID := "msg_" + h.origin + "_" + uuid.NewString()
	if h.origin == "bootstrap" {
		entryID = "msg_boot_" + uuid.NewString()
	}
	payload := map[string]any{
		"entry_id":   entryID,
		"message_id": entryID,
		"hidden":     true,
		"origin":     h.origin,
	}
	for k, v := range h.extra {
		payload[k] = v
	}
	evt, _ := e.store.AppendEvent(bg, sessionID, turnID, "turn_started", payload)

	if _, err := e.store.AppendEntry(bg, session.Entry{
		ID:        entryID,
		SessionID: sessionID,
		TurnID:    turnID,
		EventSeq:  evt.Seq,
		Role:      session.RoleUser,
		Subtype:   h.origin,
		Blocks:    []session.ContentBlock{{Type: "text", Text: h.prompt}},
	}); err != nil {
		e.finishTurn(sessionID, turnID, session.TurnFailed, err)
		return
	}

	e.runTurnFromIteration(ctx, sessionID, turnID, 0)
}

func (e *Engine) resumeCheckpoint(ctx context.Context, cp session.TurnCheckpoint, resolveGated func(*scenario.Profile, session.SessionMeta) (session.ContentBlock, bool)) {
	bg := context.Background()
	e.activityWorking(cp.SessionID, cp.TurnID)
	rt := e.getRuntime(cp.SessionID)
	rt.mu.Lock()
	if cp.Tainted {
		rt.taintedTurn = true
	}
	if cp.Quiet {
		rt.quietTurn = true
	}
	rt.mu.Unlock()

	meta, err := e.store.GetSession(bg, cp.SessionID)
	if err != nil {
		e.finishTurn(cp.SessionID, cp.TurnID, session.TurnFailed, err)
		return
	}
	prof, err := e.beginProfile(bg, meta, cp.TurnID)
	if err != nil {
		e.finishTurn(cp.SessionID, cp.TurnID, session.TurnFailed, err)
		return
	}

	gated, suspended := resolveGated(prof, meta)
	if suspended {
		e.parkRuntime(cp.SessionID)
		return
	}
	results := append([]session.ContentBlock(nil), cp.CompletedResults...)
	results = append(results, gated)
	if ctx.Err() != nil {
		e.finishTurn(cp.SessionID, cp.TurnID, session.TurnCancelled, nil)
		return
	}

	if remCalls := pendingCalls(cp.RemainingCalls); len(remCalls) > 0 {
		var lastSig string
		repeatCount := 0
		moreRes, suspended, cancelled := e.executeToolBatch(ctx, prof, meta, cp.TurnID, cp.Iteration, results, remCalls, &lastSig, &repeatCount)
		if suspended {
			e.parkRuntime(cp.SessionID)
			return
		}
		if cancelled {
			e.finishTurn(cp.SessionID, cp.TurnID, session.TurnCancelled, nil)
			return
		}
		results = moreRes
	}

	resSeq, _ := e.store.LatestEventSeq(bg, cp.SessionID)
	_, _ = e.store.AppendEntry(bg, session.Entry{
		SessionID: cp.SessionID,
		TurnID:    cp.TurnID,
		EventSeq:  resSeq,
		Role:      session.RoleUser,
		Blocks:    results,
	})

	if e.concludeIfRequested(cp.SessionID, cp.TurnID) {
		return
	}
	e.runTurnFromIteration(ctx, cp.SessionID, cp.TurnID, cp.Iteration+1)
}

func pendingCalls(calls []session.PendingToolCall) []llm.ToolCall {
	var out []llm.ToolCall
	for _, rc := range calls {
		out = append(out, llm.ToolCall{ID: rc.ID, Name: rc.Name, Arguments: rc.Arguments})
	}
	return out
}

// concludeIfRequested completes the turn when a tool asked to end it (EndTurn)
// and reports whether it did.
func (e *Engine) concludeIfRequested(sessionID, turnID string) bool {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	conclude, quiet := rt.concludeTurn, rt.quietTurn
	rt.mu.Unlock()
	if !conclude {
		return false
	}
	bg := context.Background()
	if e.finishTurn(sessionID, turnID, session.TurnCompleted, nil) {
		doneEvt, _ := e.store.AppendEvent(bg, sessionID, turnID, "turn_completed", map[string]any{
			"text":       "",
			"handed_off": true,
			"quiet":      quiet,
		})
		e.turnEnded(bg, sessionID, turnID, session.TurnCompleted, doneEvt.Seq, quiet)
	}
	return true
}

func (e *Engine) runTurnFromIteration(ctx context.Context, sessionID, turnID string, startIter int) {
	e.activityWorking(sessionID, turnID)
	rt := e.getRuntime(sessionID)
	bg := context.Background()

	meta, err := e.store.GetSession(bg, sessionID)
	if err != nil {
		e.finishTurn(sessionID, turnID, session.TurnFailed, err)
		return
	}

	prof, err := e.turnProfile(bg, meta, turnID)
	if err != nil {
		e.finishTurn(sessionID, turnID, session.TurnFailed, err)
		return
	}
	ref := e.sessionRef(meta)
	if prof.Lifecycle != nil {
		if berr := prof.Lifecycle.BeforeTurn(ctx, scenario.TurnInfo{Session: ref, TurnID: turnID}); berr != nil {
			e.finishTurn(sessionID, turnID, session.TurnFailed, berr)
			return
		}
	}
	model, err := e.mainModel(bg, prof, meta, turnID)
	if err != nil {
		e.finishTurn(sessionID, turnID, session.TurnFailed, err)
		return
	}

	snap := e.ensureWorkspaceSnapshot(ctx, rt, meta, turnID)
	var lastSig string
	repeatCount := 0
	stuck := NewStuckDetector()
	turnStart := time.Now()
	totalInTok := 0
	totalOutTok := 0
	totalTools := 0

	for iter := startIter; iter < e.cfg.MaxIterations; iter++ {
		if ctx.Err() != nil {
			e.finishTurn(sessionID, turnID, session.TurnCancelled, nil)
			return
		}

		// Refresh session metadata in case permission_mode changed mid-turn (e.g. EnterPlanMode)
		if latest, err := e.store.GetSession(bg, sessionID); err == nil {
			meta = latest
			if p, err := e.turnProfile(bg, meta, turnID); err == nil {
				prof = p
			}
		}

		if iter > 0 {
			steered, err := e.store.TakeSteering(ctx, sessionID, turnID)
			if err != nil {
				e.finishTurn(sessionID, turnID, session.TurnFailed, err)
				return
			}
			for _, item := range steered {
				entryID := strings.TrimSpace(item.UUID)
				if entryID == "" {
					entryID = "msg_" + uuid.NewString()
				}
				evt, _ := e.store.AppendEvent(bg, sessionID, turnID, "steering_injected", map[string]any{
					"uuid":       entryID,
					"message_id": entryID,
					"entry_id":   entryID,
					"prompt":     item.Prompt,
					"priority":   item.Priority,
				})
				_, _ = e.store.AppendEntry(bg, session.Entry{
					ID:        entryID,
					SessionID: sessionID,
					TurnID:    turnID,
					EventSeq:  evt.Seq,
					Role:      session.RoleUser,
					Blocks:    []session.ContentBlock{{Type: "text", Text: item.Prompt}},
				})
			}
		}

		chain, err := e.store.ProjectActiveChain(bg, sessionID)
		if err != nil {
			e.finishTurn(sessionID, turnID, session.TurnFailed, err)
			return
		}
		chain = MaskStaleObservations(chain, 0, 0)

		if len(prof.Reminders) > 0 {
			rc := scenario.ReminderContext{
				Chain: chain,
				Todos: func() []session.TodoItem {
					todos, _ := e.store.GetTodos(bg, sessionID)
					return todos
				},
			}
			for _, r := range prof.Reminders {
				if r.Check == nil {
					continue
				}
				if msg, ok := r.Check(rc); ok {
					chain = append(chain, session.Entry{
						SessionID: sessionID,
						Role:      session.RoleUser,
						Blocks:    []session.ContentBlock{{Type: "text", Text: msg}},
					})
				}
			}
		}

		toolSpecs, mcpInstructions := e.turnToolSpecs(bg, prof, meta)
		enabledMap := make(map[string]bool, len(toolSpecs))
		for _, ts := range toolSpecs {
			enabledMap[ts.Name] = true
		}
		sysPrompt := prof.SystemPrompt(scenario.PromptContext{
			Snapshot:           snap,
			EnabledTools:       enabledMap,
			MCPInstructions:    mcpInstructions,
			AppendSystemPrompt: meta.SystemPrompt,
			Plan:               meta.PermissionMode == protocol.PermissionModePlan,
		})

		streamCtx, cancelStream := context.WithCancelCause(ctx)
		rt.mu.Lock()
		rt.cancelStream = cancelStream
		rt.mu.Unlock()

		// streamMaxSeq is the last delta event of the current attempt and
		// attemptFirstSeq its first; a retried attempt streams anew.
		var streamMaxSeq, attemptFirstSeq uint64
		var streamedTextBuf strings.Builder
		noteDelta := func(seq uint64) {
			if attemptFirstSeq == 0 {
				attemptFirstSeq = seq
			}
			if seq > streamMaxSeq {
				streamMaxSeq = seq
			}
		}
		streamRes, err := e.streamModel(streamCtx, scenario.PurposeMain, model, llm.StreamRequest{
			SystemPrompt: sysPrompt,
			Messages:     chain,
			Tools:        toolSpecs,
		}, llm.StreamCallbacks{
			OnTextDelta: func(delta string) {
				streamedTextBuf.WriteString(delta)
				if evt, err := e.store.AppendEvent(bg, sessionID, turnID, "text_delta", map[string]any{"delta": delta}); err == nil {
					noteDelta(evt.Seq)
				}
			},
			OnThinkingDelta: func(delta string) {
				if evt, err := e.store.AppendEvent(bg, sessionID, turnID, "thinking_delta", map[string]any{"delta": delta}); err == nil {
					noteDelta(evt.Seq)
				}
			},
		}, func(r modelRetry) {
			e.modelRetryEvent(sessionID, turnID, scenario.PurposeMain, r, attemptFirstSeq)
			streamedTextBuf.Reset()
			streamMaxSeq, attemptFirstSeq = 0, 0
		})
		// Read the cause before cancelling: cancelling sets it for every stream.
		preempted := errors.Is(context.Cause(streamCtx), errUrgentSteering)
		rt.mu.Lock()
		rt.cancelStream = nil
		rt.mu.Unlock()
		cancelStream(nil)

		if err != nil {
			// Preempted mid-stream by `now` urgent steering while the Turn itself was NOT cancelled!
			if ctx.Err() == nil && preempted {
				partial := strings.TrimSpace(streamedTextBuf.String())
				cutEvt, _ := e.store.AppendEvent(bg, sessionID, turnID, "step_cut", map[string]any{
					"partial_text": partial,
					"reason":       "urgent_steering",
				})
				if partial != "" {
					_, _ = e.store.AppendEntry(bg, session.Entry{
						SessionID: sessionID,
						TurnID:    turnID,
						EventSeq:  cutEvt.Seq,
						Role:      session.RoleAssistant,
						Blocks: []session.ContentBlock{{
							Type: "text",
							Text: partial + "\n\n[已响应你的紧急插话中断当前输出]",
						}},
					})
				}
				continue
			}
			if errors.Is(err, context.Canceled) || ctx.Err() != nil {
				e.finishTurn(sessionID, turnID, session.TurnCancelled, nil)
				return
			}
			e.finishTurn(sessionID, turnID, session.TurnFailed, err)
			return
		}

		totalInTok += streamRes.Usage.InputTokens
		totalOutTok += streamRes.Usage.OutputTokens
		totalTools += len(streamRes.ToolCalls)
		e.limiter.RecordTokens(
			tenant.Principal{OrgID: meta.OrgID, UserID: meta.UserID},
			streamRes.Usage.InputTokens+streamRes.Usage.OutputTokens,
		)
		if prof.Lifecycle != nil {
			prof.Lifecycle.OnUsage(bg, scenario.UsageInfo{Session: ref, TurnID: turnID, Model: model.model, Purpose: scenario.PurposeMain, Usage: streamRes.Usage})
		}

		var assistantBlocks []session.ContentBlock
		if streamRes.Text != "" {
			assistantBlocks = append(assistantBlocks, session.ContentBlock{
				Type: "text",
				Text: streamRes.Text,
			})
		}
		for i := range streamRes.ToolCalls {
			if streamRes.ToolCalls[i].ID == "" {
				streamRes.ToolCalls[i].ID = "call_" + uuid.NewString()
			}
			tc := streamRes.ToolCalls[i]
			assistantBlocks = append(assistantBlocks, session.ContentBlock{
				Type:       "tool_use",
				ToolCallID: tc.ID,
				ToolName:   tc.Name,
				Input:      tc.Arguments,
			})
		}

		hasThinking := hasNonEmptyThinking(streamRes.StreamedThinking)
		if len(assistantBlocks) == 0 && hasThinking {
			if streamRes.StopReason != "" && streamRes.StopReason != "end_turn" && streamRes.StopReason != "stop" {
				e.finishTurn(sessionID, turnID, session.TurnFailed, fmt.Errorf("pure thinking turn stopped with %s before completion", streamRes.StopReason))
				return
			}
		}

		if len(assistantBlocks) > 0 || hasThinking {
			if assistantBlocks == nil {
				assistantBlocks = []session.ContentBlock{}
			}
			entrySeq := streamMaxSeq
			if entrySeq == 0 {
				entrySeq, _ = e.store.LatestEventSeq(bg, sessionID)
			}
			_, _ = e.store.AppendEntry(bg, session.Entry{
				SessionID:        sessionID,
				TurnID:           turnID,
				EventSeq:         entrySeq,
				Role:             session.RoleAssistant,
				Blocks:           assistantBlocks,
				StreamedThinking: streamRes.StreamedThinking,
			})
		}

		if len(streamRes.ToolCalls) == 0 {
			if (streamRes.Usage.InputTokens >= e.cfg.AutoCompactTokenCap || estimateEntriesTokens(chain) >= e.cfg.AutoCompactTokenCap) && !e.isCompactStopped(turnID) {
				e.runLLMAutoCompact(ctx, prof, meta, turnID, sysPrompt, streamRes.Usage.InputTokens)
			}
			if !e.finishTurn(sessionID, turnID, session.TurnCompleted, nil) {
				return
			}
			if e.cfg.Audit != nil {
				e.cfg.Audit.Emit(ecosystem.AuditEvent{
					OrgID:        meta.OrgID,
					UserID:       meta.UserID,
					SessionID:    sessionID,
					TurnID:       turnID,
					Model:        model.model,
					Status:       string(session.TurnCompleted),
					InputTokens:  totalInTok,
					OutputTokens: totalOutTok,
					ToolCalls:    totalTools,
					DurationMs:   time.Since(turnStart).Milliseconds(),
				})
			}
			rt.mu.Lock()
			isQuiet := rt.quietTurn
			rt.mu.Unlock()
			doneEvt, _ := e.store.AppendEvent(bg, sessionID, turnID, "turn_completed", map[string]any{
				"text":  streamRes.Text,
				"usage": streamRes.Usage,
				"quiet": isQuiet,
			})
			e.turnEnded(bg, sessionID, turnID, session.TurnCompleted, doneEvt.Seq, isQuiet)
			return
		}

		toolResults, suspended, cancelled := e.executeToolBatch(ctx, prof, meta, turnID, iter, nil, streamRes.ToolCalls, &lastSig, &repeatCount)
		if suspended {
			// Worker exits cleanly with ZERO blocked goroutines! Checkpoint is safely stored in SQL.
			e.parkRuntime(sessionID)
			return
		}
		if cancelled {
			e.finishTurn(sessionID, turnID, session.TurnCancelled, nil)
			return
		}

		assess := stuck.RecordStep(streamRes.ToolCalls, toolResults)
		if assess.Stage == StuckWarn {
			rt.mu.Lock()
			rt.stuckTurnID = turnID
			rt.mu.Unlock()
			_, _ = e.store.AppendEvent(bg, sessionID, turnID, "stuck_warning", map[string]any{
				"pattern": assess.Pattern,
			})
			toolResults = append(toolResults, session.ContentBlock{
				Type: "text",
				Text: assess.Message,
			})
		}

		resSeq, _ := e.store.LatestEventSeq(bg, sessionID)
		_, _ = e.store.AppendEntry(bg, session.Entry{
			SessionID: sessionID,
			TurnID:    turnID,
			EventSeq:  resSeq,
			Role:      session.RoleUser,
			Blocks:    toolResults,
		})

		if e.concludeIfRequested(sessionID, turnID) {
			return
		}

		if assess.Stage == StuckAbort {
			_, _ = e.store.AppendEvent(bg, sessionID, turnID, "stuck_detected", map[string]any{
				"pattern": assess.Pattern,
				"reason":  assess.Message,
			})
			e.finishTurn(sessionID, turnID, session.TurnFailed, errors.New(assess.Message))
			return
		}

		estAfterStep := estimateEntriesTokens(chain) + estimateBlocksTokens(assistantBlocks) + estimateBlocksTokens(toolResults)
		if (streamRes.Usage.InputTokens >= e.cfg.AutoCompactTokenCap || estAfterStep >= e.cfg.AutoCompactTokenCap) && !e.isCompactStopped(turnID) {
			e.runLLMAutoCompact(ctx, prof, meta, turnID, sysPrompt, streamRes.Usage.InputTokens)
		}
	}

	e.finishTurn(sessionID, turnID, session.TurnFailed, errors.New("exceeded maximum agent loop iterations"))
}

func estimateBlocksTokens(blocks []session.ContentBlock) int {
	bytesCount := 0
	for _, b := range blocks {
		bytesCount += len(b.Text) + len(b.Content) + len(b.ToolName) + len(b.Input)
	}
	return bytesCount / 3
}

func estimateEntriesTokens(entries []session.Entry) int {
	total := 0
	for _, ent := range entries {
		total += estimateBlocksTokens(ent.Blocks)
	}
	return total
}

func (e *Engine) isCompactStopped(turnID string) bool {
	e.mu.Lock()
	defer e.mu.Unlock()
	return e.compactFails[turnID] >= e.cfg.MaxCompactFailures
}

func (e *Engine) recordCompactOutcome(sessionID, turnID string, succeeded bool) {
	e.mu.Lock()
	if succeeded {
		delete(e.compactFails, turnID)
		e.mu.Unlock()
		return
	}
	e.compactFails[turnID]++
	fails := e.compactFails[turnID]
	maxFails := e.cfg.MaxCompactFailures
	e.mu.Unlock()

	if fails == maxFails {
		_, _ = e.store.AppendEvent(context.Background(), sessionID, turnID, "compact_stopped", map[string]any{
			"fails":                fails,
			"consecutive_failures": fails,
			"message":              fmt.Sprintf("对话较长，自动压缩连续失败 %d 次，本次任务已停止重试压缩。", fails),
		})
	}
}

// runLLMAutoCompact invokes the LLM with VCoder's verbatim `NO_TOOLS_PREAMBLE + BASE_COMPACT_PROMPT`,
// strips `<analysis>` via `FormatCompactSummary`, and writes a `compact_boundary` entry.
// Tracks consecutive failures per Turn (`VBOT-5`): trips circuit breaker and emits `compact_stopped` on 3rd consecutive failure; resets counter on success.
func (e *Engine) runLLMAutoCompact(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, turnID, sysPrompt string, inputTokens int) {
	if e.isCompactStopped(turnID) {
		return
	}
	bg := context.Background()
	chain, err := e.store.ProjectActiveChain(bg, meta.SessionID)
	if err != nil || len(chain) == 0 {
		e.recordCompactOutcome(meta.SessionID, turnID, false)
		return
	}
	compactInstruction := prof.CompactPrompt
	if strings.TrimSpace(compactInstruction) == "" {
		compactInstruction = prompt.GetCompactPrompt("")
	}
	compactMessages := append([]session.Entry(nil), chain...)
	compactMessages = append(compactMessages, session.Entry{
		SessionID: meta.SessionID,
		Role:      session.RoleUser,
		Blocks:    []session.ContentBlock{{Type: "text", Text: compactInstruction}},
	})

	model, err := e.compactModel(bg, prof, meta, turnID)
	if err != nil {
		e.recordCompactOutcome(meta.SessionID, turnID, false)
		return
	}
	sumRes, err := e.streamModel(ctx, scenario.PurposeCompact, model, llm.StreamRequest{
		SystemPrompt: sysPrompt,
		Messages:     compactMessages,
		Tools:        nil, // strictly no tools during compaction turn
	}, llm.StreamCallbacks{}, func(r modelRetry) {
		e.modelRetryEvent(meta.SessionID, turnID, scenario.PurposeCompact, r, 0)
	})

	if err == nil {
		if sumRes.Usage.InputTokens > 0 || sumRes.Usage.OutputTokens > 0 {
			e.limiter.RecordTokens(
				tenant.Principal{OrgID: meta.OrgID, UserID: meta.UserID},
				sumRes.Usage.InputTokens+sumRes.Usage.OutputTokens,
			)
		}
		if prof.Lifecycle != nil {
			prof.Lifecycle.OnUsage(bg, scenario.UsageInfo{Session: e.sessionRef(meta), TurnID: turnID, Model: model.model, Purpose: scenario.PurposeCompact, Usage: sumRes.Usage})
		}
	}

	if err != nil || len(sumRes.ToolCalls) > 0 {
		e.recordCompactOutcome(meta.SessionID, turnID, false)
		return
	}
	summaryBody := strings.TrimSpace(sumRes.Text)
	if strings.TrimSpace(prompt.FormatCompactSummary(summaryBody)) == "" {
		e.recordCompactOutcome(meta.SessionID, turnID, false)
		return
	}
	persistedSummary := prompt.GetCompactUserSummaryMessage(summaryBody, true, true)
	if _, cerr := e.store.CompactSession(bg, meta.SessionID, persistedSummary, 4); cerr != nil {
		e.recordCompactOutcome(meta.SessionID, turnID, false)
		return
	}
	if postChain, perr := e.store.ProjectActiveChain(bg, meta.SessionID); perr == nil && estimateEntriesTokens(postChain) >= e.cfg.AutoCompactTokenCap {
		// Preserved recent tail alone still exceeds token cap — count as compaction failure so we don't spin on every step.
		e.recordCompactOutcome(meta.SessionID, turnID, false)
		return
	}
	e.recordCompactOutcome(meta.SessionID, turnID, true)
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "session_compacted", map[string]any{
		"input_tokens": inputTokens,
		"summary":      persistedSummary,
	})
}

// turnToolSpecs are the tool specs offered to the model this iteration: the
// profile's tools the target runners support, then the global MCP tools the
// profile does not already offer under the same name.
func (e *Engine) turnToolSpecs(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta) ([]llm.ToolSpec, string) {
	var specs []llm.ToolSpec
	for _, t := range e.offeredTools(ctx, prof.Tools, meta.RunnerID, prof.Device) {
		if t.Op == opWaitFor {
			if len(prof.Waitables) == 0 {
				continue
			}
			t.Spec = waitForSpec(t.Spec, prof.Waitables)
		}
		if t.Op == opAgentSpawn {
			t.Spec = spawnSpec(t.Spec)
		}
		specs = append(specs, t.Spec)
	}
	var mcpInstructions string
	if e.cfg.MCP != nil {
		for _, s := range e.cfg.MCP.ToolSpecs() {
			if _, dup := prof.Tool(s.Name); !dup {
				specs = append(specs, s)
			}
		}
		mcpInstructions = e.cfg.MCP.InstructionsSection()
	}
	return specs, mcpInstructions
}

// parallelSafe reports whether a call may run in a parallel batch: a runner
// operation with effect none, a todo update or a read-only subagent, that the
// gate lets run without confirmation.
func (e *Engine) parallelSafe(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, tc llm.ToolCall) bool {
	t, ok := lookupTool(prof.Tools, tc.Name)
	if !ok || t.Handler != nil {
		return false
	}
	switch t.Op {
	case opTodoWrite:
	case opAgentSpawn:
		if spawnEffect(prof, tc.Arguments) != protocol.EffectNone {
			return false
		}
	default:
		c, ok := protocol.Tools().Lookup(t.Op)
		if !ok || c.Executor != protocol.ExecutorRunner || c.Effect != protocol.EffectNone {
			return false
		}
	}
	return e.gateCall(ctx, prof, meta, t, tc, nil).Verdict == policy.VerdictAllow
}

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

// gateCall decides a call by policy.Gate. tool is the zero Tool for a global
// MCP tool; pf is the service tool's preflight.
func (e *Engine) gateCall(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, tool scenario.Tool, tc llm.ToolCall, pf *scenario.Preflight) policy.Evaluation {
	in := policy.GateInput{
		Name:    tc.Name,
		Op:      tool.Op,
		Args:    tc.Arguments,
		Rules:   prof.Rules,
		Plan:    meta.PermissionMode == protocol.PermissionModePlan,
		Tainted: e.isTainted(meta.SessionID),
	}
	if tool.Handler != nil {
		in.Effect = scenario.ToolEffect(tool)
		if pf != nil {
			if pf.Effect != "" {
				in.Effect = pf.Effect
			}
			in.Reason, in.AlwaysConfirm = pf.Reason, pf.AlwaysConfirm
		}
	}
	if tool.Op == opAgentSpawn {
		in.Effect = spawnEffect(prof, tc.Arguments)
	}
	switch tool.Target {
	case scenario.TargetDevice:
		in.Device = prof.Device
		if in.Device == nil {
			in.Device = &scenario.Device{Grant: scenario.GrantNever}
		}
		sessionID := meta.SessionID
		in.SavedRule = func(key string) bool {
			ok, _ := e.store.HasSessionRule(context.Background(), sessionID, key)
			return ok
		}
	case scenario.TargetPrimary:
		in.Unsandboxed = e.runnerUnsandboxed(ctx, meta.RunnerID)
	}
	return policy.Gate(in)
}

// runnerUnsandboxed reports whether runnerID is online and reported that it is
// not a sandbox.
func (e *Engine) runnerUnsandboxed(ctx context.Context, runnerID string) bool {
	ip, ok := e.runners.(RunnerInfoProvider)
	if !ok || runnerID == "" {
		return false
	}
	info, ok := ip.RunnerInfo(ctx, runnerID)
	return ok && !info.Sandboxed
}

func (e *Engine) executeToolBatch(
	ctx context.Context,
	prof *scenario.Profile,
	meta session.SessionMeta,
	turnID string,
	iter int,
	priorResults []session.ContentBlock,
	calls []llm.ToolCall,
	lastSig *string,
	repeatCount *int,
) (results []session.ContentBlock, suspended bool, cancelled bool) {
	results = append([]session.ContentBlock(nil), priorResults...)

	allParallelSafe := len(calls) > 1
	for _, c := range calls {
		if !e.parallelSafe(ctx, prof, meta, c) {
			allParallelSafe = false
			break
		}
	}

	if allParallelSafe {
		batchOut := make([]session.ContentBlock, len(calls))
		var wg sync.WaitGroup
		for i, call := range calls {
			wg.Add(1)
			go func(idx int, tc llm.ToolCall) {
				defer wg.Done()
				block, _ := e.runOrCheckpointSingleTool(ctx, prof, meta, turnID, iter, nil, tc, nil)
				batchOut[idx] = block
			}(i, call)
		}
		wg.Wait()
		results = append(results, batchOut...)
		return results, false, ctx.Err() != nil
	}

	for i, tc := range calls {
		if ctx.Err() != nil {
			return nil, false, true
		}
		sig := hashToolCall(tc)
		if sig == *lastSig {
			*repeatCount++
		} else {
			*lastSig = sig
			*repeatCount = 1
		}
		if *repeatCount >= 3 {
			results = append(results, session.ContentBlock{
				Type:       "tool_result",
				ToolCallID: tc.ID,
				Content:    "Loop detected: identical tool call repeated 3 times consecutively; try a different approach.",
				IsError:    true,
			})
			continue
		}

		block, didSuspend := e.runOrCheckpointSingleTool(ctx, prof, meta, turnID, iter, results, tc, calls[i+1:])
		if didSuspend {
			return results, true, false
		}
		results = append(results, block)
		if ctx.Err() != nil {
			return nil, false, true
		}
	}
	return results, false, false
}

// runOrCheckpointSingleTool routes one model call by the profile tool it names:
// a service tool goes to its Handler, an engine operation runs here, and a runner
// operation is gated by policy and then sent to the runner its Target names.
// Calls to global MCP tools go to the MCP manager. It returns true when the turn
// was parked on a checkpoint.
func (e *Engine) runOrCheckpointSingleTool(
	ctx context.Context,
	prof *scenario.Profile,
	meta session.SessionMeta,
	turnID string,
	iter int,
	completedSoFar []session.ContentBlock,
	tc llm.ToolCall,
	remaining []llm.ToolCall,
) (session.ContentBlock, bool) {
	bg := context.Background()
	if tc.ID == "" {
		tc.ID = "call_" + uuid.NewString()
	}
	callID := tc.ID

	// 0. Run matching PreToolUse Command Hooks on the Runner (`hooks/commandExecutor.ts` parity)
	if hookSender, ok := e.runners.(ecosystem.HookRunner); ok && e.cfg.Hooks != nil && meta.RunnerID != "" {
		for _, hr := range e.cfg.Hooks.MatchingRules(ecosystem.HookPreToolUse, tc.Name) {
			hookIn, _ := json.Marshal(map[string]any{
				"hook_event_name": "PreToolUse",
				"session_id":      meta.SessionID,
				"turn_id":         turnID,
				"tool_name":       tc.Name,
				"tool_input":      tc.Arguments,
			})
			hres, herr := hookSender.ExecHook(ctx, meta.RunnerID, ecosystem.HookExecRequest{
				Command:   hr.Command,
				StdinJSON: hookIn,
				TimeoutMs: hr.TimeoutMs,
			})
			if herr == nil && (hres.Kind == "blocking" || hres.PermissionBehavior == "deny") {
				msg := hres.BlockingError
				if msg == "" {
					msg = "blocked by PreToolUse hook"
				}
				_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "hook_blocked", map[string]any{
					"tool_call_id": callID,
					"tool_name":    tc.Name,
					"reason":       msg,
				})
				return errBlock(callID, "PreToolUse hook blocked execution: "+msg), false
			}
		}
	}

	tool, ok := lookupTool(prof.Tools, tc.Name)
	if !ok {
		if srvName, mcpTool, isMcp := ecosystem.ParseMcpToolName(tc.Name); isMcp {
			e.activityStep(prof, meta, turnID, scenario.Tool{}, tc)
			if block, parked, gated := e.applyGate(prof, meta, turnID, iter, e.gateCall(ctx, prof, meta, scenario.Tool{}, tc, nil), gateApproval, nil, completedSoFar, tc, remaining); gated {
				return block, parked
			}
			return e.runGlobalMCPTool(ctx, meta, callID, srvName, mcpTool, tc.Arguments), false
		}
		return errBlock(callID, fmt.Sprintf("Tool %q is not available in this session.", tc.Name)), false
	}
	e.activityStep(prof, meta, turnID, tool, tc)
	if tool.Handler != nil {
		return e.runServiceTool(ctx, prof, meta, turnID, iter, completedSoFar, tool, tc, remaining)
	}

	op := tool.Op
	switch op {
	case opTodoWrite:
		var p struct {
			Todos []session.TodoItem `json:"todos"`
		}
		if err := json.Unmarshal(tc.Arguments, &p); err != nil {
			return errBlock(callID, "invalid "+tc.Name+" arguments: "+err.Error()), false
		}
		_ = e.store.SetTodos(bg, meta.SessionID, p.Todos)
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "todos_updated", map[string]any{"todos": p.Todos})
		e.activityTodos(meta.SessionID, p.Todos)
		return session.ContentBlock{
			Type:       "tool_result",
			ToolCallID: callID,
			Content:    fmt.Sprintf("Todos have been modified successfully (%d items).", len(p.Todos)),
		}, false

	case opPlanEnter:
		_ = e.store.UpdatePermissionMode(bg, meta.SessionID, protocol.PermissionModePlan)
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "permission_mode_changed", map[string]any{"mode": protocol.PermissionModePlan})
		return session.ContentBlock{
			Type:       "tool_result",
			ToolCallID: callID,
			Content:    "Entered read-only Plan Mode. Explore the codebase, clarify questions if needed, and call ExitPlanMode when your plan is ready.",
		}, false

	case opUserAsk:
		questionID := gateIDFor(gateQuestion)
		cp := e.buildCheckpoint(questionID, gateQuestion, meta, turnID, iter, "", "", nil, completedSoFar, tc, remaining)
		if err := e.store.SaveCheckpoint(bg, cp); err != nil {
			return errBlock(callID, "failed to save question checkpoint: "+err.Error()), false
		}
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "question_requested", map[string]any{
			"question_id":  questionID,
			"tool_call_id": callID,
			"arguments":    tc.Arguments,
		})
		e.notifyGate(prof, meta, turnID, questionID, gateQuestion, tc, "", cp.Tainted)
		e.activityPhase(meta.SessionID, protocol.ActivityWaitingApproval)
		return session.ContentBlock{}, true

	case opWaitFor:
		return e.registerWait(prof, meta, turnID, tc), false
	}

	// Validate a web search locally before prompting the user or touching the network.
	var preview any
	if op == opWebSearch {
		if e.cfg.WebSearch == nil || !e.cfg.WebSearch.Enabled() {
			return errBlock(callID, "WebSearch is unavailable: no trusted search backend is configured."), false
		}
		p, _, err := e.cfg.WebSearch.ValidateAndPreview(tc.Arguments)
		if err != nil {
			return errBlock(callID, err.Error()), false
		}
		preview = &p
	}

	eval := e.gateCall(ctx, prof, meta, tool, tc, nil)
	if block, parked, gated := e.applyGate(prof, meta, turnID, iter, eval, gateApproval, preview, completedSoFar, tc, remaining); gated {
		return block, parked
	}
	return e.executeOp(ctx, prof, meta, turnID, tool, tc, false), false
}

// applyGate acts on a gate decision: a denial becomes an error result, a
// confirmation parks the turn on a pending item of kind. gated is false when the
// call may run.
func (e *Engine) applyGate(
	prof *scenario.Profile,
	meta session.SessionMeta,
	turnID string,
	iter int,
	eval policy.Evaluation,
	kind string,
	preview any,
	completedSoFar []session.ContentBlock,
	tc llm.ToolCall,
	remaining []llm.ToolCall,
) (block session.ContentBlock, parked, gated bool) {
	switch eval.Verdict {
	case policy.VerdictAllow:
		return session.ContentBlock{}, false, false
	case policy.VerdictAsk:
		block, parked = e.openGate(prof, meta, turnID, iter, kind, eval.RuleKey, eval.Reason, preview, completedSoFar, tc, remaining)
		return block, parked, true
	}
	_, _ = e.store.AppendEvent(context.Background(), meta.SessionID, turnID, "tool_denied", map[string]any{
		"tool_call_id": tc.ID,
		"tool_name":    tc.Name,
		"reason":       eval.Reason,
	})
	return errBlock(tc.ID, "Permission denied: "+eval.Reason), false, true
}

// runGlobalMCPTool runs a tool of the deployment-wide MCP manager.
func (e *Engine) runGlobalMCPTool(ctx context.Context, meta session.SessionMeta, callID, server, tool string, args json.RawMessage) session.ContentBlock {
	if e.cfg.MCP == nil {
		return errBlock(callID, "MCP manager is not configured")
	}
	if meta.PermissionMode == protocol.PermissionModePlan {
		return errBlock(callID, "MCP tool execution disabled in Plan Mode")
	}
	out, isErr, err := e.cfg.MCP.CallTool(ctx, server, tool, args)
	if err != nil {
		return errBlock(callID, err.Error())
	}
	return session.ContentBlock{
		Type:       "tool_result",
		ToolCallID: callID,
		Content:    applyToolResultBudget(out, e.cfg.MaxToolResultChars),
		IsError:    isErr,
	}
}

// runServiceTool prepares a service tool, gates it by the effect Prepare
// reports, and runs it.
func (e *Engine) runServiceTool(
	ctx context.Context,
	prof *scenario.Profile,
	meta session.SessionMeta,
	turnID string,
	iter int,
	completedSoFar []session.ContentBlock,
	tool scenario.Tool,
	tc llm.ToolCall,
	remaining []llm.ToolCall,
) (session.ContentBlock, bool) {
	pf, err := tool.Handler.Prepare(ctx, e.toolCall(meta, turnID, tc))
	if err != nil {
		var denied *scenario.DeniedError
		if errors.As(err, &denied) {
			_, _ = e.store.AppendEvent(context.Background(), meta.SessionID, turnID, "tool_denied", map[string]any{
				"tool_call_id": tc.ID,
				"tool_name":    tc.Name,
				"reason":       denied.Reason,
			})
		}
		return errBlock(tc.ID, err.Error()), false
	}
	kind := gateApproval
	if pf.GateKind == gateTakeover {
		kind = gateTakeover
	}
	eval := e.gateCall(ctx, prof, meta, tool, tc, &pf)
	if block, parked, gated := e.applyGate(prof, meta, turnID, iter, eval, kind, pf.Preview, completedSoFar, tc, remaining); gated {
		return block, parked
	}
	return e.executeService(ctx, prof, meta, turnID, iter, tool, tc, pf.Reason, pf.Preview, completedSoFar, remaining)
}

// executeService runs a service tool that has passed the gate. A Suspend parks
// the turn on a checkpoint and dispatches the external work once it is saved.
func (e *Engine) executeService(
	ctx context.Context,
	prof *scenario.Profile,
	meta session.SessionMeta,
	turnID string,
	iter int,
	tool scenario.Tool,
	tc llm.ToolCall,
	reason string,
	preview any,
	completedSoFar []session.ContentBlock,
	remaining []llm.ToolCall,
) (session.ContentBlock, bool) {
	bg := context.Background()
	if tc.ID == "" {
		tc.ID = "call_" + uuid.NewString()
	}
	callID := tc.ID
	execID := "exec_" + uuid.NewString()
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_started", map[string]any{
		"execution_id": execID,
		"tool_call_id": callID,
		"tool_name":    tc.Name,
		"arguments":    tc.Arguments,
	})
	finishErr := func(msg string) session.ContentBlock {
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", map[string]any{
			"execution_id": execID,
			"tool_call_id": callID,
			"tool_name":    tc.Name,
			"status":       "error",
			"error":        msg,
		})
		return errBlock(callID, msg)
	}

	res, err := tool.Handler.Execute(ctx, e.toolCall(meta, turnID, tc))
	e.applyResultFlags(meta.SessionID, res)
	if err != nil {
		return finishErr(err.Error()), false
	}

	if s := res.Suspend; s != nil {
		if s.Kind == "" || isUserGate(s.Kind) {
			return finishErr(fmt.Sprintf("%s suspended the turn with invalid kind %q", tc.Name, s.Kind)), false
		}
		gateID := gateIDFor(s.Kind)
		var raw json.RawMessage
		if preview != nil {
			raw, _ = json.Marshal(preview)
		}
		cp := e.buildCheckpoint(gateID, s.Kind, meta, turnID, iter, "", reason, raw, completedSoFar, tc, remaining)
		if err := e.store.SaveCheckpoint(bg, cp); err != nil {
			return finishErr("failed to persist " + s.Kind + " checkpoint: " + err.Error()), false
		}
		e.notifyGate(prof, meta, turnID, gateID, s.Kind, tc, reason, cp.Tainted)
		e.activityPhase(meta.SessionID, protocol.ActivityWaitingEvent)
		if dispatch := s.Dispatch; dispatch != nil {
			caller := tenant.Principal{OrgID: meta.OrgID, UserID: meta.UserID}
			sessionID := meta.SessionID
			go func() {
				authBg := tenant.WithPrincipal(bg, caller)
				if derr := dispatch(authBg, gateID); derr != nil {
					_ = e.ResumeGate(authBg, gateID, sessionID, scenario.ToolResult{Output: derr.Error(), IsError: true})
				}
			}()
		}
		return session.ContentBlock{}, true
	}

	bounded := applyToolResultBudget(res.Output, e.cfg.MaxToolResultChars)
	status := protocol.ToolStatusOk
	if res.IsError {
		status = protocol.ToolStatusError
	}
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", map[string]any{
		"execution_id": execID,
		"tool_call_id": callID,
		"tool_name":    tc.Name,
		"status":       status,
		"output":       bounded,
	})
	return session.ContentBlock{
		Type:       "tool_result",
		ToolCallID: callID,
		Content:    bounded,
		IsError:    res.IsError,
	}, false
}

// openGate parks the turn on a pending item the user resolves through
// RespondApproval: an approval card or a takeover.
func (e *Engine) openGate(
	prof *scenario.Profile,
	meta session.SessionMeta,
	turnID string,
	iter int,
	kind, ruleKey, reason string,
	preview any,
	completedSoFar []session.ContentBlock,
	tc llm.ToolCall,
	remaining []llm.ToolCall,
) (session.ContentBlock, bool) {
	bg := context.Background()
	isTainted := e.isTainted(meta.SessionID)
	if isTainted {
		preview = attachTaintPreview(preview)
	}
	var raw json.RawMessage
	if preview != nil {
		raw, _ = json.Marshal(preview)
	}
	gateID := gateIDFor(kind)
	cp := e.buildCheckpoint(gateID, kind, meta, turnID, iter, ruleKey, reason, raw, completedSoFar, tc, remaining)
	if err := e.store.SaveCheckpoint(bg, cp); err != nil {
		return errBlock(tc.ID, "failed to persist approval checkpoint: "+err.Error()), false
	}
	payload := map[string]any{
		"approval_id":  gateID,
		"gate_kind":    kind,
		"tool_call_id": tc.ID,
		"tool_name":    tc.Name,
		"reason":       reason,
		"arguments":    tc.Arguments,
		"tainted":      isTainted,
	}
	if preview != nil {
		payload["outbound_request"] = preview
	}
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "approval_requested", payload)
	e.notifyGate(prof, meta, turnID, gateID, kind, tc, reason, isTainted)
	e.activityPhase(meta.SessionID, protocol.ActivityWaitingApproval)
	return session.ContentBlock{}, true
}

func (e *Engine) notifyGate(prof *scenario.Profile, meta session.SessionMeta, turnID, gateID, kind string, tc llm.ToolCall, reason string, tainted bool) {
	if prof.Lifecycle == nil {
		return
	}
	prof.Lifecycle.OnGate(context.Background(), scenario.GateInfo{
		Session:   e.sessionRef(meta),
		TurnID:    turnID,
		GateID:    gateID,
		Kind:      kind,
		ToolName:  tc.Name,
		Reason:    reason,
		Arguments: tc.Arguments,
		Tainted:   tainted,
	})
}

// executeOp runs a catalogue operation that has passed the gate; approved is set
// when the user confirmed it.
func (e *Engine) executeOp(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, turnID string, tool scenario.Tool, tc llm.ToolCall, approved bool) session.ContentBlock {
	switch tool.Op {
	case opAgentSpawn:
		return e.runSubagentSync(ctx, prof, meta, turnID, tc.ID, tc.Arguments)
	case opPlanExit:
		_ = e.store.UpdatePermissionMode(context.Background(), meta.SessionID, protocol.PermissionModeDefault)
		msg := "Exited Plan Mode."
		if approved {
			msg = "Plan approved by user. Transitioned out of Plan Mode; you may now implement the plan."
		}
		return session.ContentBlock{Type: "tool_result", ToolCallID: tc.ID, Content: msg}
	case opWebSearch:
		if approved {
			rt := e.getRuntime(meta.SessionID)
			rt.mu.Lock()
			rt.taintedTurn = true
			rt.mu.Unlock()
		}
		return e.executeApprovedWebSearch(ctx, meta, turnID, tc)
	}
	c, ok := protocol.Tools().Lookup(tool.Op)
	if !ok || c.Executor != protocol.ExecutorRunner {
		return errBlock(tc.ID, fmt.Sprintf("Tool %q cannot be run here.", tc.Name))
	}
	runnerID := meta.RunnerID
	if tool.Target == scenario.TargetDevice {
		if !prof.Device.Usable() {
			return errBlock(tc.ID, "The user's computer is not connected or not granted for this session.")
		}
		runnerID = prof.Device.RunnerID
	}
	return e.dispatchApprovedRunnerTool(ctx, meta, turnID, tc, runnerID, tool.Op)
}

// toolCall is the call as a ToolHandler sees it.
func (e *Engine) toolCall(meta session.SessionMeta, turnID string, tc llm.ToolCall) scenario.ToolCall {
	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	tainted, origin := rt.taintedTurn, rt.originPrompt
	rt.mu.Unlock()
	return scenario.ToolCall{
		ID:           tc.ID,
		Name:         tc.Name,
		Arguments:    tc.Arguments,
		Session:      e.sessionRef(meta),
		TurnID:       turnID,
		Tainted:      tainted,
		OriginPrompt: origin,
	}
}

// applyResultFlags records what a tool result says about the turn.
func (e *Engine) applyResultFlags(sessionID string, res scenario.ToolResult) {
	if !res.Taint && !res.EndTurn && !res.Quiet {
		return
	}
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	if res.Taint {
		rt.taintedTurn = true
	}
	if res.EndTurn {
		rt.concludeTurn = true
	}
	if res.Quiet {
		rt.quietTurn = true
	}
	rt.mu.Unlock()
}

func (e *Engine) isTainted(sessionID string) bool {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	defer rt.mu.Unlock()
	return rt.taintedTurn
}

func (e *Engine) executeApprovedWebSearch(ctx context.Context, meta session.SessionMeta, turnID string, tc llm.ToolCall) session.ContentBlock {
	bg := context.Background()
	callID := tc.ID
	if callID == "" {
		callID = "call_" + uuid.NewString()
	}
	execID := "exec_" + uuid.NewString()
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_started", map[string]any{
		"execution_id": execID,
		"tool_call_id": callID,
		"tool_name":    tc.Name,
		"arguments":    tc.Arguments,
	})
	if e.cfg.WebSearch == nil || !e.cfg.WebSearch.Enabled() {
		errMsg := "WebSearch is unavailable: no trusted search backend is configured."
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", map[string]any{
			"execution_id": execID,
			"tool_call_id": callID,
			"tool_name":    tc.Name,
			"status":       "error",
			"error":        errMsg,
		})
		return errBlock(callID, errMsg)
	}
	out, err := e.cfg.WebSearch.Execute(ctx, tc.Arguments)
	if err != nil {
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", map[string]any{
			"execution_id": execID,
			"tool_call_id": callID,
			"tool_name":    tc.Name,
			"status":       "error",
			"error":        err.Error(),
		})
		return errBlock(callID, err.Error())
	}
	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	rt.taintedTurn = true
	rt.mu.Unlock()
	bounded := applyToolResultBudget(out, e.cfg.MaxToolResultChars)
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", map[string]any{
		"execution_id": execID,
		"tool_call_id": callID,
		"tool_name":    tc.Name,
		"status":       protocol.ToolStatusOk,
		"output":       bounded,
	})
	return session.ContentBlock{
		Type:       "tool_result",
		ToolCallID: callID,
		Content:    bounded,
	}
}

func hasNonEmptyThinking(parts []session.StreamedThinkingPart) bool {
	for _, p := range parts {
		if strings.TrimSpace(p.Text) != "" {
			return true
		}
	}
	return false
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
			// The subagent's calls pass the same gate as the main agent's. It cannot
			// ask the user, so a call that needs confirmation goes back to the parent.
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

// dispatchApprovedRunnerTool sends a runner operation that has passed the gate to
// runnerID. Events carry the model-facing name; the wire carries only the
// canonical operation (the hub downgrades it for protocol 1.0 runners).
func (e *Engine) dispatchApprovedRunnerTool(ctx context.Context, meta session.SessionMeta, turnID string, tc llm.ToolCall, runnerID, op string) session.ContentBlock {
	bg := context.Background()
	callID := tc.ID
	if callID == "" {
		callID = "call_" + uuid.NewString()
	}
	execID := "exec_" + uuid.NewString()
	idemKey := fmt.Sprintf("%s:%s:%s", meta.SessionID, turnID, callID)

	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_started", map[string]any{
		"execution_id": execID,
		"tool_call_id": callID,
		"tool_name":    tc.Name,
		"arguments":    tc.Arguments,
	})

	toolCtx, cancelTool := context.WithCancelCause(ctx)
	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	rt.cancelTool = cancelTool
	rt.mu.Unlock()

	res, err := e.runners.ExecuteTool(toolCtx, runnerID, protocol.ToolExecuteParams{
		ExecutionID:    execID,
		IdempotencyKey: idemKey,
		SessionID:      meta.SessionID,
		TurnID:         turnID,
		ToolName:       op,
		Arguments:      tc.Arguments,
		TimeoutMs:      60_000,
	}, func(chunk protocol.ToolStreamParams) {
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_stream", map[string]any{
			"execution_id": execID,
			"tool_call_id": callID,
			"stream":       chunk.Stream,
			"seq":          chunk.Seq,
			"chunk":        chunk.Chunk,
		})
	})
	rt.mu.Lock()
	rt.cancelTool = nil
	rt.mu.Unlock()
	// Read the cause before cancelling: a tool error must not pass as preemption.
	preempted := errors.Is(context.Cause(toolCtx), errUrgentSteering)
	cancelTool(nil)

	if err != nil {
		if ctx.Err() == nil && preempted {
			msg := "Foreground tool interrupted after 1s grace period to handle urgent user steering (`now`); resume or inspect background state after addressing the user's new instruction."
			_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", map[string]any{
				"execution_id": execID,
				"tool_call_id": callID,
				"status":       "preempted",
				"output":       msg,
			})
			return session.ContentBlock{
				Type:       "tool_result",
				ToolCallID: callID,
				Content:    msg,
			}
		}
		_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", map[string]any{
			"execution_id": execID,
			"tool_call_id": callID,
			"status":       "error",
			"error":        err.Error(),
		})
		return errBlock(callID, "Runner execution error: "+err.Error())
	}

	output := applyToolResultBudget(res.Output, e.cfg.MaxToolResultChars)
	evtPayload := map[string]any{
		"execution_id": execID,
		"tool_call_id": callID,
		"tool_name":    tc.Name,
		"status":       res.Status,
		"output":       output,
		"unified_diff": res.UnifiedDiff,
		"exit_code":    res.ExitCode,
		"cached":       res.Cached,
	}
	if filePath := extractToolFilePath(tc.Arguments); filePath != "" {
		evtPayload["file_path"] = filePath
	}
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "tool_finished", evtPayload)

	return session.ContentBlock{
		Type:       "tool_result",
		ToolCallID: callID,
		Content:    output,
		IsError:    res.Status != protocol.ToolStatusOk,
	}
}

func (e *Engine) ensureWorkspaceSnapshot(ctx context.Context, rt *sessionRuntime, meta session.SessionMeta, turnID string) *protocol.WorkspaceSnapshotResult {
	rt.mu.Lock()
	cached := rt.snapshotCache
	rt.mu.Unlock()
	if cached != nil || meta.RunnerID == "" || e.runners == nil {
		return cached
	}
	snap, err := e.runners.WorkspaceSnapshot(ctx, meta.RunnerID, protocol.WorkspaceSnapshotParams{
		MaxFiles:        150,
		IncludeGit:      true,
		IncludeSkills:   true,
		IncludeVcoderMd: true,
	})
	if err != nil {
		return nil
	}
	rt.mu.Lock()
	rt.snapshotCache = &snap
	rt.mu.Unlock()
	_, _ = e.store.AppendEvent(context.Background(), meta.SessionID, turnID, "workspace_snapshot_loaded", map[string]any{
		"workspace_root": snap.WorkspaceRoot,
		"git_branch":     snap.GitBranch,
		"has_vcoder_md":  snap.VcoderMd != "",
		"skills_count":   len(snap.Skills),
	})
	return &snap
}

func (e *Engine) parkRuntime(sessionID string) {
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	rt.running = false
	rt.cancelTurn = nil
	rt.mu.Unlock()
}

func (e *Engine) finishTurn(sessionID, turnID string, status session.TurnStatus, turnErr error) bool {
	bg := context.Background()
	final, updated, err := e.store.FinishTurn(bg, sessionID, turnID, status)
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	if rt.activeTurnID == turnID {
		rt.running = false
		rt.activeTurnID = ""
		rt.cancelTurn = nil
	}
	rt.mu.Unlock()
	e.mu.Lock()
	delete(e.compactFails, turnID)
	e.mu.Unlock()
	if err != nil || !updated {
		return false
	}
	switch final {
	case session.TurnCancelled:
		_, _ = e.store.AppendEvent(bg, sessionID, turnID, "turn_cancelled", map[string]any{})
		e.turnEnded(bg, sessionID, turnID, final, 0, false)
	case session.TurnFailed:
		msg := "unknown error"
		if turnErr != nil {
			msg = turnErr.Error()
		}
		payload := map[string]any{"error": msg}
		var me *modelError
		if errors.As(turnErr, &me) {
			payload["kind"], payload["model"], payload["attempts"] = "model", me.model, me.attempts
		}
		_, _ = e.store.AppendEvent(bg, sessionID, turnID, "turn_failed", payload)
		e.turnEnded(bg, sessionID, turnID, final, 0, false)
	}
	return final == status
}

func attachTaintPreview(base any) map[string]any {
	out := map[string]any{"tainted": true}
	if base == nil {
		return out
	}
	raw, err := json.Marshal(base)
	if err != nil {
		return out
	}
	var m map[string]any
	if json.Unmarshal(raw, &m) == nil && m != nil {
		m["tainted"] = true
		return m
	}
	return out
}

// launchTurn owns cancellation until execution exits. A peer pod requests cancellation
// in SQL; the worker propagates it to the model/runner context without sticky routing.
func (e *Engine) launchTurn(sessionID, turnID string, releaseSlot func(), run func(context.Context)) {
	ctx, cancel := context.WithCancel(context.Background())
	rt := e.getRuntime(sessionID)
	rt.mu.Lock()
	rt.running = true
	rt.activeTurnID = turnID
	rt.cancelTurn = cancel
	rt.mu.Unlock()
	go func() {
		watcherDone := make(chan struct{})
		go func() {
			defer close(watcherDone)
			ticker := time.NewTicker(100 * time.Millisecond)
			leaseTicker := time.NewTicker(12 * time.Second)
			defer ticker.Stop()
			defer leaseTicker.Stop()
			for {
				select {
				case <-ctx.Done():
					return
				case <-leaseTicker.C:
					_ = e.store.RenewTurnLease(ctx, sessionID, turnID, time.Now().UnixMilli()+session.DefaultTurnLeaseMs)
				case <-ticker.C:
					stopped, err := e.store.TurnCancelled(ctx, sessionID, turnID)
					if err != nil || stopped {
						cancel()
						return
					}
				}
			}
		}()
		defer func() { cancel(); <-watcherDone; releaseSlot(); e.startQueuedTurn(sessionID) }()
		stopped, err := e.store.TurnCancelled(ctx, sessionID, turnID)
		if err != nil || stopped {
			e.finishTurn(sessionID, turnID, session.TurnCancelled, err)
			return
		}
		run(ctx)
	}()
}

// DrainQueuedTurn resumes any pending queued message on an idle/recovered session.
func (e *Engine) DrainQueuedTurn(sessionID string) {
	e.startQueuedTurn(sessionID)
}

func (e *Engine) startQueuedTurn(sessionID string) {
	ctx := context.Background()
	meta, err := e.store.GetSession(ctx, sessionID)
	if err != nil {
		return
	}
	releaseSlot, err := e.limiter.AcquireTurnSlot(tenant.Principal{OrgID: meta.OrgID, UserID: meta.UserID})
	if err != nil {
		return
	}
	turnID := "turn_" + uuid.NewString()
	item, started, err := e.store.StartQueuedTurn(ctx, sessionID, turnID)
	if err != nil || !started {
		releaseSlot()
		return
	}
	e.launchTurn(sessionID, turnID, releaseSlot, func(turnCtx context.Context) { e.startFreshTurn(turnCtx, sessionID, turnID, item.UUID, item.Prompt) })
}

func (e *Engine) buildCheckpoint(
	gateID, gateKind string,
	meta session.SessionMeta,
	turnID string,
	iter int,
	ruleKey string,
	reason string,
	outboundRequest json.RawMessage,
	completed []session.ContentBlock,
	gated llm.ToolCall,
	remaining []llm.ToolCall,
) session.TurnCheckpoint {
	rt := e.getRuntime(meta.SessionID)
	rt.mu.Lock()
	isTainted := rt.taintedTurn
	isQuiet := rt.quietTurn
	rt.mu.Unlock()
	rem := make([]session.PendingToolCall, len(remaining))
	for i, r := range remaining {
		rem[i] = session.PendingToolCall{ID: r.ID, Name: r.Name, Arguments: r.Arguments}
	}
	return session.TurnCheckpoint{
		GateID:           gateID,
		GateKind:         gateKind,
		SessionID:        meta.SessionID,
		OrgID:            meta.OrgID,
		UserID:           meta.UserID,
		TurnID:           turnID,
		Iteration:        iter,
		RuleKey:          ruleKey,
		Reason:           reason,
		Tainted:          isTainted,
		Quiet:            isQuiet,
		OutboundRequest:  outboundRequest,
		CompletedResults: completed,
		GatedCall:        session.PendingToolCall{ID: gated.ID, Name: gated.Name, Arguments: gated.Arguments},
		RemainingCalls:   rem,
	}
}

func extractToolFilePath(rawArgs json.RawMessage) string {
	if len(rawArgs) == 0 {
		return ""
	}
	var p struct {
		FilePath string `json:"file_path"`
		Path     string `json:"path"`
	}
	if err := json.Unmarshal(rawArgs, &p); err != nil {
		return ""
	}
	if strings.TrimSpace(p.FilePath) != "" {
		return strings.TrimSpace(p.FilePath)
	}
	return strings.TrimSpace(p.Path)
}

func applyToolResultBudget(output string, maxChars int) string {
	if maxChars <= 0 {
		return output
	}
	runes := []rune(output)
	if len(runes) <= maxChars {
		return output
	}
	half := maxChars / 2
	omitted := len(runes) - maxChars
	return fmt.Sprintf(
		"%s\n\n... [omitted %d characters to protect context budget; narrow Grep/Read range if exact middle lines are needed] ...\n\n%s",
		string(runes[:half]),
		omitted,
		string(runes[len(runes)-half:]),
	)
}

func errBlock(callID, msg string) session.ContentBlock {
	return session.ContentBlock{
		Type:       "tool_result",
		ToolCallID: callID,
		Content:    msg,
		IsError:    true,
	}
}

func hashToolCall(tc llm.ToolCall) string {
	h := sha256.New()
	h.Write([]byte(tc.Name))
	h.Write([]byte{0})
	h.Write(tc.Arguments)
	return hex.EncodeToString(h.Sum(nil))
}

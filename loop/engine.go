package loop

import (
	"context"
	"errors"
	"fmt"
	"sync"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/queue"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
)

var (
	// ErrStoreRequired is returned when NewEngine is called without a session.Store.
	ErrStoreRequired = errors.New("loop: session.Store is required")
	// ErrProfilesRequired is returned when NewEngine or SetProfiles receives a nil ProfileResolver.
	ErrProfilesRequired = errors.New("loop: Config.Profiles is required")
)

const (
	DefaultMaxIterations      = 25
	DefaultMaxSubagentSteps   = 12
	DefaultMaxCompactFailures = 3
	DefaultMaxToolResultChars = 32_000
)

// Engine operations, the catalogue operations the engine runs itself.
const (
	opTodoWrite  = "todo.write"
	opPlanEnter  = "plan.enter"
	opPlanExit   = "plan.exit"
	opUserAsk    = "user.ask"
	opAgentSpawn = "agent.spawn"
	opWaitFor    = "wait.for"
)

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
	// Profiles decides each session's scenario. Required; the engine has no
	// implicit default scenario.
	Profiles scenario.ProfileResolver
	// DefaultModel is used when neither Profile.Models nor SessionMeta.Model
	// names a model.
	DefaultModel string
	// Catalog optionally supplies model context windows (for adaptive
	// auto-compaction when AutoCompactTokenCap is 0) and tier mappings for
	// subagent routing when a Profile sets no SubagentRouter.
	Catalog             *llm.ModelCatalog
	MaxIterations       int
	MaxSubagentSteps    int
	AutoCompactTokenCap int
	MaxCompactFailures  int
	MaxToolResultChars  int
	Limiter             tenant.QuotaLimiter
	Hooks               scenario.HookSource
	Audit               scenario.AuditRecorder
}

// Engine drives multi-tenant, checkpoint-resumable Agent Turns across stateless worker pods.
type Engine struct {
	store    session.Store
	runners  RunnerClient
	provider llm.Provider
	limiter  tenant.QuotaLimiter
	cfg      Config

	mu               sync.Mutex
	profiles         scenario.ProfileResolver
	sessions         map[string]*sessionRuntime
	compactFails     map[string]int
	modelRetryDelays []time.Duration
}

func NewEngine(store session.Store, runners RunnerClient, provider llm.Provider, cfg Config) (*Engine, error) {
	if store == nil {
		return nil, ErrStoreRequired
	}
	if cfg.Profiles == nil {
		return nil, ErrProfilesRequired
	}
	if cfg.MaxIterations <= 0 {
		cfg.MaxIterations = DefaultMaxIterations
	}
	if cfg.MaxSubagentSteps <= 0 {
		cfg.MaxSubagentSteps = DefaultMaxSubagentSteps
	}
	if cfg.MaxCompactFailures <= 0 {
		cfg.MaxCompactFailures = DefaultMaxCompactFailures
	}
	if cfg.MaxToolResultChars <= 0 {
		cfg.MaxToolResultChars = DefaultMaxToolResultChars
	}
	lim := cfg.Limiter
	if lim == nil {
		lim = tenant.NoopLimiter()
	}
	return &Engine{
		store:            store,
		runners:          runners,
		provider:         provider,
		limiter:          lim,
		cfg:              cfg,
		profiles:         cfg.Profiles,
		sessions:         make(map[string]*sessionRuntime),
		compactFails:     make(map[string]int),
		modelRetryDelays: defaultModelRetryDelays,
	}, nil
}

// SetProfiles swaps the resolver that decides each session's scenario.
func (e *Engine) SetProfiles(r scenario.ProfileResolver) error {
	if r == nil {
		return ErrProfilesRequired
	}
	e.mu.Lock()
	e.profiles = r
	e.mu.Unlock()
	return nil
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

// SubmitBootstrap launches a one-time hidden onboarding turn (`subtype = "bootstrap"`,
// `hidden = true`, `quiet = true`) on an idle, empty session.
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

// NotifyUrgentSteering triggers immediate stream cut (`step_cut`) and 1s foreground tool grace preemption
// when a queued message is promoted to `now` via `queue.steer`.
func (e *Engine) NotifyUrgentSteering(sessionID string) {
	e.preemptForUrgentSteering(sessionID)
}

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

// DrainQueuedTurn resumes any pending queued message on an idle/recovered session.
func (e *Engine) DrainQueuedTurn(sessionID string) {
	e.startQueuedTurn(sessionID)
}

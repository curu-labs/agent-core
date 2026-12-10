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

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/policy"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/runner"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
)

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
// device tools when there is no usable device.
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
// or legacy catalogue name of an operation ("fs.read", "bash.exec", "web.search");
// it then runs as the profile's tool for that operation on the primary computer
// (or service handler), falling back to the user's device when the session has no
// primary computer.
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
		if t.Op != c.Name {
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

func (e *Engine) turnToolSpecs(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta) []llm.ToolSpec {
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
	return specs
}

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

	if hookSender, ok := e.runners.(protocol.HookRunner); ok && meta.RunnerID != "" {
		var rules []protocol.HookRule
		if e.cfg.Hooks != nil {
			rules = append(rules, e.cfg.Hooks.MatchingRules(protocol.HookPreToolUse, tc.Name)...)
		}
		if prof.Hooks != nil {
			rules = append(rules, prof.Hooks.MatchingRules(protocol.HookPreToolUse, tc.Name)...)
		}
		for _, hr := range rules {
			hookIn, _ := json.Marshal(map[string]any{
				"hook_event_name": "PreToolUse",
				"session_id":      meta.SessionID,
				"turn_id":         turnID,
				"tool_name":       tc.Name,
				"tool_input":      tc.Arguments,
			})
			hres, herr := hookSender.ExecHook(ctx, meta.RunnerID, protocol.HookExecRequest{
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
		return errBlock(callID, fmt.Sprintf("Tool %q is not available in this session.", tc.Name)), false
	}
	e.activityStep(prof, meta, turnID, tool, tc)
	if tool.Handler != nil {
		return e.runServiceTool(ctx, prof, meta, turnID, iter, completedSoFar, tool, tc, remaining)
	}

	switch tool.Op {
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

	eval := e.gateCall(ctx, prof, meta, tool, tc, nil)
	if block, parked, gated := e.applyGate(prof, meta, turnID, iter, eval, gateApproval, nil, completedSoFar, tc, remaining); gated {
		return block, parked
	}
	return e.executeOp(ctx, prof, meta, turnID, tool, tc, false), false
}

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

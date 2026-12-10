package loop

import (
	"context"
	"encoding/json"
	"errors"
	"fmt"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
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

func pendingCalls(calls []session.PendingToolCall) []llm.ToolCall {
	var out []llm.ToolCall
	for _, rc := range calls {
		out = append(out, llm.ToolCall{ID: rc.ID, Name: rc.Name, Arguments: rc.Arguments})
	}
	return out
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

// RespondApproval rehydrates a suspended TurnCheckpoint on any pod and resumes execution.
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
	if (cp.GateKind != gateApproval && cp.GateKind != gateTakeover) || (p.SessionID != "" && p.SessionID != cp.SessionID) {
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
				return errBlock(tc.ID, fmt.Sprintf("Tool %q is not available in this session.", tc.Name)), false
			}
			if tool.Handler != nil {
				var preview any
				if len(cp.OutboundRequest) > 0 {
					preview = cp.OutboundRequest
				}
				reason := cp.Reason
				if patched {
					pf, err := tool.Handler.Prepare(turnCtx, e.toolCall(meta, cp.TurnID, tc))
					if err != nil {
						var denied *scenario.DeniedError
						if errors.As(err, &denied) {
							_, _ = e.store.AppendEvent(context.Background(), meta.SessionID, cp.TurnID, "tool_denied", map[string]any{
								"tool_call_id": tc.ID,
								"tool_name":    tc.Name,
								"reason":       denied.Reason,
							})
						}
						return errBlock(tc.ID, err.Error()), false
					}
					if pf.Preview != nil {
						preview = pf.Preview
					}
					if pf.Reason != "" {
						reason = pf.Reason
					}
				}
				return e.executeService(turnCtx, prof, meta, cp.TurnID, cp.Iteration, tool, tc, reason, preview, cp.CompletedResults, pendingCalls(cp.RemainingCalls))
			}
			return e.executeOp(turnCtx, prof, meta, cp.TurnID, tool, tc, true), false
		})
	})
	return nil
}

// RespondQuestion rehydrates an AskUserQuestion checkpoint and resumes the Turn.
func (e *Engine) RespondQuestion(ctx context.Context, p protocol.QuestionRespondParams) error {
	cp, err := e.store.Checkpoint(ctx, p.QuestionID)
	if err != nil {
		return err
	}
	if cp.GateKind != gateQuestion || (p.SessionID != "" && p.SessionID != cp.SessionID) {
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
// scenario.Suspend) and resumes the turn on this pod.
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

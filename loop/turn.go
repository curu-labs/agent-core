package loop

import (
	"context"
	"errors"
	"fmt"
	"strings"
	"time"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/protocol"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
	"github.com/google/uuid"
)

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
	extra        map[string]any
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
	compactCap := e.autoCompactCap(model.model)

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

		toolSpecs := e.turnToolSpecs(bg, prof, meta)
		enabledMap := make(map[string]bool, len(toolSpecs))
		for _, ts := range toolSpecs {
			enabledMap[ts.Name] = true
		}
		sysPrompt := prof.SystemPrompt(scenario.PromptContext{
			Snapshot:           snap,
			EnabledTools:       enabledMap,
			MCPInstructions:    prof.MCPInstructions,
			AppendSystemPrompt: meta.SystemPrompt,
			Plan:               meta.PermissionMode == protocol.PermissionModePlan,
		})

		streamCtx, cancelStream := context.WithCancelCause(ctx)
		rt.mu.Lock()
		rt.cancelStream = cancelStream
		rt.mu.Unlock()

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
		preempted := errors.Is(context.Cause(streamCtx), errUrgentSteering)
		rt.mu.Lock()
		rt.cancelStream = nil
		rt.mu.Unlock()
		cancelStream(nil)

		if err != nil {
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
			if (streamRes.Usage.InputTokens >= compactCap || estimateEntriesTokens(chain) >= compactCap) && !e.isCompactStopped(turnID) {
				e.runLLMAutoCompact(ctx, prof, meta, turnID, sysPrompt, streamRes.Usage.InputTokens, compactCap)
			}
			if !e.finishTurn(sessionID, turnID, session.TurnCompleted, nil) {
				return
			}
			if e.cfg.Audit != nil {
				e.cfg.Audit.Emit(scenario.TurnAudit{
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
		if (streamRes.Usage.InputTokens >= compactCap || estAfterStep >= compactCap) && !e.isCompactStopped(turnID) {
			e.runLLMAutoCompact(ctx, prof, meta, turnID, sysPrompt, streamRes.Usage.InputTokens, compactCap)
		}
	}

	e.finishTurn(sessionID, turnID, session.TurnFailed, errors.New("exceeded maximum agent loop iterations"))
}

func hasNonEmptyThinking(parts []session.StreamedThinkingPart) bool {
	for _, p := range parts {
		if strings.TrimSpace(p.Text) != "" {
			return true
		}
	}
	return false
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

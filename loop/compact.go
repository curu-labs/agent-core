package loop

import (
	"context"
	"fmt"
	"strings"

	"github.com/curu-labs/agent-core/llm"
	"github.com/curu-labs/agent-core/prompt"
	"github.com/curu-labs/agent-core/scenario"
	"github.com/curu-labs/agent-core/session"
	"github.com/curu-labs/agent-core/tenant"
)

const DefaultAutoCompactTokenCap = 120_000

// autoCompactCap returns the input-token threshold that triggers compaction:
// Config.AutoCompactTokenCap when set, 75% of the model's ContextWindow in
// Config.Catalog when known, or DefaultAutoCompactTokenCap.
func (e *Engine) autoCompactCap(modelID string) int {
	if e.cfg.AutoCompactTokenCap > 0 {
		return e.cfg.AutoCompactTokenCap
	}
	if m, ok := e.cfg.Catalog.Lookup(modelID); ok && m.ContextWindow > 0 {
		return (m.ContextWindow * 3) / 4
	}
	return DefaultAutoCompactTokenCap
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

func (e *Engine) runLLMAutoCompact(ctx context.Context, prof *scenario.Profile, meta session.SessionMeta, turnID, sysPrompt string, inputTokens, compactCap int) {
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
		Tools:        nil,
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
	if postChain, perr := e.store.ProjectActiveChain(bg, meta.SessionID); perr == nil && estimateEntriesTokens(postChain) >= compactCap {
		e.recordCompactOutcome(meta.SessionID, turnID, false)
		return
	}
	e.recordCompactOutcome(meta.SessionID, turnID, true)
	_, _ = e.store.AppendEvent(bg, meta.SessionID, turnID, "session_compacted", map[string]any{
		"input_tokens": inputTokens,
		"summary":      persistedSummary,
	})
}
